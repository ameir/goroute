package router

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/resilience"
)

// retryAfterStub is a provider exposing the optional RetryAfter()
// interface the router type-asserts for upstream reset times.
type retryAfterStub struct {
	id         string
	retryAfter time.Duration
}

func (s *retryAfterStub) ID() string   { return s.id }
func (s *retryAfterStub) Type() string { return "stub" }
func (s *retryAfterStub) IsHealthy() bool {
	return true
}
func (s *retryAfterStub) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "m", Object: "model"}}, nil
}
func (s *retryAfterStub) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (s *retryAfterStub) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	return io.NopCloser(bytes.NewReader([]byte("ok"))), false, http.StatusOK, nil
}
func (s *retryAfterStub) RetryAfter() time.Duration { return s.retryAfter }

func TestRetryAfterSecFor(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	if got := retryAfterSecFor(&retryAfterStub{id: "stub", retryAfter: 120 * time.Second}); got != 120 {
		t.Errorf("retryAfterSecFor(120s) = %d, want 120", got)
	}
	if got := retryAfterSecFor(&retryAfterStub{id: "stub"}); got != 0 {
		t.Errorf("retryAfterSecFor(0) = %d, want 0", got)
	}
	// A provider without the optional interface (mockProvider has no
	// RetryAfter method) yields 0 so ClassifyFailure defaults apply.
	if got := retryAfterSecFor(&mockProvider{id: "plain"}); got != 0 {
		t.Errorf("retryAfterSecFor(no RetryAfter method) = %d, want 0", got)
	}

	// Clamp: an absurd upstream value is capped at
	// maxRetryAfterCooldown and the clamp is logged.
	got := retryAfterSecFor(&retryAfterStub{id: "stub", retryAfter: 100 * 24 * time.Hour})
	if want := int(maxRetryAfterCooldown.Seconds()); got != want {
		t.Errorf("retryAfterSecFor(100d) = %d, want clamped %d", got, want)
	}
	if !strings.Contains(buf.String(), "clamped to 48h0m0s") {
		t.Errorf("log output missing clamp line;\nlog:\n%s", buf.String())
	}
}

// End to end at the router layer: a 429 whose provider reports
// Retry-After: 120 cools the target for 120s (not the 1h quota
// default), and an over-cap value cools for exactly the 48h clamp.
func TestMarkFailureCooldownHonoursRetryAfter(t *testing.T) {
	pf := resilience.ClassifyFailure("ra-test", http.StatusTooManyRequests, "daily quota exceeded",
		retryAfterSecFor(&retryAfterStub{id: "ra-test", retryAfter: 120 * time.Second}))
	markFailureCooldown("ra-test", "model-120", http.StatusTooManyRequests, "daily quota exceeded", pf)
	defer resilience.GlobalCooldown.Reset("ra-test/model-120")
	rem := resilience.GlobalCooldown.CooldownRemaining("ra-test", "model-120")
	if rem <= 119*time.Second || rem > 120*time.Second {
		t.Fatalf("CooldownRemaining = %v, want ~120s from Retry-After: 120", rem)
	}

	pf = resilience.ClassifyFailure("ra-test", http.StatusTooManyRequests, "daily quota exceeded",
		retryAfterSecFor(&retryAfterStub{id: "ra-test", retryAfter: 100 * 24 * time.Hour}))
	markFailureCooldown("ra-test", "model-clamped", http.StatusTooManyRequests, "daily quota exceeded", pf)
	defer resilience.GlobalCooldown.Reset("ra-test/model-clamped")
	rem = resilience.GlobalCooldown.CooldownRemaining("ra-test", "model-clamped")
	if rem <= 47*time.Hour+59*time.Minute || rem > maxRetryAfterCooldown {
		t.Fatalf("CooldownRemaining = %v, want ~%v (clamped maximum)", rem, maxRetryAfterCooldown)
	}
}

// With no Retry-After, a quota-class 429 gets the short transient
// lockout (60s, same as a plain rate limit), not 1h: a body string
// alone is not evidence of a daily-quota reset. Only a real
// Retry-After earns a long lockout (see
// TestMarkFailureCooldownHonoursRetryAfter above).
func TestMarkFailureCooldownShortWithoutRetryAfter(t *testing.T) {
	pf := resilience.ClassifyFailure("ra-test", http.StatusTooManyRequests, "daily quota exceeded", 0)
	if pf.LockoutDelay != 60*time.Second {
		t.Fatalf("ClassifyFailure without Retry-After lockout = %v, want short 60s transient", pf.LockoutDelay)
	}
	markFailureCooldown("ra-test", "model-default", http.StatusTooManyRequests, "daily quota exceeded", pf)
	defer resilience.GlobalCooldown.Reset("ra-test/model-default")
	rem := resilience.GlobalCooldown.CooldownRemaining("ra-test", "model-default")
	if rem <= 0 || rem > 60*time.Second {
		t.Fatalf("CooldownRemaining = %v, want in (0, 60s] short transient (was ~1h)", rem)
	}
}
