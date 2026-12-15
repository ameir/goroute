package router

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// retryAfter429Provider always fails with 429 (like flakyProvider with a
// large failCount) but also reports a fresh Retry-After, mirroring the
// opencode provider's optional RetryAfter() interface. The router must not
// burn its fixed 1.5s in-place 429 retry on such a provider: the upstream
// already said when it resets, so the 429 must fail over immediately.
type retryAfter429Provider struct {
	flakyProvider
	retryAfter time.Duration
}

func (m *retryAfter429Provider) RetryAfter() time.Duration { return m.retryAfter }

func newRetryAfter429Provider(id string, retryAfter time.Duration) *retryAfter429Provider {
	return &retryAfter429Provider{
		flakyProvider: flakyProvider{id: id, failCount: 99, failCode: http.StatusTooManyRequests, body: "rate limited"},
		retryAfter:    retryAfter,
	}
}

func TestRouterRetryAfter429SkipsInPlaceRetryCombo(t *testing.T) {
	primary := newRetryAfter429Provider("ra-combo-primary", 60*time.Second)
	backup := &mockProvider{id: "ra-combo-backup"}

	r := NewRouter()
	r.RegisterProvider(primary)
	r.RegisterProvider(backup)
	r.RegisterCombo("ra-retry-combo", "failover", []Target{
		{ProviderID: "ra-combo-primary", Model: "claude-3-7-sonnet"},
		{ProviderID: "ra-combo-backup", Model: "claude-3-7-sonnet"},
	})

	start := time.Now()
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "ra-retry-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected 200 from backup after Retry-After 429, got %d", status)
	}
	if meta == nil || meta.ProviderID != "ra-combo-backup" {
		t.Errorf("expected failover to ra-combo-backup, got meta %+v", meta)
	}
	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from ra-combo-backup") {
		t.Errorf("expected backup provider to serve, got: %s", string(resp))
	}
	if primary.calls != 1 {
		t.Errorf("expected primary called exactly once (no in-place retry with Retry-After), got %d", primary.calls)
	}
	if backup.callCount != 1 {
		t.Errorf("expected backup called once, got %d", backup.callCount)
	}
	if elapsed >= time.Second {
		t.Errorf("expected failover well under the %s in-place retry delay, got %s", rateLimitRetryDelay, elapsed)
	}
}

// The direct-failover path (no combo, no provider prefix match) must make
// the same skip. Candidate order is ID order, so a-ra429-direct is tried
// first; the unknown/ prefix keeps execute() out of the combo resolver.
func TestRouterRetryAfter429SkipsInPlaceRetryDirectFailover(t *testing.T) {
	primary := newRetryAfter429Provider("a-ra429-direct", 60*time.Second)
	backup := &mockProvider{id: "b-ra429-backup"}

	r := NewRouter()
	r.RegisterProvider(primary)
	r.RegisterProvider(backup)

	start := time.Now()
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "unknown/ra-direct-model",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected 200 from backup after Retry-After 429, got %d", status)
	}
	if meta == nil || meta.ProviderID != "b-ra429-backup" {
		t.Errorf("expected failover to b-ra429-backup, got meta %+v", meta)
	}
	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from b-ra429-backup") {
		t.Errorf("expected backup provider to serve, got: %s", string(resp))
	}
	if primary.calls != 1 {
		t.Errorf("expected primary called exactly once (no in-place retry with Retry-After), got %d", primary.calls)
	}
	if backup.callCount != 1 {
		t.Errorf("expected backup called once, got %d", backup.callCount)
	}
	if elapsed >= time.Second {
		t.Errorf("expected failover well under the %s in-place retry delay, got %s", rateLimitRetryDelay, elapsed)
	}
}

// The prefix-direct path has no failover of its own: the 429 (and its body)
// must be returned unchanged after exactly one call, with no 1.5s retry.
func TestRouterRetryAfter429SkipsInPlaceRetryPrefixDirect(t *testing.T) {
	primary := newRetryAfter429Provider("ra-prefix", 60*time.Second)

	r := NewRouter()
	r.RegisterProvider(primary)

	start := time.Now()
	body, _, status, _, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "ra-prefix/claude-3-7-sonnet",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body == nil {
		t.Fatalf("expected 429 body to be returned unchanged, got nil body")
	}
	defer body.Close()

	if status != http.StatusTooManyRequests {
		t.Errorf("expected 429 returned unchanged, got %d", status)
	}
	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "rate limited") {
		t.Errorf("expected original 429 body, got: %s", string(resp))
	}
	if primary.calls != 1 {
		t.Errorf("expected provider called exactly once (no in-place retry with Retry-After), got %d", primary.calls)
	}
	if elapsed >= time.Second {
		t.Errorf("expected return well under the %s in-place retry delay, got %s", rateLimitRetryDelay, elapsed)
	}
}
