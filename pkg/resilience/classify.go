package resilience

import (
	"regexp"
	"strings"
	"time"
)

type FailureType string

const (
	FailureAuth           FailureType = "authentication_error"
	FailureRateLimit      FailureType = "rate_limit"
	FailureQuotaExhausted FailureType = "quota_exhausted"
	FailureTimeout        FailureType = "timeout"
	FailureNetwork        FailureType = "network_error"
	FailureProvider5xx    FailureType = "provider_5xx"
	FailureInvalidRequest FailureType = "invalid_request"
	FailureModelNotFound  FailureType = "model_unavailable"
	FailurePermission     FailureType = "permission_error"
	FailureUnknown        FailureType = "unknown"
)

type ProviderFailure struct {
	Type         FailureType   `json:"type"`
	Retryable    bool          `json:"retryable"`
	ProviderID   string        `json:"provider_id"`
	StatusCode   int           `json:"status_code"`
	RetryAfter   time.Duration `json:"retry_after,omitempty"`
	Message      string        `json:"message"`
	LockoutDelay time.Duration `json:"lockout_delay"`
}

var (
	authRegex    = regexp.MustCompile(`(?i)(invalid.*(key|token)|unauthori[sz]ed|forbidden|bad credentials)`)
	quotaRegex   = regexp.MustCompile(`(?i)(quota|insufficient balance|credits exhausted|balance is \$0|resource_exhausted|daily quota)`)
	rateRegex    = regexp.MustCompile(`(?i)(rate.?limit|too many requests|retry.?after|429)`)
	timeoutRegex = regexp.MustCompile(`(?i)(timeout|timed out|etimedout|context deadline exceeded)`)
)

// ClassifyFailure implements OmniRoute failureClassification.ts
func ClassifyFailure(providerID string, statusCode int, message string, retryAfterSec int) ProviderFailure {
	msg := strings.TrimSpace(message)
	lower := strings.ToLower(msg)

	pf := ProviderFailure{
		ProviderID:   providerID,
		StatusCode:   statusCode,
		Message:      msg,
		Type:         FailureUnknown,
		Retryable:    false,
		LockoutDelay: 30 * time.Second,
	}

	if retryAfterSec > 0 {
		pf.RetryAfter = time.Duration(retryAfterSec) * time.Second
		pf.LockoutDelay = pf.RetryAfter
	}

	if statusCode == 401 || statusCode == 403 || authRegex.MatchString(lower) {
		if statusCode == 403 || strings.Contains(lower, "permission") {
			pf.Type = FailurePermission
		} else {
			pf.Type = FailureAuth
		}
		pf.Retryable = false
		pf.LockoutDelay = 30 * time.Minute // Auth failures lock out account from pool
	} else if statusCode == 408 || statusCode == 504 || timeoutRegex.MatchString(lower) {
		pf.Type = FailureTimeout
		pf.Retryable = true
		pf.LockoutDelay = 15 * time.Second
	} else if statusCode == 429 || rateRegex.MatchString(lower) {
		if quotaRegex.MatchString(lower) {
			pf.Type = FailureQuotaExhausted
			pf.Retryable = false
			if pf.RetryAfter > 0 {
				// Upstream gave a real reset time; honor it exactly.
				pf.LockoutDelay = pf.RetryAfter
			} else {
				// No Retry-After: a quota-looking body is not
				// evidence of a daily reset (shared free-lane
				// budgets blip and recover in seconds), so use
				// the same short transient lockout as a plain
				// rate limit. Repeated failures still back off
				// exponentially in MarkCooldown, and a later
				// success clears the cooldown (router).
				pf.LockoutDelay = 60 * time.Second
			}
		} else {
			pf.Type = FailureRateLimit
			pf.Retryable = true
			if pf.RetryAfter > 0 {
				pf.LockoutDelay = pf.RetryAfter
			} else {
				pf.LockoutDelay = 60 * time.Second
			}
		}
	} else if statusCode >= 500 {
		pf.Type = FailureProvider5xx
		pf.Retryable = true
		pf.LockoutDelay = 20 * time.Second
	} else if statusCode == 400 || statusCode == 422 {
		// Owner decision: client errors cool the provider/model target
		// like every other upstream failure (success later clears it).
		// Never Retryable (4xx is not retried in place); 3-minute base
		// lockout with MarkCooldown's exponential backoff on repeats.
		// Ordered before the 404/"model" branch so a 422 whose body
		// mentions "model" stays invalid_request, not a 10m
		// model_unavailable.
		pf.Type = FailureInvalidRequest
		pf.Retryable = false
		pf.LockoutDelay = 3 * time.Minute
	} else if statusCode == 404 || strings.Contains(lower, "model") {
		pf.Type = FailureModelNotFound
		pf.Retryable = false
		pf.LockoutDelay = 10 * time.Minute
	}

	return pf
}
