package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Transient-overload retry for the direct free lane, mirroring
// 9router's executor: the free backend sheds load with
// 429 "The inference service is overloaded. Please try again later."
// even after a request passes the gate, and the genuine CLI retries
// it. Classification mirrors theirs:
//
//   - 429 whose body matches /overloaded/i: transient overload —
//     retry with bounded jittered backoff (8 total attempts,
//     800ms*attempt capped at 4s, ~20s worst case), keeping the
//     session across attempts.
//   - any other 429: keep the session and surface the response
//     unchanged. The free provider is expected to be busy often
//     (quota resets on the same session), so a 429 never mints a
//     fresh session — only a 403 does.
//   - 403: the session id itself was rejected/spent — no retry, but
//     the cached session is dropped so the next request mints a
//     fresh one.
//   - anything else: returned untouched.
//
// The discarded overload response body is always drained and closed so
// no stream is left half-read; a non-retried 429 body is restored for
// the caller. Backoff sleeps abort promptly on context cancellation.
const (
	defaultOverloadMaxAttempts = 8
	defaultOverloadBaseDelay   = 800 * time.Millisecond
	defaultOverloadMaxDelay    = 4 * time.Second
	defaultOverloadMaxJitter   = 250 * time.Millisecond
	overloadMaxExcerptBytes    = 1 << 20
)

var overloadedRe = regexp.MustCompile(`(?i)overloaded`)

func (p *Provider) overloadAttempts() int {
	if p.retryMaxAttempts > 0 {
		return p.retryMaxAttempts
	}
	return defaultOverloadMaxAttempts
}

func (p *Provider) overloadBaseDelay() time.Duration {
	if p.retryBaseDelay > 0 {
		return p.retryBaseDelay
	}
	return defaultOverloadBaseDelay
}

func (p *Provider) overloadMaxDelay() time.Duration {
	if p.retryMaxDelay > 0 {
		return p.retryMaxDelay
	}
	return defaultOverloadMaxDelay
}

// overloadBackoff returns the bounded, jittered delay before retry
// number attempt (1-based): min(base*attempt, max) + jitter.
func (p *Provider) overloadBackoff(attempt int) time.Duration {
	d := p.overloadBaseDelay() * time.Duration(attempt)
	if max := p.overloadMaxDelay(); d > max {
		d = max
	}
	jitterMax := defaultOverloadMaxJitter
	if half := d / 2; half < jitterMax {
		jitterMax = half
	}
	if jitterMax > 0 {
		if n, err := rand.Int(rand.Reader, big.NewInt(int64(jitterMax))); err == nil {
			d += time.Duration(n.Int64())
		}
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// retryAfterFreshness bounds how long a parsed Retry-After remains
// usable by the router. The router reads RetryAfter immediately after
// the failed ChatCompletion returns, so a couple of minutes is ample
// while keeping a stale value from an earlier, unrelated failure (or a
// different model on this shared provider instance) from leaking into a
// later cooldown decision.
const retryAfterFreshness = 2 * time.Minute

// parseRetryAfter parses an upstream Retry-After header tolerantly:
// delta-seconds ("86214") or an HTTP-date. Absent, garbage, negative,
// and past-date values all report ok=false; callers distinguish absent
// from unparsable via the raw header string.
func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		if secs <= 0 {
			return 0, false
		}
		if secs > int64(math.MaxInt64)/int64(time.Second) {
			// Absurd delta that would overflow time.Duration;
			// saturate (the router clamps to its sane max).
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := t.Sub(now); d > 0 {
			return d, true
		}
	}
	return 0, false
}

// retryAfterLogValue renders the retry-after field of the one-line log
// in logRetryAfter: a duration when parsed, "absent" when the header was
// missing, and unparsable(<raw>) when present but not usable.
func retryAfterLogValue(raw string, d time.Duration, ok bool) string {
	if strings.TrimSpace(raw) == "" {
		return "absent"
	}
	if !ok {
		return fmt.Sprintf("unparsable(%q)", strings.TrimSpace(raw))
	}
	return d.String()
}

func (p *Provider) setRetryAfter(d time.Duration) {
	p.retryAfterMu.Lock()
	defer p.retryAfterMu.Unlock()
	p.lastRetryAfter = d
	p.lastRetryAfterAt = time.Now()
}

func (p *Provider) clearRetryAfter() {
	p.retryAfterMu.Lock()
	defer p.retryAfterMu.Unlock()
	p.lastRetryAfter = 0
	p.lastRetryAfterAt = time.Time{}
}

// RetryAfter returns the most recently parsed free-lane Retry-After, or
// 0 if none was parsed within retryAfterFreshness. It is the optional
// interface the router type-asserts to bind upstream reset times to
// combo/provider cooldowns; it is deliberately not part of the shared
// providers.Provider interface.
func (p *Provider) RetryAfter() time.Duration {
	p.retryAfterMu.Lock()
	defer p.retryAfterMu.Unlock()
	if p.lastRetryAfter <= 0 || p.lastRetryAfterAt.IsZero() ||
		time.Since(p.lastRetryAfterAt) > retryAfterFreshness {
		return 0
	}
	return p.lastRetryAfter
}

// logRetryAfter records the Retry-After of a 429/403 free-lane response
// (storing the parsed value for RetryAfter, or clearing any stale one)
// and logs one line with the provider, status, classification, and the
// parsed/absent/unparsable retry-after value. The model is not in scope
// in sendInference, so the provider id is the available context.
func (p *Provider) logRetryAfter(statusCode int, class, raw string, attempt int) {
	d, ok := parseRetryAfter(raw, time.Now())
	if ok {
		p.setRetryAfter(d)
	} else {
		p.clearRetryAfter()
	}
	log.Printf("[opencode] provider=%s status=%d class=%s retry-after=%s raw=%q attempt=%d",
		p.id, statusCode, class, retryAfterLogValue(raw, d, ok), strings.TrimSpace(raw), attempt)
}

// sendInference sends one inference request built by build (a fresh
// request per attempt, so bodies are never consumed twice). On the
// free lane it applies the overload classification above; off the free
// lane it is a single attempt. convKey is the session-store key to
// forget on a 403 session-class rejection; it is kept on any 429
// ("" never evicts).
//
// A uTLS handshake failure is already handled one layer down by the
// netx transport's stock fallback; transport errors here are returned
// to the caller for its key-failover handling.
func (p *Provider) sendInference(ctx context.Context, freeLane, anonymous bool, convKey string, build func() (*http.Request, error)) (*http.Response, error) {
	maxAttempts := 1
	if freeLane {
		maxAttempts = p.overloadAttempts()
	}
	for attempt := 1; ; attempt++ {
		httpReq, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := p.inferenceClient(freeLane, anonymous).Do(httpReq)
		if err != nil {
			return nil, err
		}
		if !freeLane {
			p.clearRetryAfter()
			return resp, nil
		}
		switch resp.StatusCode {
		case http.StatusForbidden:
			p.logRetryAfter(resp.StatusCode, "session-evicted", resp.Header.Get("Retry-After"), attempt)
			p.forgetSession(convKey)
			return resp, nil
		case http.StatusTooManyRequests:
			rawRetryAfter := resp.Header.Get("Retry-After")
			body, _ := io.ReadAll(io.LimitReader(resp.Body, overloadMaxExcerptBytes))
			resp.Body.Close()
			overloaded := overloadedRe.Match(body)
			if overloaded && attempt < maxAttempts {
				p.logRetryAfter(resp.StatusCode, "overload-retry", rawRetryAfter, attempt)
				if !sleepCtx(ctx, p.overloadBackoff(attempt)) {
					return nil, ctx.Err()
				}
				continue
			}
			// Non-overload 429 (and a final, retries-exhausted
			// overload 429): keep the session, surface the
			// response untouched for the caller.
			p.logRetryAfter(resp.StatusCode, "kept-session", rawRetryAfter, attempt)
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		default:
			p.clearRetryAfter()
			return resp, nil
		}
	}
}
