package router

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/resilience"
)

// blockedSuccessProvider signals entered when a call starts, then
// blocks until release is closed before returning success. It lets a
// test land a cooldown (from a parallel request, as in the
// 2026-12-14 production sequence) while this call is in flight.
type blockedSuccessProvider struct {
	id      string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *blockedSuccessProvider) ID() string   { return p.id }
func (p *blockedSuccessProvider) Type() string { return "mock" }
func (p *blockedSuccessProvider) IsHealthy() bool {
	return true
}
func (p *blockedSuccessProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "m", Object: "model"}}, nil
}
func (p *blockedSuccessProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (p *blockedSuccessProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	p.once.Do(func() { close(p.entered) })
	select {
	case <-p.release:
		return io.NopCloser(bytes.NewReader([]byte("ok from " + p.id))), false, http.StatusOK, nil
	case <-ctx.Done():
		return nil, false, 0, ctx.Err()
	}
}

type execResult struct {
	body   io.ReadCloser
	status int
	meta   *RouteMeta
	err    error
}

func executeAsync(r *Router, model string) chan execResult {
	ch := make(chan execResult, 1)
	go func() {
		body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
			Model:    model,
			Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		})
		ch <- execResult{body: body, status: status, meta: meta, err: err}
	}()
	return ch
}

func waitEntered(t *testing.T, prov *blockedSuccessProvider) {
	t.Helper()
	select {
	case <-prov.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider was not entered within 5s; cannot reproduce in-flight cooldown")
	}
}

func waitResult(t *testing.T, ch chan execResult) execResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("ExecuteEx did not return within 5s")
		return execResult{}
	}
}

// Defect 1 regression (combo cascade): a parallel request's 429
// lands a cooldown while this call is in flight; this call then
// SUCCEEDS (the quota was never exhausted). The success must clear
// the cooldown — same "providerID/model" key MarkCooldown writes —
// instead of leaving the target locked out until the TTL expires.
// Pre-marking before dispatch cannot be used here: the combo gate
// skips cooling targets, so the production sequence is reproduced
// with the cooldown landing in flight.
func TestRouterComboSuccessClearsCooldown(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "0")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")

	const pid = "cd-combo-p"
	const model = "cd-model"
	defer resilience.GlobalCooldown.Reset(pid + "/" + model)

	prov := &blockedSuccessProvider{id: pid, entered: make(chan struct{}), release: make(chan struct{})}
	r := NewRouter()
	r.RegisterProvider(prov)
	r.RegisterCombo("cd-combo", "failover", []Target{
		{ProviderID: pid, Model: model},
	})

	resCh := executeAsync(r, "cd-combo")
	waitEntered(t, prov)

	// Parallel 429 lands the cooldown while this call is in flight.
	resilience.GlobalCooldown.MarkCooldown(pid, model, http.StatusTooManyRequests, "Free usage limit reached", time.Hour)
	if !resilience.GlobalCooldown.IsCooling(pid, model) {
		t.Fatal("precondition: target must be cooling while the call is in flight")
	}
	close(prov.release)

	res := waitResult(t, resCh)
	if res.err != nil {
		t.Fatalf("unexpected error: %v", res.err)
	}
	defer res.body.Close()
	if res.status != http.StatusOK || res.meta == nil || res.meta.ProviderID != pid {
		t.Fatalf("expected %s to serve, status=%d meta=%+v", pid, res.status, res.meta)
	}
	if resilience.GlobalCooldown.IsCooling(pid, model) {
		t.Error("successful combo call must clear the provider/model cooldown (same key as MarkCooldown)")
	}
	if rem := resilience.GlobalCooldown.CooldownRemaining(pid, model); rem != 0 {
		t.Errorf("CooldownRemaining after combo success = %v, want 0", rem)
	}
}

// Defect 1 regression (direct failover, no combo): same in-flight
// production sequence on the candidate path, where the cooldown key
// is p.ID() + "/" + req.Model (the full requested model string).
func TestRouterDirectSuccessClearsCooldown(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "0")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")

	const pid = "cd-direct-p"
	const reqModel = "unknown/cd-direct-model"
	defer resilience.GlobalCooldown.Reset(pid + "/" + reqModel)

	prov := &blockedSuccessProvider{id: pid, entered: make(chan struct{}), release: make(chan struct{})}
	r := NewRouter()
	r.RegisterProvider(prov)

	resCh := executeAsync(r, reqModel)
	waitEntered(t, prov)

	resilience.GlobalCooldown.MarkCooldown(pid, reqModel, http.StatusTooManyRequests, "Free usage limit reached", time.Hour)
	if !resilience.GlobalCooldown.IsCooling(pid, reqModel) {
		t.Fatal("precondition: target must be cooling while the call is in flight")
	}
	close(prov.release)

	res := waitResult(t, resCh)
	if res.err != nil {
		t.Fatalf("unexpected error: %v", res.err)
	}
	defer res.body.Close()
	if res.status != http.StatusOK || res.meta == nil || res.meta.ProviderID != pid {
		t.Fatalf("expected %s to serve, status=%d meta=%+v", pid, res.status, res.meta)
	}
	if resilience.GlobalCooldown.IsCooling(pid, reqModel) {
		t.Error("successful direct-failover call must clear the provider/model cooldown (same key as MarkCooldown)")
	}
	if rem := resilience.GlobalCooldown.CooldownRemaining(pid, reqModel); rem != 0 {
		t.Errorf("CooldownRemaining after direct success = %v, want 0", rem)
	}
}

// Defect 1 regression (provider-prefix direct path): this branch
// has no cooling gate and no circuit-breaker success record, but a
// successful call must still clear a cooldown recorded for
// provID/modelName under the same key MarkCooldown writes.
func TestRouterPrefixDirectSuccessClearsCooldown(t *testing.T) {
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "0")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")

	const pid = "cd-prefix-p"
	const model = "cd-prefix-model"
	defer resilience.GlobalCooldown.Reset(pid + "/" + model)

	prov := &mockProvider{id: pid}
	r := NewRouter()
	r.RegisterProvider(prov)

	resilience.GlobalCooldown.MarkCooldown(pid, model, http.StatusTooManyRequests, "Free usage limit reached", time.Hour)
	if !resilience.GlobalCooldown.IsCooling(pid, model) {
		t.Fatal("precondition: target must be cooling before the call")
	}

	body, _, status, meta, err := r.ExecuteEx(context.Background(), &providers.ChatRequest{
		Model:    pid + "/" + model,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK || meta == nil || meta.ProviderID != pid {
		t.Fatalf("expected %s to serve, status=%d meta=%+v", pid, status, meta)
	}
	if resilience.GlobalCooldown.IsCooling(pid, model) {
		t.Error("successful prefix-direct call must clear the provider/model cooldown (same key as MarkCooldown)")
	}
}
