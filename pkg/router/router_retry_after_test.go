package router

import (
	"bytes"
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

// closeCountingBody counts Close calls so a regression test can assert the
// direct-failover error path closes the upstream body exactly once.
type closeCountingBody struct {
	*bytes.Reader
	closes int
}

func (b *closeCountingBody) Close() error {
	b.closes++
	return nil
}

// closeCountingFailProvider always fails with a non-transient 400 and hands
// out a fresh closeCountingBody per call, recording each one handed out.
type closeCountingFailProvider struct {
	id     string
	calls  int
	bodies []*closeCountingBody
}

func (m *closeCountingFailProvider) ID() string      { return m.id }
func (m *closeCountingFailProvider) Type() string    { return "mock" }
func (m *closeCountingFailProvider) IsHealthy() bool { return true }
func (m *closeCountingFailProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "claude-3-7-sonnet", Object: "model"}}, nil
}
func (m *closeCountingFailProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (m *closeCountingFailProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	m.calls++
	b := &closeCountingBody{Reader: bytes.NewReader([]byte("bad request"))}
	m.bodies = append(m.bodies, b)
	return b, false, http.StatusBadRequest, nil
}

// Regression test for the double body.Close in executeDirect's failover
// path: the error body is read for errMsg, then must be closed exactly once
// before failing over to the next provider.
//
// The err != nil + non-nil body sub-path is not exercised here: no real
// provider returns a body and an error together (every ChatCompletion
// returns either a body with err == nil — including non-2xx bodies the
// caller reads for errMsg — or a nil body with a non-nil err). That
// sub-path is structurally covered regardless: executeDirect's single
// close site runs for both err shapes, and the err != nil branch only
// sets errMsg without touching the body.
func TestRouterDirectFailoverClosesBodyExactlyOnce(t *testing.T) {
	primary := &closeCountingFailProvider{id: "a-close-count"}
	backup := &mockProvider{id: "b-close-backup"}

	r := NewRouter()
	r.RegisterProvider(primary)
	r.RegisterProvider(backup)

	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "unknown/close-count-model",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected 200 from backup after primary 400, got %d", status)
	}
	if meta == nil || meta.ProviderID != "b-close-backup" {
		t.Errorf("expected failover to b-close-backup, got meta %+v", meta)
	}
	if primary.calls != 1 {
		t.Errorf("expected primary called exactly once, got %d", primary.calls)
	}
	if len(primary.bodies) != 1 {
		t.Fatalf("expected exactly 1 body handed out by primary, got %d", len(primary.bodies))
	}
	if got := primary.bodies[0].closes; got != 1 {
		t.Errorf("expected primary error body closed exactly once, got %d closes", got)
	}
}
