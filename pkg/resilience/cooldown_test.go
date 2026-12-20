package resilience

import (
	"net/http"
	"testing"
	"time"
)

// A 429 carrying an upstream Retry-After gets that exact lockout from
// ClassifyFailure; with none, quota exhaustion gets the same short
// transient lockout as a plain rate limit (60s). A body string alone
// is not evidence of a daily-quota reset, so it must not earn 1h.
func TestClassifyFailureRetryAfterOn429(t *testing.T) {
	for _, tc := range []struct {
		name       string
		message    string
		retryAfter int
		wantType   FailureType
		wantDelay  time.Duration
		wantAfter  time.Duration
	}{
		{"quota with retry-after", "daily quota exceeded", 120, FailureQuotaExhausted, 120 * time.Second, 120 * time.Second},
		{"quota without retry-after", "daily quota exceeded", 0, FailureQuotaExhausted, 60 * time.Second, 0},
		{"rate limit with retry-after", "rate limit hit", 120, FailureRateLimit, 120 * time.Second, 120 * time.Second},
		{"rate limit without retry-after", "rate limit hit", 0, FailureRateLimit, 60 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf := ClassifyFailure("p", http.StatusTooManyRequests, tc.message, tc.retryAfter)
			if pf.Type != tc.wantType || pf.LockoutDelay != tc.wantDelay || pf.RetryAfter != tc.wantAfter {
				t.Errorf("ClassifyFailure(_, 429, %q, %d) = {type:%s lockout:%v retryAfter:%v}, want {%s %v %v}",
					tc.message, tc.retryAfter, pf.Type, pf.LockoutDelay, pf.RetryAfter, tc.wantType, tc.wantDelay, tc.wantAfter)
			}
		})
	}
}

// MarkCooldownExact honors a long upstream reset (~24h daily quota)
// verbatim: no 1h cap and no daily-quota 1h override, even when the
// reason text signals quota exhaustion.
func TestMarkCooldownExactHonoursLongTTL(t *testing.T) {
	cm := NewCooldownManager(30 * time.Second)
	cm.MarkCooldownExact("p", "m", http.StatusTooManyRequests, "Free usage limit reached. Please retry after the reset.", 24*time.Hour)
	if !cm.IsCooling("p", "m") {
		t.Fatal("want cooling after MarkCooldownExact")
	}
	rem := cm.CooldownRemaining("p", "m")
	if rem <= time.Hour || rem > 24*time.Hour {
		t.Fatalf("CooldownRemaining = %v, want in (1h, 24h] (past the usual 1h caps)", rem)
	}
}

// Owner decision: client errors cool the provider/model target just like
// other upstream failures (success later clears it). 400 and 422 must be
// FailureInvalidRequest with a 3-minute base lockout — never Retryable, and
// a 422 whose body mentions "model" must not be misclassified as a 10-minute
// model_unavailable.
func TestClassifyFailureBadRequestAndUnprocessableCooldown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		message   string
		wantDelay time.Duration
	}{
		{"400 plain", http.StatusBadRequest, "You have insufficient credits...", 3 * time.Minute},
		{"422 plain", http.StatusUnprocessableEntity, "unprocessable entity", 3 * time.Minute},
		{"422 mentioning model stays invalid_request", http.StatusUnprocessableEntity, `{"error":{"message":"model deepseek-v4.1-flash is not supported"}}`, 3 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf := ClassifyFailure("p", tc.status, tc.message, 0)
			if pf.Type != FailureInvalidRequest {
				t.Errorf("ClassifyFailure(_, %d, %q).Type = %s, want %s", tc.status, tc.message, pf.Type, FailureInvalidRequest)
			}
			if pf.Retryable {
				t.Errorf("ClassifyFailure(_, %d, ...).Retryable = true, want false (never retry a 4xx in place)", tc.status)
			}
			if pf.LockoutDelay != tc.wantDelay {
				t.Errorf("ClassifyFailure(_, %d, ...).LockoutDelay = %v, want %v", tc.status, pf.LockoutDelay, tc.wantDelay)
			}
		})
	}
}

// A non-positive exact TTL falls back to the regular MarkCooldown
// default behaviour.
func TestMarkCooldownExactZeroFallsBackToDefault(t *testing.T) {
	cm := NewCooldownManager(30 * time.Second)
	cm.MarkCooldownExact("p", "m", http.StatusTooManyRequests, "rate limit hit", 0)
	rem := cm.CooldownRemaining("p", "m")
	if rem <= 0 || rem > 30*time.Second {
		t.Fatalf("CooldownRemaining = %v, want in (0, 30s] default", rem)
	}
}

// Defect 2 regression (production VPS log 2026-12-14): the free-lane
// 429 body carries NO Retry-After. It must yield a short transient
// lockout (60s, the rate-limit value), not 1h — neither from
// ClassifyFailure nor from MarkCooldown's old daily-quota override,
// which escalated this exact body ("usage limit reached") to 1h
// even though ClassifyFailure had classified it as a rate limit.
func TestFreeUsageLimit429WithoutRetryAfterShortLockout(t *testing.T) {
	body := `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached. Free models work in OpenCode ..."}}`
	pf := ClassifyFailure("p", http.StatusTooManyRequests, body, 0)
	if pf.LockoutDelay == time.Hour {
		t.Fatalf("429 without Retry-After lockout = %v, must not be 1h", pf.LockoutDelay)
	}
	if pf.LockoutDelay != 60*time.Second {
		t.Fatalf("429 without Retry-After lockout = %v, want short transient 60s", pf.LockoutDelay)
	}
	if pf.RetryAfter != 0 {
		t.Fatalf("RetryAfter = %v, want 0 (none supplied)", pf.RetryAfter)
	}
	// End to end through MarkCooldown (the router's no-Retry-After
	// path): the remaining cooldown must be the short lockout.
	cm := NewCooldownManager(30 * time.Second)
	cm.MarkCooldown("p", "m", http.StatusTooManyRequests, body, pf.LockoutDelay)
	rem := cm.CooldownRemaining("p", "m")
	if rem <= 0 || rem > 60*time.Second {
		t.Fatalf("CooldownRemaining after no-Retry-After 429 = %v, want in (0, 60s] (was 1h)", rem)
	}
}

// MarkCooldown must honour the caller's explicit TTL even when the
// reason text looks like daily-quota exhaustion: the lockout
// duration is ClassifyFailure's decision, and with no Retry-After
// that decision is the short transient value.
func TestMarkCooldownHonoursExplicitTTLForQuotaText(t *testing.T) {
	for _, reason := range []string{
		"daily quota exceeded",
		"Free usage limit reached. Free models work in OpenCode ...",
	} {
		cm := NewCooldownManager(30 * time.Second)
		cm.MarkCooldown("p", "m", http.StatusTooManyRequests, reason, 60*time.Second)
		rem := cm.CooldownRemaining("p", "m")
		if rem <= 0 || rem > 60*time.Second {
			t.Errorf("MarkCooldown(%q, 60s) remaining = %v, want in (0, 60s] (was forced to 1h)", reason, rem)
		}
	}
}

// Regression guard: a 429 WITH a real Retry-After still yields that
// exact lockout from ClassifyFailure, and MarkCooldownExact (the
// router's Retry-After path) still honours it verbatim.
func TestQuota429WithRetryAfterKeepsExactLockout(t *testing.T) {
	pf := ClassifyFailure("p", http.StatusTooManyRequests, "daily quota exceeded", 120)
	if pf.Type != FailureQuotaExhausted {
		t.Fatalf("Type = %s, want %s", pf.Type, FailureQuotaExhausted)
	}
	if pf.RetryAfter != 120*time.Second || pf.LockoutDelay != 120*time.Second {
		t.Fatalf("RetryAfter=%v LockoutDelay=%v, want both 120s", pf.RetryAfter, pf.LockoutDelay)
	}
	cm := NewCooldownManager(30 * time.Second)
	cm.MarkCooldownExact("p", "m", http.StatusTooManyRequests, "daily quota exceeded", pf.LockoutDelay)
	rem := cm.CooldownRemaining("p", "m")
	if rem <= 119*time.Second || rem > 120*time.Second {
		t.Fatalf("CooldownRemaining with Retry-After = %v, want ~120s", rem)
	}
}
