package opencodecli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// lockedLogBuffer is a goroutine-safe log sink: ChatCompletion may log
// from helper goroutines (eviction deletes, event assembly), so a plain
// bytes.Buffer would race under -race.
type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureProviderLog(t *testing.T) *lockedLogBuffer {
	t.Helper()
	buf := &lockedLogBuffer{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

// The service's model catalog reloads asynchronously: during a
// model.updated burst GET /api/model can return 200 with data:[] and
// then the populated catalog moments later. Models() must retry the
// empty-success case instead of failing the sync on the first probe:
// two empty responses then a populated one still succeed, with
// exactly three upstream hits.
func TestModelsEmptyCatalogRetriesThenSucceeds(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/model" {
			http.NotFound(w, r)
			return
		}
		if hits.Add(1) <= 2 {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"providerID": "opencode", "modelID": "big-pickle"},
				{"providerID": "opencode", "modelID": "hy4-flash-free"},
			},
		})
	}))
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v, want success after empty-success retries", err)
	}
	if len(models) != 2 || models[0].ID != "opencode/big-pickle" || models[1].ID != "opencode/hy4-flash-free" {
		t.Fatalf("models = %+v, want the populated catalog from the third probe", models)
	}
	if got := hits.Load(); got != 3 {
		t.Errorf("upstream hits = %d, want exactly 3 (2 empty + 1 populated)", got)
	}
}

// A catalog that stays empty exhausts the bounded retry budget: the
// unchanged "opencode: no models found" error returns after exactly
// the implemented number of attempts (initial probe + 4 retries).
func TestModelsEmptyCatalogFailsAfterBoundedRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	models, err := p.Models(context.Background())
	if err == nil || err.Error() != "opencode: no models found" {
		t.Fatalf("err = %v, want exactly %q (error text preserved)", err, "opencode: no models found")
	}
	if len(models) != 0 {
		t.Fatalf("models = %+v, want none on exhausted retries", models)
	}
	if got := hits.Load(); got != 5 {
		t.Errorf("upstream hits = %d, want exactly 5 (bounded budget: initial + 4 retries)", got)
	}
}

// Transport/HTTP errors keep the pre-existing behaviour: return
// immediately, no retry. Only the empty-success case retries.
func TestModelsHTTPErrorNotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	start := time.Now()
	_, err := p.Models(context.Background())
	if err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("err = %v, want the immediate HTTP 500 error", err)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("upstream hits = %d, want exactly 1 (HTTP errors are not retried)", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Models took %s on an HTTP error, want an immediate return", elapsed)
	}
}

// Cancellation during the empty-catalog retry backoff returns promptly
// with the context error instead of waiting out the full budget.
func TestModelsRetryRespectsContextCancellation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := p.Models(ctx)
		errCh <- err
	}()

	// Wait for the first (empty) probe to land, then cancel while the
	// provider is in (or about to enter) the retry backoff.
	deadline := time.Now().Add(3 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hits.Load() == 0 {
		t.Fatal("fake /api/model was never hit")
	}
	cancelledAt := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled surfaced promptly", err)
		}
		if elapsed := time.Since(cancelledAt); elapsed > 2*time.Second {
			t.Fatalf("Models returned %s after cancellation, want a prompt return (no full budget wait)", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Models did not return after context cancellation during retry backoff")
	}
}

// A failed model selection on a FRESH session is logged (session,
// model, status, error) and otherwise ignored: the turn still
// completes on the session.
func TestFreshSessionModelSelectionFailureLogged(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	fake.mu.Lock()
	fake.failModelSpec = "opencode/hy4-flash-free"
	fake.mu.Unlock()
	p := New("opencode-cli", srv.URL, "", nil)

	logBuf := captureProviderLog(t)
	body := cliMustCall(t, p, cliReq(userMessages("hello")))
	if !strings.Contains(body, "reply-1") {
		t.Fatalf("body = %s, want reply-1 (turn completes despite the failed selection)", body)
	}
	creates, _, _ := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want 1 (failed fresh selection must not churn sessions)", creates)
	}
	want := "model selection failed for session sess-1 model opencode/hy4-flash-free (status=500)"
	if got := logBuf.String(); !strings.Contains(got, want) || strings.Count(got, "model selection failed") != 1 {
		t.Errorf("log missing the fresh-session selection failure %q exactly once (log: %q)", want, got)
	}
}

// A failed model selection on a SAME-model hit is logged the same way
// and likewise ignored: one session, delta prompt, turn completes.
func TestSameModelHitModelSelectionFailureLogged(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)
	logBuf := captureProviderLog(t)

	mk := func(texts ...string) *providers.ChatRequest {
		req := cliReq(userMessages(texts...))
		req.Model = "opencode/model-a"
		req.SessionID = "conv-1"
		return req
	}
	cliMustCall(t, p, mk("hello"))

	// Arm the one-shot failure for the same-model re-issue on turn 2.
	fake.mu.Lock()
	fake.failModelSpec = "opencode/model-a"
	fake.mu.Unlock()

	body := cliMustCall(t, p, mk("hello", "again"))
	if !strings.Contains(body, "reply-2") {
		t.Fatalf("body = %s, want reply-2 (turn completes despite the failed selection)", body)
	}
	creates, deletes, prompts := fake.snapshot()
	if creates != 1 || len(deletes) != 0 {
		t.Errorf("creates=%d deletes=%v, want 1/[] (same-model failure must not churn sessions)", creates, deletes)
	}
	want := []string{"sess-1:hello", "sess-1:again"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v (delta hit preserved)", got, want)
	}
	wantLog := "model selection failed for session sess-1 model opencode/model-a (status=500)"
	if got := logBuf.String(); !strings.Contains(got, wantLog) || strings.Count(got, "model selection failed") != 1 {
		t.Errorf("log missing the same-model selection failure %q exactly once (log: %q)", wantLog, got)
	}
}

// Cross-model fallback: when the re-issue on the reused session fails
// AND the replacement selection on the fresh session also fails, both
// failures are logged (the existing single re-issue line, no
// double-logging, plus the fresh-session attempt line) and the turn
// still completes with the full history on the fresh session.
func TestCrossModelReplacementSelectionFailureLogged(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)
	logBuf := captureProviderLog(t)

	mk := func(model string, texts ...string) *providers.ChatRequest {
		req := cliReq(userMessages(texts...))
		req.Model = model
		req.SessionID = "conv-1"
		return req
	}
	cliMustCall(t, p, mk("opencode/model-a", "hello"))

	fake.mu.Lock()
	fake.failAllModelSpec = "opencode/model-b"
	fake.mu.Unlock()

	body := cliMustCall(t, p, mk("opencode/model-b", "hello", "again"))
	if !strings.Contains(body, "reply-2") || !strings.Contains(body, `"model":"model-b"`) {
		t.Fatalf("body = %s, want reply-2 from the fresh session synthesized with model-b", body)
	}
	creates, _, prompts := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (re-issue failure replaces the session)", creates)
	}
	want := []string{"sess-1:hello", "sess-2:hello\n\nagain"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v (full history on the fresh session)", got, want)
	}
	wantModels := []string{
		"sess-1=opencode/model-a",
		"sess-1=opencode/model-b", // rejected re-issue
		"sess-2=opencode/model-b", // failed fresh-session replacement selection
	}
	if got := fake.modelCallLog(); fmt.Sprint(got) != fmt.Sprint(wantModels) {
		t.Errorf("model calls = %v, want %v", got, wantModels)
	}
	logged := logBuf.String()
	if n := strings.Count(logged, "model re-issue on reused session failed"); n != 1 {
		t.Errorf("cross-model re-issue logged %d times, want exactly once (log: %q)", n, logged)
	}
	wantLog := "model selection failed for session sess-2 model opencode/model-b (status=500)"
	if !strings.Contains(logged, wantLog) || !strings.Contains(logged, "fresh-session attempt") || strings.Count(logged, "model selection failed") != 1 {
		t.Errorf("log missing the fresh-session replacement failure %q (fresh-session attempt) exactly once (log: %q)", wantLog, logged)
	}
}
