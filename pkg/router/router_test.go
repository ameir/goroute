package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/resilience"
)

type mockProvider struct {
	id         string
	shouldFail bool
	failCode   int
	callCount  int
	delay      time.Duration
}

func (m *mockProvider) ID() string   { return m.id }
func (m *mockProvider) Type() string { return "mock" }

// timedProvider is a ctx-aware provider with a configurable type, used to
// exercise per-provider-type timeout budgets.
type timedProvider struct {
	id    string
	typ   string
	delay time.Duration
	block bool // wait for ctx cancellation instead of delaying
	calls int
}

func (m *timedProvider) ID() string      { return m.id }
func (m *timedProvider) Type() string    { return m.typ }
func (m *timedProvider) IsHealthy() bool { return true }
func (m *timedProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "m", Object: "model"}}, nil
}
func (m *timedProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (m *timedProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	m.calls++
	if m.block {
		<-ctx.Done()
		return nil, false, 0, ctx.Err()
	}
	if m.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, false, 0, ctx.Err()
		case <-time.After(m.delay):
		}
	}
	return io.NopCloser(bytes.NewReader([]byte("success from " + m.id))), false, http.StatusOK, nil
}

func TestTargetTimeoutMsProviderAware(t *testing.T) {
	// Global default: OFF (0) for every provider type, opencode-cli
	// included, when neither env var is set. 0 means no per-target /
	// slow-response timeout is armed at all. (Setting
	// GOROUTE_SLOW_RESPONSE_MS=300000 restores the previous 300s default.)
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")
	if got := targetTimeoutMs("mock"); got != 0 {
		t.Errorf("generic timeout = %dms, want 0 (off)", got)
	}
	if got := targetTimeout("mock"); got != 0 {
		t.Errorf("generic timeout (duration) = %v, want 0 (off)", got)
	}
	if got := targetTimeoutMs("opencode-cli"); got != 0 {
		t.Errorf("opencode-cli timeout = %dms, want 0 (off)", got)
	}
	if got := targetTimeoutMs("OpenCode-CLI"); got != 0 {
		t.Errorf("opencode-cli timeout (case) = %dms, want 0 (off)", got)
	}
	if got := slowResponseMs(); got != 0 {
		t.Errorf("slowResponseMs = %dms, want 0 (off)", got)
	}
	// The router and the opencode-cli provider share one resolution.
	if got := providers.OpenCodeCLIGenerationTimeout(); got != 0 {
		t.Errorf("OpenCodeCLIGenerationTimeout() = %v, want 0 (off)", got)
	}
	if got := providers.SlowResponseTimeout(); got != 0 {
		t.Errorf("SlowResponseTimeout() = %v, want 0 (off)", got)
	}
	if got := providers.DefaultSlowResponseTimeout; got != 0 {
		t.Errorf("DefaultSlowResponseTimeout = %v, want 0 (off)", got)
	}

	// Global env override applies to all providers; with no cli override
	// set, opencode-cli inherits the global value.
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "1234")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")
	if got := targetTimeoutMs("mock"); got != 1234 {
		t.Errorf("generic timeout with global env = %dms, want 1234", got)
	}
	if got := targetTimeoutMs("opencode-cli"); got != 1234 {
		t.Errorf("opencode-cli timeout inheriting global env = %dms, want 1234", got)
	}

	// The cli-specific override wins over the global value for
	// opencode-cli only and must not change other providers.
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "4567")
	if got := targetTimeoutMs("mock"); got != 1234 {
		t.Errorf("generic timeout with cli env = %dms, want 1234", got)
	}
	if got := targetTimeoutMs("opencode-cli"); got != 4567 {
		t.Errorf("opencode-cli timeout with cli env = %dms, want 4567", got)
	}
	if got := providers.OpenCodeCLIGenerationTimeout(); got != 4567*time.Millisecond {
		t.Errorf("OpenCodeCLIGenerationTimeout() with cli env = %v, want 4567ms", got)
	}

	// Cli override alone (no global override): other providers keep the
	// off (0) global default.
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "")
	if got := targetTimeoutMs("mock"); got != 0 {
		t.Errorf("generic timeout with cli env only = %dms, want 0 (off)", got)
	}
	if got := targetTimeoutMs("opencode-cli"); got != 4567 {
		t.Errorf("opencode-cli timeout with cli env only = %dms, want 4567", got)
	}

	// Explicit zero is a setting (off), not "unset": a zero global turns
	// every provider off when the cli var is unset, and a zero cli var
	// turns only opencode-cli off even when the global budget is positive.
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "0")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")
	if got := targetTimeoutMs("mock"); got != 0 {
		t.Errorf("generic timeout with zero global env = %dms, want 0 (off)", got)
	}
	if got := targetTimeoutMs("opencode-cli"); got != 0 {
		t.Errorf("opencode-cli timeout with zero global env = %dms, want 0 (off)", got)
	}
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "1234")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "0")
	if got := targetTimeoutMs("mock"); got != 1234 {
		t.Errorf("generic timeout with zero cli env = %dms, want 1234", got)
	}
	if got := targetTimeoutMs("opencode-cli"); got != 0 {
		t.Errorf("opencode-cli timeout with zero cli env = %dms, want 0 (off)", got)
	}
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "120000")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")
	if got := targetTimeoutMs("mock"); got != 120000 {
		t.Errorf("generic timeout with 120s global env = %dms, want 120000", got)
	}
	if got := targetTimeout("mock"); got != 120*time.Second {
		t.Errorf("generic timeout (duration) with 120s global env = %v, want 120s", got)
	}

	// Invalid/negative env values are not settings and fall back: an
	// invalid cli value inherits the (also invalid) global default of off.
	for _, bad := range []string{"abc", "-100", "12.5", "   "} {
		t.Setenv("GOROUTE_SLOW_RESPONSE_MS", bad)
		t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", bad)
		if got := targetTimeoutMs("mock"); got != 0 {
			t.Errorf("generic timeout with env %q = %dms, want 0 (off)", bad, got)
		}
		if got := targetTimeoutMs("opencode-cli"); got != 0 {
			t.Errorf("opencode-cli timeout with env %q = %dms, want 0 (off)", bad, got)
		}
	}

	// An invalid cli override inherits a valid global override.
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "1234")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "abc")
	if got := targetTimeoutMs("opencode-cli"); got != 1234 {
		t.Errorf("opencode-cli timeout with invalid cli env = %dms, want 1234", got)
	}
}

// The off-budget helper: budget 0 (or any non-positive budget) is never
// exceeded, no matter how long a response took; a positive budget keeps
// the strict-greater-than slow-response comparison.
func TestIsSlowResponseOffBudget(t *testing.T) {
	cases := []struct {
		elapsedMs int64
		budgetMs  int64
		want      bool
	}{
		{elapsedMs: 0, budgetMs: 0, want: false},
		{elapsedMs: 1, budgetMs: 0, want: false},
		{elapsedMs: 300000, budgetMs: 0, want: false},
		{elapsedMs: 100000, budgetMs: -1, want: false},
		{elapsedMs: 99, budgetMs: 100, want: false},
		{elapsedMs: 100, budgetMs: 100, want: false},
		{elapsedMs: 101, budgetMs: 100, want: true},
	}
	for _, tc := range cases {
		if got := isSlowResponse(tc.elapsedMs, tc.budgetMs); got != tc.want {
			t.Errorf("isSlowResponse(elapsed=%d, budget=%d) = %v, want %v", tc.elapsedMs, tc.budgetMs, got, tc.want)
		}
	}
}

// callUpstream with a 0 timeout must not arm a timer: a call slower than
// 0 (any real call) completes, is not marked timedOut, and its context
// is not cancelled underneath it. This fails on the pre-change code,
// where AfterFunc(0) fired immediately.
func TestCallUpstreamZeroTimeoutIsOff(t *testing.T) {
	res := callUpstream(context.Background(), 0, func(ctx context.Context) (io.ReadCloser, bool, int, error) {
		select {
		case <-ctx.Done():
			return nil, false, 0, ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
		return io.NopCloser(bytes.NewReader([]byte("ok"))), false, http.StatusOK, nil
	})
	if res.timedOut {
		t.Error("zero timeout must be off: call marked timedOut")
	}
	if res.err != nil || res.status != http.StatusOK {
		t.Fatalf("zero timeout call: status=%d err=%v, want 200/nil", res.status, res.err)
	}
	if res.body != nil {
		res.body.Close()
	}

	// Negative timeouts are off too, never an already-expired timer.
	res = callUpstream(context.Background(), -time.Second, func(ctx context.Context) (io.ReadCloser, bool, int, error) {
		if err := ctx.Err(); err != nil {
			return nil, false, 0, err
		}
		return io.NopCloser(bytes.NewReader([]byte("ok"))), false, http.StatusOK, nil
	})
	if res.timedOut || res.err != nil || res.status != http.StatusOK {
		t.Errorf("negative timeout call: timedOut=%v status=%d err=%v, want false/200/nil", res.timedOut, res.status, res.err)
	}
	if res.body != nil {
		res.body.Close()
	}
}

// Off budget must not disable caller cancellation: cancelling the parent
// context still aborts the in-flight call, and that abort is NOT a
// timeout (timedOut stays false).
func TestCallUpstreamOffStillHonoursParentCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res := callUpstream(ctx, 0, func(ctx context.Context) (io.ReadCloser, bool, int, error) {
		<-ctx.Done()
		return nil, false, 0, ctx.Err()
	})
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("parent cancel took %s to abort an off-budget call", elapsed)
	}
	if res.timedOut {
		t.Error("parent cancellation must not be marked timedOut")
	}
	if res.err == nil {
		t.Fatal("off-budget call blocked on ctx must return the parent cancellation error")
	}
}

// Positive-budget behaviour of callUpstream is unchanged: a call that
// blocks past the budget is cancelled and marked timedOut.
func TestCallUpstreamPositiveTimeoutStillFires(t *testing.T) {
	res := callUpstream(context.Background(), 30*time.Millisecond, func(ctx context.Context) (io.ReadCloser, bool, int, error) {
		<-ctx.Done()
		return nil, false, 0, ctx.Err()
	})
	if !res.timedOut {
		t.Error("positive timeout: call blocked past budget must be marked timedOut")
	}
}

// KEY REGRESSION (combo path): with the budget OFF (explicit
// GOROUTE_SLOW_RESPONSE_MS=0), a response that takes any real time
// (150ms >> 0) must succeed on the first target — not be counted as a
// slow response, cooled down, or failed over.
func TestRouterComboOffBudgetSlowSuccessSucceedsWithoutCooldown(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "0")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")

	slow := &timedProvider{id: "off-slow-combo", typ: "mock", delay: 150 * time.Millisecond}
	backup := &mockProvider{id: "off-backup-combo"}

	r := NewRouter()
	r.RegisterProvider(slow)
	r.RegisterProvider(backup)
	r.RegisterCombo("off-budget-combo", "failover", []Target{
		{ProviderID: "off-slow-combo", Model: "some-model"},
		{ProviderID: "off-backup-combo", Model: "some-model"},
	})

	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "off-budget-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK || meta == nil || meta.ProviderID != "off-slow-combo" {
		t.Fatalf("expected off-slow-combo to serve under off budget, status=%d meta=%+v", status, meta)
	}
	if backup.callCount != 0 {
		t.Errorf("backup must not be called under off budget, got %d", backup.callCount)
	}
	if resilience.GlobalCooldown.IsCooling("off-slow-combo", "some-model") {
		t.Error("off-budget slow success must not cool the target down")
	}
}

// KEY REGRESSION (direct-failover path): same off-budget guarantee on
// the no-combo candidate path, where the slow-response check lives at
// the other site.
func TestRouterDirectOffBudgetSlowSuccessSucceedsWithoutCooldown(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "0")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")

	slow := &timedProvider{id: "a-off-direct", typ: "mock", delay: 150 * time.Millisecond}
	backup := &mockProvider{id: "b-off-direct-backup"}

	r := NewRouter()
	r.RegisterProvider(slow)
	r.RegisterProvider(backup)

	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "unknown/off-direct-model",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK || meta == nil || meta.ProviderID != "a-off-direct" {
		t.Fatalf("expected a-off-direct to serve under off budget, status=%d meta=%+v", status, meta)
	}
	if backup.callCount != 0 {
		t.Errorf("backup must not be called under off budget, got %d", backup.callCount)
	}
	if resilience.GlobalCooldown.IsCooling("a-off-direct", "unknown/off-direct-model") {
		t.Error("off-budget slow success must not cool the target down (direct path)")
	}
}

// A cli target slower than the global budget (shrunk via env for the test)
// but inside its cli-specific override must succeed, not fail over.
func TestRouterComboOpenCodeCLISlowButWithinBudgetSucceeds(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "50")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")

	cli := &timedProvider{id: "local-cli", typ: "opencode-cli", delay: 300 * time.Millisecond}
	backup := &mockProvider{id: "backup"}

	r := NewRouter()
	r.RegisterProvider(cli)
	r.RegisterProvider(backup)
	r.RegisterCombo("cli-combo", "failover", []Target{
		{ProviderID: "local-cli", Model: "opencode/hy4-flash-free"},
		{ProviderID: "backup", Model: "opencode/hy4-flash-free"},
	})

	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "cli-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	if meta == nil || meta.ProviderID != "local-cli" {
		t.Fatalf("expected local-cli to serve, got meta=%+v", meta)
	}
	if backup.callCount != 0 {
		t.Errorf("backup must not be called, got %d", backup.callCount)
	}
}

// A hung cli target must still hit its (finite) budget and fail over.
func TestRouterComboOpenCodeCLIHungFailsOverWithinBudget(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "50")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "200")

	cli := &timedProvider{id: "hung-cli", typ: "opencode-cli", block: true}
	backup := &mockProvider{id: "backup"}

	r := NewRouter()
	r.RegisterProvider(cli)
	r.RegisterProvider(backup)
	r.RegisterCombo("hung-cli-combo", "failover", []Target{
		{ProviderID: "hung-cli", Model: "opencode/hy4-flash-free"},
		{ProviderID: "backup", Model: "opencode/hy4-flash-free"},
	})

	start := time.Now()
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "hung-cli-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK || meta == nil || meta.ProviderID != "backup" {
		t.Fatalf("expected backup after hung cli timeout, status=%d meta=%+v", status, meta)
	}
	if elapsed > 3*time.Second {
		t.Errorf("failover took %s, want within the cli budget + slack", elapsed)
	}
	if cli.calls != 1 {
		t.Errorf("hung cli calls = %d, want 1 (timeout breaks, no in-place retry)", cli.calls)
	}
}

// Non-cli providers use the global budget: a target slower than
// GOROUTE_SLOW_RESPONSE_MS (here shrunk via env for the test; the unset
// default is off, pinned in TestTargetTimeoutMsProviderAware) times
// out and fails over, unaffected by the cli-specific override.
func TestRouterComboGenericProviderTimeoutUnchanged(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "100")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")

	slow := &timedProvider{id: "slow-mock", typ: "mock", block: true}
	backup := &mockProvider{id: "backup"}

	r := NewRouter()
	r.RegisterProvider(slow)
	r.RegisterProvider(backup)
	r.RegisterCombo("slow-combo", "failover", []Target{
		{ProviderID: "slow-mock", Model: "some-model"},
		{ProviderID: "backup", Model: "some-model"},
	})

	start := time.Now()
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "slow-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK || meta == nil || meta.ProviderID != "backup" {
		t.Fatalf("expected backup after generic timeout, status=%d meta=%+v", status, meta)
	}
	if elapsed > 3*time.Second {
		t.Errorf("generic failover took %s, want ~100ms + slack", elapsed)
	}
}

// The direct-failover path (no combo, no provider prefix match) enforces
// the same global budget as the combo cascade: a hung non-cli provider
// times out per GOROUTE_SLOW_RESPONSE_MS (off by default, pinned in
// TestTargetTimeoutMsProviderAware) and fails over to the next candidate.
// Candidate order is ID order, so a-direct-hung is tried first. This test
// is path coverage for the direct-failover path rather than delta-pinning:
// the delta itself is pinned by TestTargetTimeoutMsProviderAware.
func TestRouterDirectGenericProviderTimeout(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "100")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")

	hung := &timedProvider{id: "a-direct-hung", typ: "mock", block: true}
	backup := &mockProvider{id: "b-direct-backup"}

	r := NewRouter()
	r.RegisterProvider(hung)
	r.RegisterProvider(backup)

	start := time.Now()
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "unknown/direct-timeout-model",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK || meta == nil || meta.ProviderID != "b-direct-backup" {
		t.Fatalf("expected b-direct-backup after direct generic timeout, status=%d meta=%+v", status, meta)
	}
	if elapsed > 3*time.Second {
		t.Errorf("direct generic failover took %s, want ~100ms + slack", elapsed)
	}
	if hung.calls != 1 {
		t.Errorf("hung direct provider calls = %d, want 1 (timeout breaks, no in-place retry)", hung.calls)
	}
}
func (m *mockProvider) IsHealthy() bool {
	return true
}

func (m *mockProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	m.callCount++
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	if m.shouldFail {
		return io.NopCloser(bytes.NewReader([]byte("rate limited"))), false, m.failCode, nil
	}
	return io.NopCloser(bytes.NewReader([]byte("success from " + m.id))), false, http.StatusOK, nil
}

func (m *mockProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "claude-3-7-sonnet", Object: "model"}}, nil
}

func (m *mockProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return &providers.EmbeddingResponse{
		Object: "list",
		Model:  req.Model,
		Data:   []providers.EmbeddingItem{{Object: "embedding", Index: 0, Embedding: []float64{0.1, 0.2}}},
	}, nil
}

func TestRouterFailoverCascade(t *testing.T) {
	primary := &mockProvider{id: "primary", shouldFail: true, failCode: http.StatusTooManyRequests} // 429
	backup := &mockProvider{id: "backup", shouldFail: false}

	r := NewRouter()
	r.RegisterProvider(primary)
	r.RegisterProvider(backup)

	r.RegisterCombo("smart-model", "failover", []Target{
		{ProviderID: "primary", Model: "claude-3-7-sonnet"},
		{ProviderID: "backup", Model: "claude-3-7-sonnet"},
	})

	req := &providers.ChatRequest{
		Model: "smart-model",
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "hi"},
		},
	}

	body, _, status, meta, err := r.ExecuteEx(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected status 200, got %d", status)
	}
	if meta == nil || meta.ProviderID != "backup" || meta.Retries != 0 {
		t.Errorf("expected backup route meta with retries=0, got %+v", meta)
	}

	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from backup") {
		t.Errorf("expected response from backup provider, got: %s", string(resp))
	}

	if primary.callCount != 2 || backup.callCount != 1 {
		t.Errorf("expected primary called twice (initial 429 + one retry) and backup once, primary=%d, backup=%d", primary.callCount, backup.callCount)
	}
}

// flakyProvider fails the first failCount calls with failCode (and body), then
// succeeds. Used to verify in-place transient retry before failover.
type flakyProvider struct {
	id        string
	failCount int
	failCode  int
	body      string
	calls     int
}

func (m *flakyProvider) ID() string      { return m.id }
func (m *flakyProvider) Type() string    { return "mock" }
func (m *flakyProvider) IsHealthy() bool { return true }
func (m *flakyProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "claude-3-7-sonnet", Object: "model"}}, nil
}
func (m *flakyProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (m *flakyProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	m.calls++
	if m.calls <= m.failCount {
		return io.NopCloser(bytes.NewReader([]byte(m.body))), false, m.failCode, nil
	}
	return io.NopCloser(bytes.NewReader([]byte("success from " + m.id))), false, http.StatusOK, nil
}

func TestRouterTransientRetryBeforeFailover(t *testing.T) {
	// Fails once with a transient 500 then succeeds on the in-place retry.
	flaky := &flakyProvider{id: "flaky", failCount: 1, failCode: http.StatusInternalServerError, body: "upstream boom"}
	backup := &mockProvider{id: "backup"}

	r := NewRouter()
	r.RegisterProvider(flaky)
	r.RegisterProvider(backup)
	r.RegisterCombo("retry-combo", "failover", []Target{
		{ProviderID: "flaky", Model: "claude-3-7-sonnet"},
		{ProviderID: "backup", Model: "claude-3-7-sonnet"},
	})

	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "retry-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected 200 after in-place retry, got %d", status)
	}
	if meta == nil || meta.ProviderID != "flaky" || meta.Retries != 1 {
		t.Errorf("expected flaky route meta with retries=1, got %+v", meta)
	}
	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from flaky") {
		t.Errorf("expected flaky provider to serve after retry, got: %s", string(resp))
	}
	if flaky.calls != 2 {
		t.Errorf("expected flaky provider called twice (1 retry), got %d", flaky.calls)
	}
	if backup.callCount != 0 {
		t.Errorf("expected backup NOT called when retry succeeded, got %d", backup.callCount)
	}
}

func TestRouterRateLimitRetryBeforeFailover(t *testing.T) {
	// Fails once with 429; router waits 1.5s and retries the same provider once.
	flaky := &flakyProvider{id: "flaky-429", failCount: 1, failCode: http.StatusTooManyRequests, body: "rate limited"}
	backup := &mockProvider{id: "backup"}

	r := NewRouter()
	r.RegisterProvider(flaky)
	r.RegisterProvider(backup)
	r.RegisterCombo("retry-429-combo", "failover", []Target{
		{ProviderID: "flaky-429", Model: "claude-3-7-sonnet"},
		{ProviderID: "backup", Model: "claude-3-7-sonnet"},
	})

	start := time.Now()
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "retry-429-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected 200 after 429 retry, got %d", status)
	}
	if meta == nil || meta.ProviderID != "flaky-429" || meta.Retries != 1 {
		t.Errorf("expected flaky-429 route meta with retries=1, got %+v", meta)
	}
	if elapsed < rateLimitRetryDelay {
		t.Errorf("expected at least %s before retry, got %s", rateLimitRetryDelay, elapsed)
	}
	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from flaky-429") {
		t.Errorf("expected flaky-429 provider to serve after retry, got: %s", string(resp))
	}
	if flaky.calls != 2 {
		t.Errorf("expected flaky-429 provider called twice (initial + one retry), got %d", flaky.calls)
	}
	if backup.callCount != 0 {
		t.Errorf("expected backup NOT called when 429 retry succeeded, got %d", backup.callCount)
	}
}

func TestRouterDirectProviderRateLimitRetry(t *testing.T) {
	flaky := &flakyProvider{id: "direct-429", failCount: 1, failCode: http.StatusTooManyRequests, body: "rate limited"}

	r := NewRouter()
	r.RegisterProvider(flaky)

	start := time.Now()
	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    "direct-429/claude-3-7-sonnet",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected 200 after direct 429 retry, got %d", status)
	}
	if meta == nil || meta.ProviderID != "direct-429" || meta.Retries != 1 {
		t.Errorf("expected direct-429 route meta with retries=1, got %+v", meta)
	}
	if elapsed < rateLimitRetryDelay {
		t.Errorf("expected at least %s before retry, got %s", rateLimitRetryDelay, elapsed)
	}
	if flaky.calls != 2 {
		t.Errorf("expected direct provider called twice (initial + one retry), got %d", flaky.calls)
	}
}

func TestRouterQuotaExhaustedProviderSkipped(t *testing.T) {
	// Both targets belong to the same provider; the first returns a quota-exhausted
	// 429. The second same-provider target must be skipped (no double cascade),
	// and the request must fall through to the healthy backup provider.
	q := &flakyProvider{id: "quota-prov", failCount: 99, failCode: http.StatusTooManyRequests, body: "daily quota exceeded"}
	good := &mockProvider{id: "good-prov"}

	r := NewRouter()
	r.RegisterProvider(q)
	r.RegisterProvider(good)
	r.RegisterCombo("quota-skip-combo", "failover", []Target{
		{ProviderID: "quota-prov", Model: "claude-3-7-sonnet"},
		{ProviderID: "quota-prov", Model: "claude-3-5-sonnet"},
		{ProviderID: "good-prov", Model: "claude-3-7-sonnet"},
	})

	body, _, status, err := r.Execute(context.Background(), &providers.ChatRequest{
		Model:    "quota-skip-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected 200 from good-prov, got %d", status)
	}
	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from good-prov") {
		t.Errorf("expected good-prov response, got: %s", string(resp))
	}
	// The FIRST quota-prov target gets its initial 429 plus the one retry;
	// after that final failure the second same-provider target is skipped.
	if q.calls != 2 {
		t.Errorf("expected quota-prov called twice (initial + 429 retry; second target skipped), got %d", q.calls)
	}
	if good.callCount != 1 {
		t.Errorf("expected good-prov called once, got %d", good.callCount)
	}
}

func TestRouterLowestLatencyStrategy(t *testing.T) {
	fastProv := &mockProvider{id: "fast-prov"}
	slowProv := &mockProvider{id: "slow-prov"}

	r := NewRouter()
	r.RegisterProvider(fastProv)
	r.RegisterProvider(slowProv)

	// Simulate latency telemetry: fast = 45ms, slow = 320ms
	r.RecordTargetLatency("fast-prov", "gpt-4o", 45)
	r.RecordTargetLatency("slow-prov", "gpt-4o", 320)

	r.RegisterCombo("low-latency-combo", "lowest_latency", []Target{
		{ProviderID: "slow-prov", Model: "gpt-4o"},
		{ProviderID: "fast-prov", Model: "gpt-4o"},
	})

	req := &providers.ChatRequest{
		Model: "low-latency-combo",
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "test"},
		},
	}

	body, _, status, err := r.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected status 200, got %d", status)
	}

	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from fast-prov") {
		t.Errorf("expected fast-prov to be chosen first due to lowest latency, got: %s", string(resp))
	}

	if fastProv.callCount != 1 || slowProv.callCount != 0 {
		t.Errorf("expected only fast-prov called, fast=%d, slow=%d", fastProv.callCount, slowProv.callCount)
	}
}

func TestRouterQuotaWeightedStrategy(t *testing.T) {
	depletedProv := &mockProvider{id: "depleted-prov"}
	highQuotaProv := &mockProvider{id: "high-quota-prov"}

	r := NewRouter()
	r.RegisterProvider(depletedProv)
	r.RegisterProvider(highQuotaProv)

	r.RegisterCombo("quota-combo", "quota_weighted", []Target{
		{ProviderID: "depleted-prov", Model: "claude-3-5-sonnet", QuotaPercent: 5.0},
		{ProviderID: "high-quota-prov", Model: "claude-3-5-sonnet", QuotaPercent: 95.0},
	})

	req := &providers.ChatRequest{
		Model: "quota-combo",
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "test"},
		},
	}

	body, _, status, err := r.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected status 200, got %d", status)
	}

	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from high-quota-prov") {
		t.Errorf("expected high-quota-prov to be selected first, got: %s", string(resp))
	}

	if highQuotaProv.callCount != 1 || depletedProv.callCount != 0 {
		t.Errorf("expected high-quota-prov called first, high=%d, depleted=%d", highQuotaProv.callCount, depletedProv.callCount)
	}
}

func TestRouterEWMAAccuracy(t *testing.T) {
	r := NewRouter()

	// Initial sample: 100ms -> EWMA = 100
	r.RecordTargetLatency("provA", "model1", 100)
	m1 := r.GetTargetMetrics("provA", "model1")
	if m1.EWMALatencyMs != 100.0 || m1.SampleCount != 1 {
		t.Fatalf("expected initial EWMA 100.0, got %f", m1.EWMALatencyMs)
	}

	// Second sample: 200ms -> EWMA = 0.25*200 + 0.75*100 = 50 + 75 = 125
	r.RecordTargetLatency("provA", "model1", 200)
	m2 := r.GetTargetMetrics("provA", "model1")
	if math.Abs(m2.EWMALatencyMs-125.0) > 0.001 || m2.SampleCount != 2 {
		t.Fatalf("expected EWMA 125.0, got %f", m2.EWMALatencyMs)
	}

	// Quota setter check
	r.SetTargetQuota("provA", "model1", 72.5)
	m3 := r.GetTargetMetrics("provA", "model1")
	if m3.QuotaPercent != 72.5 {
		t.Fatalf("expected QuotaPercent 72.5, got %f", m3.QuotaPercent)
	}
}

func TestNestedCombosCascade(t *testing.T) {
	provA := &mockProvider{id: "prov-a", shouldFail: true, failCode: http.StatusTooManyRequests}
	provB := &mockProvider{id: "prov-b", shouldFail: false}

	r := NewRouter()
	r.RegisterProvider(provA)
	r.RegisterProvider(provB)

	// Sub-combo 1: fast-tier (fails)
	r.RegisterCombo("fast-tier", "failover", []Target{
		{ProviderID: "prov-a", Model: "claude-haiku"},
	})

	// Sub-combo 2: heavy-tier (succeeds)
	r.RegisterCombo("heavy-tier", "failover", []Target{
		{ProviderID: "prov-b", Model: "claude-sonnet"},
	})

	// Master combo referencing both sub-combos
	r.RegisterCombo("master-resilient", "failover", []Target{
		{ProviderID: "combo", Model: "fast-tier"},
		{ProviderID: "combo", Model: "heavy-tier"},
	})

	req := &providers.ChatRequest{
		Model: "master-resilient",
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "hello"},
		},
	}

	body, _, status, err := r.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected status 200, got %d", status)
	}

	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from prov-b") {
		t.Errorf("expected cascade into heavy-tier prov-b, got: %s", string(resp))
	}
}

func TestNestedCombosCycleDetection(t *testing.T) {
	r := NewRouter()

	// Mutual recursive cycle: combo-a -> combo-b -> combo-a
	r.RegisterCombo("combo-a", "failover", []Target{
		{ProviderID: "combo", Model: "combo-b"},
	})
	r.RegisterCombo("combo-b", "failover", []Target{
		{ProviderID: "combo", Model: "combo-a"},
	})

	req := &providers.ChatRequest{
		Model: "combo-a",
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "hello"},
		},
	}

	_, _, status, err := r.Execute(context.Background(), req)
	if err == nil {
		t.Fatalf("expected loop error, got nil")
	}
	if status != http.StatusLoopDetected && status != http.StatusServiceUnavailable {
		t.Errorf("expected 508 Loop Detected, got %d", status)
	}
}

type schemaEdgeCaseProvider struct {
	id         string
	shouldFail bool
	failCode   int
	callCount  int
	lastReq    *providers.ChatRequest
}

func (m *schemaEdgeCaseProvider) ID() string      { return m.id }
func (m *schemaEdgeCaseProvider) Type() string    { return "mock" }
func (m *schemaEdgeCaseProvider) IsHealthy() bool { return true }
func (m *schemaEdgeCaseProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "claude-3-7-sonnet", Object: "model"}}, nil
}
func (m *schemaEdgeCaseProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (m *schemaEdgeCaseProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	m.callCount++
	m.lastReq = req

	if m.shouldFail {
		return io.NopCloser(bytes.NewReader([]byte("rate limited"))), false, m.failCode, nil
	}

	// Simulate returning valid JSON but invalid schema data for email
	resp := map[string]interface{}{
		"id": "chatcmpl-test",
		"choices": []map[string]interface{}{
			{
				"message": map[string]interface{}{
					"role": "assistant",
					"tool_calls": []map[string]interface{}{
						{
							"id":   "call_abc123",
							"type": "function",
							"function": map[string]interface{}{
								"name":      "subscribe",
								"arguments": `{"email":"not-an-email"}`,
							},
						},
					},
				},
				"finish_reason": "tool_calls",
			},
		},
	}
	b, _ := json.Marshal(resp)
	return io.NopCloser(bytes.NewReader(b)), false, http.StatusOK, nil
}

// TestRouterFailoverSchemaPreservation verifies that GoRoute properly maintains
// application-level constraints (like format: email) during provider failovers.
// Note: GoRoute acts as a transparent gateway; it preserves the schema but does
// not independently validate or enforce the generated tool-call arguments.
func TestRouterFailoverSchemaPreservation(t *testing.T) {
	primary := &schemaEdgeCaseProvider{id: "primaryEdge", shouldFail: true, failCode: http.StatusTooManyRequests} // 429
	backup := &schemaEdgeCaseProvider{id: "backupEdge", shouldFail: false}

	r := NewRouter()
	r.RegisterProvider(primary)
	r.RegisterProvider(backup)

	r.RegisterCombo("smart-model-edge", "failover", []Target{
		{ProviderID: "primaryEdge", Model: "claude-3-7-sonnet"},
		{ProviderID: "backupEdge", Model: "claude-3-7-sonnet"},
	})

	req := &providers.ChatRequest{
		Model: "smart-model-edge",
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "subscribe me"},
		},
		Tools: []interface{}{
			map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name": "subscribe",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"email": map[string]interface{}{
								"type":   "string",
								"format": "email",
							},
						},
						"required": []string{"email"},
					},
				},
			},
		},
	}

	body, _, status, err := r.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if status != http.StatusOK {
		t.Errorf("expected status 200, got %d", status)
	}

	// Verify failover happened after the primary's one 429 retry.
	if primary.callCount != 2 || backup.callCount != 1 {
		t.Errorf("expected primary called twice (initial 429 + one retry) and backup once, primary=%d, backup=%d", primary.callCount, backup.callCount)
	}

	// Verify schema was preserved
	if backup.lastReq == nil || len(backup.lastReq.Tools) == 0 {
		t.Fatalf("expected tools to be passed to backup provider")
	}

	toolMap, ok := backup.lastReq.Tools[0].(map[string]interface{})
	if !ok {
		t.Fatalf("expected tool to be a map")
	}
	funcMap, ok := toolMap["function"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected function to be a map")
	}
	paramsMap, ok := funcMap["parameters"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected parameters to be a map")
	}
	propsMap, ok := paramsMap["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected properties to be a map")
	}
	emailProp, ok := propsMap["email"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected email property to be a map")
	}
	if emailProp["format"] != "email" {
		t.Errorf("expected email format to be preserved, got %v", emailProp["format"])
	}

	// Verify response from backup containing invalid email was successfully passed back
	resp, _ := io.ReadAll(body)
	respStr := string(resp)
	if !strings.Contains(respStr, `"not-an-email"`) && !strings.Contains(respStr, `\"not-an-email\"`) {
		t.Errorf("expected response to contain invalid email, got %s", respStr)
	}
}

// A disabled provider is never registered, so a combo target pointing at it
// must be treated as a provider target even when its model string names an
// unrelated registered combo. Treating it as a nested combo would recurse
// into that combo and report the wrong provider, or loop back on itself
// when the combo is the one being resolved.
func TestResolveComboTargetDisabledProviderWithComboNamedModel(t *testing.T) {
	r := NewRouter()
	r.RegisterProvider(&mockProvider{id: "fallback-provider"})
	// "slow" is deliberately not registered: it is the disabled provider.
	r.RegisterCombo("fallback", "failover", []Target{
		{ProviderID: "fallback-provider", Model: "m"},
	})
	r.RegisterCombo("outer", "failover", []Target{
		{ProviderID: "slow", Model: "fallback"},
	})

	got, ok := r.ResolveTarget("outer")
	if !ok {
		t.Fatal("expected a resolution, got none")
	}
	if got.ProviderID != "slow" || got.Model != "fallback" {
		t.Fatalf("got %+v, want the disabled provider's own target {slow fallback}", got)
	}
}

// The same model name on a registered provider is still a nested combo
// reference, so the registration guard does not break the shorthand.
func TestResolveComboTargetRegisteredProviderWithComboNamedModel(t *testing.T) {
	r := NewRouter()
	r.RegisterProvider(&mockProvider{id: "fallback-provider"})
	r.RegisterProvider(&mockProvider{id: "active"})
	r.RegisterCombo("fallback", "failover", []Target{
		{ProviderID: "fallback-provider", Model: "m"},
	})
	r.RegisterCombo("outer", "failover", []Target{
		{ProviderID: "active", Model: "fallback"},
	})

	got, ok := r.ResolveTarget("outer")
	if !ok {
		t.Fatal("expected a resolution, got none")
	}
	if got.ProviderID != "fallback-provider" || got.Model != "m" {
		t.Fatalf("got %+v, want the nested combo's resolution {fallback-provider m}", got)
	}
}

// The self-referential case the bug was named for: a combo whose only target
// points at a disabled provider serving a model with the combo's own name
// must not recurse into itself.
func TestResolveComboTargetDisabledProviderSelfNamedModel(t *testing.T) {
	r := NewRouter()
	r.RegisterCombo("selfish", "failover", []Target{
		{ProviderID: "slow", Model: "selfish"},
	})

	got, ok := r.ResolveTarget("selfish")
	if !ok {
		t.Fatal("expected a resolution, got none")
	}
	if got.ProviderID != "slow" || got.Model != "selfish" {
		t.Fatalf("got %+v, want {slow selfish}", got)
	}
}

// The legacy shorthand where the combo name sits in provider_id and the model
// is a plain model must keep resolving an unknown provider_id to the combo.
func TestResolveComboTargetLegacyProviderIDComboName(t *testing.T) {
	r := NewRouter()
	r.RegisterProvider(&mockProvider{id: "backup"})
	r.RegisterCombo("fast-tier", "failover", []Target{
		{ProviderID: "backup", Model: "m-legacy"},
	})
	r.RegisterCombo("outer-legacy", "failover", []Target{
		{ProviderID: "fast-tier", Model: "x"},
	})

	got, ok := r.ResolveTarget("outer-legacy")
	if !ok {
		t.Fatal("expected a resolution, got none")
	}
	if got.ProviderID != "backup" || got.Model != "m-legacy" {
		t.Fatalf("got %+v, want the legacy combo's target {backup m-legacy}", got)
	}
}

// collectLog runs fn while capturing the standard logger's output.
func collectLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	fn()
	return buf.String()
}

// The production bug (VPS log 2026-12-26): combo "plan" targets
// {combo, tokenharbor}; combo "tokenharbor" targets the disabled provider
// "tokenharbor". Because the provider is disabled it is never registered, so
// the target was re-read as the combo named tokenharbor, recursed into itself
// and returned 508 "cycle detected" on every request. It must be treated as a
// plain disabled provider target: skipped, then fall through to the backup.
func TestComboDisabledProviderTargetNotTreatedAsNestedCombo(t *testing.T) {
	backup := &mockProvider{id: "prov-backup"}
	r := NewRouter()
	r.RegisterProvider(backup)
	// Simulate Reload skipping the disabled provider: not registered, but
	// marked as a configured provider so it is known-not-a-combo.
	r.RegisterDisabledProviders([]string{"tokenharbor"})
	r.RegisterCombo("tokenharbor", "failover", []Target{
		{ProviderID: "tokenharbor", Model: "deepseek-v4.1-flash-1214"},
		{ProviderID: "tokenharbor", Model: "deepseek-v4.1-flash:free"},
	})
	r.RegisterCombo("plan", "failover", []Target{
		{ProviderID: "combo", Model: "tokenharbor"},
		{ProviderID: "prov-backup", Model: "ok"},
	})

	req := &providers.ChatRequest{
		Model:    "plan",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hello"}},
	}
	var body io.ReadCloser
	var status int
	var err error
	logs := collectLog(t, func() {
		body, _, status, err = r.Execute(context.Background(), req)
	})

	if err != nil {
		t.Fatalf("plan execute error: %v (logs:\n%s)", err, logs)
	}
	defer body.Close()
	if status != http.StatusOK {
		t.Fatalf("plan status = %d, want 200 (logs:\n%s)", status, logs)
	}
	resp, _ := io.ReadAll(body)
	if !strings.Contains(string(resp), "success from prov-backup") {
		t.Fatalf("plan served by %q, want prov-backup", string(resp))
	}
	// The tokenharbor combo is a real nested combo, so cascading into it is
	// expected exactly once (depth 1); recursing into it again is the bug.
	if n := strings.Count(logs, `Cascading into nested combo "tokenharbor"`); n != 1 {
		t.Errorf("cascaded into tokenharbor %d times, want 1 (logs:\n%s)", n, logs)
	}
	if n := strings.Count(logs, `Cascading into nested combo "tokenharbor" (depth 2)`); n != 0 {
		t.Errorf("tokenharbor was entered as a nested combo inside itself %d times (logs:\n%s)", n, logs)
	}
	if strings.Contains(logs, "cycle detected") {
		t.Errorf("cycle detected for a disabled-provider target (logs:\n%s)", logs)
	}
	if backup.callCount != 1 {
		t.Errorf("backup calls = %d, want 1", backup.callCount)
	}

	// Combo tokenharbor executed directly: its only targets are disabled, so
	// it reports "no available targets" (503), never a 508 cycle error.
	var directBody io.ReadCloser
	var directStatus int
	var directErr error
	directLogs := collectLog(t, func() {
		directBody, _, directStatus, directErr = r.Execute(context.Background(), &providers.ChatRequest{
			Model:    "tokenharbor",
			Messages: []providers.ChatMessage{{Role: "user", Content: "hello"}},
		})
	})
	if directBody != nil {
		directBody.Close()
	}
	if directErr == nil {
		t.Fatal("expected an error for a combo whose targets are all disabled")
	}
	if directStatus == http.StatusLoopDetected {
		t.Fatalf("direct status = 508, want a no-targets error, not a cycle (logs:\n%s)", directLogs)
	}
	if directStatus != http.StatusServiceUnavailable {
		t.Errorf("direct status = %d, want %d", directStatus, http.StatusServiceUnavailable)
	}
	if !strings.Contains(directErr.Error(), "no available targets") {
		t.Errorf("direct error = %v, want a no-available-targets error", directErr)
	}
	if strings.Contains(directLogs, "Cascading into nested combo") || strings.Contains(directLogs, "cycle detected") {
		t.Errorf("direct execution treated disabled targets as nested combos (logs:\n%s)", directLogs)
	}
}

// A disabled provider target must stay direct even when the disabled
// provider's name matches the combo currently executing (self-reference), so
// it can never recurse into the combo it belongs to.
func TestComboDisabledProviderSelfNameNotResolvedAsNestedCombo(t *testing.T) {
	r := NewRouter()
	// "selfish" is configured but disabled: known, never registered.
	r.RegisterDisabledProviders([]string{"selfish"})
	r.RegisterCombo("selfish", "failover", []Target{
		{ProviderID: "selfish", Model: "selfish"},
	})

	var body io.ReadCloser
	var status int
	var err error
	logs := collectLog(t, func() {
		body, _, status, err = r.Execute(context.Background(), &providers.ChatRequest{
			Model:    "selfish",
			Messages: []providers.ChatMessage{{Role: "user", Content: "hello"}},
		})
	})
	if body != nil {
		body.Close()
	}
	if err == nil {
		t.Fatal("expected an error for a combo with only a disabled target")
	}
	if status == http.StatusLoopDetected {
		t.Fatalf("status = 508, want a skipped-target error (logs:\n%s)", logs)
	}
	if status != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", status, http.StatusServiceUnavailable)
	}
	if strings.Contains(logs, "Cascading into nested combo") || strings.Contains(logs, "cycle detected") {
		t.Errorf("self-named disabled target was treated as a nested combo (logs:\n%s)", logs)
	}
}
