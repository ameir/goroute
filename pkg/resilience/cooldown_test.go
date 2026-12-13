package resilience

import (
	"net/http"
	"testing"
	"time"
)

// A 429 carrying an upstream Retry-After gets that exact lockout from
// ClassifyFailure; with none, the existing defaults are untouched
// (1h for quota exhaustion, 60s for rate limits).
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
		{"quota without retry-after", "daily quota exceeded", 0, FailureQuotaExhausted, time.Hour, 0},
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
