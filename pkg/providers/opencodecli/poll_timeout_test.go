package opencodecli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// newPollTestServer builds a minimal explicit-URL opencode service. The
// message endpoint stays empty until replyAt (relative to server start),
// then returns one assistant reply. Interrupt calls are counted.
func newPollTestServer(replyAt time.Duration) (*httptest.Server, *atomic.Int32) {
	start := time.Now()
	var interrupts atomic.Int32
	empty := []byte(`{"data":[]}`)
	reply := []byte(`{"data":[{"type":"assistant","time":{"created":1.0},"content":[{"type":"text","text":"late reply"}]}]}`)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-1"})
	})
	mux.HandleFunc("/api/session/sess-1/model", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/prompt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/interrupt", func(w http.ResponseWriter, r *http.Request) {
		interrupts.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"interrupted": true})
	})
	mux.HandleFunc("/api/experimental/session/sess-1/wait", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})
	mux.HandleFunc("/api/session/sess-1/message", func(w http.ResponseWriter, r *http.Request) {
		if time.Since(start) >= replyAt {
			w.Write(reply)
		} else {
			w.Write(empty)
		}
	})
	return httptest.NewServer(mux), &interrupts
}

func shrinkPollInterval(t *testing.T) {
	t.Helper()
	old := pollInterval
	pollInterval = 10 * time.Millisecond
	t.Cleanup(func() { pollInterval = old })
}

// A reply that arrives after the old fixed 30s poll tail would have given
// up is still bounded by the shared generation budget instead: with the
// budget shrunk via env, a reply inside it succeeds through polling.
func TestPollWaitsWithinGenerationBudget(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")

	srv, interrupts := newPollTestServer(400 * time.Millisecond)
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v (status %d)", err, status)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if !strings.Contains(string(data), "late reply") {
		t.Fatalf("unexpected body: %s", data)
	}
	if n := interrupts.Load(); n != 0 {
		t.Errorf("successful poll must not interrupt the session, got %d interrupts", n)
	}
}

// With no reply inside the generation budget the poll gives up finitely
// and interrupts the orphaned session on the service.
func TestPollDeadlineInterruptsSession(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "250")

	srv, interrupts := newPollTestServer(time.Hour)
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	start := time.Now()
	_, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "generation timed out") {
		t.Fatalf("want generation-timeout error at deadline, got %v", err)
	}
	if status != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want %d", status, http.StatusGatewayTimeout)
	}
	if elapsed > 3*time.Second {
		t.Errorf("poll deadline took %s, want ~250ms + slack", elapsed)
	}
	if n := interrupts.Load(); n != 1 {
		t.Errorf("deadline expiry must interrupt the session exactly once, got %d interrupts", n)
	}
}

// newHungWaitTestServer is like newPollTestServer except /wait blocks
// until the client goes away (or a generous failsafe), so a call that
// fails to bound /wait visibly overruns the generation budget instead
// of hanging the test forever.
func newHungWaitTestServer() (*httptest.Server, *atomic.Int32) {
	var interrupts atomic.Int32
	reply := []byte(`{"data":[{"type":"assistant","time":{"created":1.0},"content":[{"type":"text","text":"after wait"}]}]}`)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-1"})
	})
	mux.HandleFunc("/api/session/sess-1/model", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/prompt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/interrupt", func(w http.ResponseWriter, r *http.Request) {
		interrupts.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"interrupted": true})
	})
	mux.HandleFunc("/api/experimental/session/sess-1/wait", func(w http.ResponseWriter, r *http.Request) {
		// Reading the body first arms the server's conn-close
		// notification (r.Context cancellation) while parked below.
		_, _ = io.ReadAll(r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	})
	mux.HandleFunc("/api/session/sess-1/message", func(w http.ResponseWriter, r *http.Request) {
		w.Write(reply)
	})
	return httptest.NewServer(mux), &interrupts
}

// A hung /wait on the direct provider path (no router timeout there)
// must fail within the shared generation budget — not run to the
// 10-minute http.Client timeout — and interrupt the session.
func TestHungWaitFailsWithinGenerationBudget(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "250")

	srv, interrupts := newHungWaitTestServer()
	defer func() {
		// The /wait handler is still parked when the budget fires;
		// close client connections so Server.Close does not wait out
		// the handler failsafe.
		srv.CloseClientConnections()
		srv.Close()
	}()

	p := New("opencode-cli", srv.URL, "", nil)
	start := time.Now()
	_, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("want error when /wait hangs past the generation budget")
	}
	if elapsed > 3*time.Second {
		t.Errorf("hung /wait took %s, want ~250ms budget + interrupt slack", elapsed)
	}
	if status != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want %d", status, http.StatusGatewayTimeout)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "generation timed out") {
		t.Errorf("err = %v, want generation-timeout wrapping context.DeadlineExceeded", err)
	}
	if n := interrupts.Load(); n != 1 {
		t.Errorf("budget expiry during /wait must interrupt the session exactly once, got %d interrupts", n)
	}
}

// Budget expiry must surface one consistent shape wherever it fires:
// hung /wait and hung poll both yield 504 wrapping
// context.DeadlineExceeded (the router's timeout treatment: retryable,
// then fail over), and both interrupt the session.
func TestGenerationBudgetExpirySameShapeWaitAndPoll(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "250")

	req := &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}

	waitSrv, waitInterrupts := newHungWaitTestServer()
	defer func() {
		waitSrv.CloseClientConnections()
		waitSrv.Close()
	}()
	_, _, waitStatus, waitErr := New("opencode-cli", waitSrv.URL, "", nil).ChatCompletion(context.Background(), req)

	pollSrv, pollInterrupts := newPollTestServer(time.Hour)
	defer pollSrv.Close()
	_, _, pollStatus, pollErr := New("opencode-cli", pollSrv.URL, "", nil).ChatCompletion(context.Background(), req)

	for phase, tc := range map[string]struct {
		status     int
		err        error
		interrupts int32
	}{
		"wait": {waitStatus, waitErr, waitInterrupts.Load()},
		"poll": {pollStatus, pollErr, pollInterrupts.Load()},
	} {
		if tc.err == nil || !errors.Is(tc.err, context.DeadlineExceeded) {
			t.Errorf("%s: err = %v, want wrapping context.DeadlineExceeded", phase, tc.err)
		}
		if tc.status != http.StatusGatewayTimeout {
			t.Errorf("%s: status = %d, want %d", phase, tc.status, http.StatusGatewayTimeout)
		}
		if tc.interrupts != 1 {
			t.Errorf("%s: budget expiry must interrupt the session exactly once, got %d interrupts", phase, tc.interrupts)
		}
	}
	if waitErr != nil && pollErr != nil && waitErr.Error() != pollErr.Error() {
		t.Errorf("wait err %q != poll err %q, want identical generation-timeout shape", waitErr, pollErr)
	}
}

// The synthesized streaming passthrough is unaffected by the budget
// context: a reply inside the budget still streams to the caller.
func TestStreamingReplyWithinGenerationBudget(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")

	srv, _ := newPollTestServer(0)
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	body, isStream, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v (status %d)", err, status)
	}
	defer body.Close()
	if !isStream {
		t.Fatal("streaming caller must get the synthesized SSE stream")
	}
	data, _ := io.ReadAll(body)
	if !strings.Contains(string(data), "late reply") || !strings.Contains(string(data), "[DONE]") {
		t.Fatalf("unexpected streamed body: %s", data)
	}
}

// Cancelling the caller's context (e.g. the router's timeout) while
// polling must interrupt the session instead of leaving the service
// generating into the void.
func TestPollContextCancelInterruptsSession(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")

	srv, interrupts := newPollTestServer(time.Hour)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	p := New("opencode-cli", srv.URL, "", nil)
	_, _, _, err := p.ChatCompletion(ctx, &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err == nil {
		t.Fatal("want error after context cancellation")
	}
	if n := interrupts.Load(); n != 1 {
		t.Errorf("context cancellation must interrupt the session exactly once, got %d interrupts", n)
	}
}

// newAssistantErrorTestServer builds a minimal explicit-URL service
// whose /wait and/or message endpoints surface an assistant-turn
// error (extractError shape) instead of a reply. Interrupt calls
// are counted.
func newAssistantErrorTestServer(waitError, messageError bool) (*httptest.Server, *atomic.Int32) {
	var interrupts atomic.Int32
	errPayload := []byte(`{"data":[{"type":"assistant","error":{"message":"assistant exploded"}}]}`)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-1"})
	})
	mux.HandleFunc("/api/session/sess-1/model", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/prompt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/interrupt", func(w http.ResponseWriter, r *http.Request) {
		interrupts.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"interrupted": true})
	})
	mux.HandleFunc("/api/experimental/session/sess-1/wait", func(w http.ResponseWriter, r *http.Request) {
		if waitError {
			w.Write(errPayload)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})
	mux.HandleFunc("/api/session/sess-1/message", func(w http.ResponseWriter, r *http.Request) {
		if messageError {
			w.Write(errPayload)
			return
		}
		w.Write([]byte(`{"data":[]}`))
	})
	return httptest.NewServer(mux), &interrupts
}

// An assistant-turn error surfaced after a session exists must still
// interrupt that session exactly once (best-effort abortSession on
// the error returns from /wait and from the message poll), with the
// extracted (status, error) unchanged.
func TestAssistantErrorInterruptsSessionExactlyOnce(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")

	for name, tc := range map[string]struct {
		waitError    bool
		messageError bool
	}{
		"wait assistant error": {waitError: true},
		"poll assistant error": {messageError: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv, interrupts := newAssistantErrorTestServer(tc.waitError, tc.messageError)
			defer srv.Close()

			p := New("opencode-cli", srv.URL, "", nil)
			_, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
				Model:    "opencode/hy4-flash-free",
				Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
			})
			if err == nil || !strings.Contains(err.Error(), "assistant exploded") {
				t.Fatalf("err = %v, want the extracted assistant error", err)
			}
			if status != http.StatusBadGateway {
				t.Errorf("status = %d, want %d (assistant-error status unchanged)", status, http.StatusBadGateway)
			}
			if n := interrupts.Load(); n != 1 {
				t.Errorf("assistant-error path must interrupt the session exactly once, got %d interrupts", n)
			}
		})
	}
}

// A parent-context deadline is a timeout: it maps to 504 wrapping
// context.DeadlineExceeded, like generation-budget expiry. A genuine
// parent cancellation stays 502 wrapping context.Canceled so the
// router's Canceled recognition (stop the cascade) is preserved.
// The generation budget is set far out in both cases so only the
// parent shape decides the status.
func TestParentDeadlineAndCancelStatusShapes(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")

	for name, tc := range map[string]struct {
		deadline   bool
		wantStatus int
		wantIs     error
		wantNotIs  error
	}{
		"parent deadline": {
			deadline:   true,
			wantStatus: http.StatusGatewayTimeout,
			wantIs:     context.DeadlineExceeded,
			wantNotIs:  context.Canceled,
		},
		"parent cancel": {
			deadline:   false,
			wantStatus: http.StatusBadGateway,
			wantIs:     context.Canceled,
			wantNotIs:  context.DeadlineExceeded,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, interrupts := newPollTestServer(time.Hour)
			defer srv.Close()

			var ctx context.Context
			var cancel context.CancelFunc
			if tc.deadline {
				ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
				go func() {
					time.Sleep(150 * time.Millisecond)
					cancel()
				}()
			}
			defer cancel()

			p := New("opencode-cli", srv.URL, "", nil)
			_, _, status, err := p.ChatCompletion(ctx, &providers.ChatRequest{
				Model:    "opencode/hy4-flash-free",
				Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
			})
			if err == nil {
				t.Fatalf("err = nil, want wrapping %v", tc.wantIs)
			}
			if status != tc.wantStatus {
				t.Errorf("status = %d, want %d", status, tc.wantStatus)
			}
			if !errors.Is(err, tc.wantIs) {
				t.Errorf("err = %v, want wrapping %v", err, tc.wantIs)
			}
			if errors.Is(err, tc.wantNotIs) {
				t.Errorf("err = %v, must not also wrap %v", err, tc.wantNotIs)
			}
			if n := interrupts.Load(); n != 1 {
				t.Errorf("parent expiry must interrupt the session exactly once, got %d interrupts", n)
			}
		})
	}
}

// generationContext with an off budget (0) must derive a cancellable
// context with NO deadline and a zero deadline sentinel — never an
// already-expired WithTimeout(0) context.
func TestGenerationContextOffBudget(t *testing.T) {
	ctx, cancel, deadline := generationContext(context.Background(), 0)
	defer cancel()
	if !deadline.IsZero() {
		t.Errorf("off-budget deadline = %v, want zero time (no deadline)", deadline)
	}
	if _, ok := ctx.Deadline(); ok {
		t.Error("off-budget context must have no deadline")
	}
	if err := ctx.Err(); err != nil {
		t.Errorf("off-budget context already expired: %v", err)
	}
	if _, _, ok := generationCtxError(context.Background(), ctx, 0, deadline); ok {
		t.Error("off budget with zero deadline must never report generation expiry")
	}
	// Even a (hypothetical) past deadline must not expire an off budget.
	if _, _, ok := generationCtxError(context.Background(), ctx, 0, time.Now().Add(-time.Hour)); ok {
		t.Error("off budget must ignore deadline state entirely")
	}
}

// generationContext with a positive budget keeps the previous shape: a
// real deadline on both the context and the returned sentinel, expiring
// via generationCtxError once the deadline passes.
func TestGenerationContextPositiveBudget(t *testing.T) {
	ctx, cancel, deadline := generationContext(context.Background(), time.Hour)
	defer cancel()
	if deadline.IsZero() {
		t.Fatal("positive budget deadline must be non-zero")
	}
	if _, ok := ctx.Deadline(); !ok {
		t.Error("positive-budget context must carry a deadline")
	}
	if _, _, ok := generationCtxError(context.Background(), ctx, time.Hour, deadline); ok {
		t.Error("fresh positive budget must not report expiry")
	}
	if _, _, ok := generationCtxError(context.Background(), ctx, time.Hour, time.Now().Add(-time.Hour)); !ok {
		t.Error("past deadline with positive budget must report expiry")
	}
}

// Parent cancellation/deadline still decides the outcome when the budget
// is off: generationCtxError keeps the parent shapes (deadline -> 504
// wrapping DeadlineExceeded, cancel -> 502 wrapping Canceled).
func TestGenerationCtxErrorOffBudgetParentShapes(t *testing.T) {
	ctx, cancel, deadline := generationContext(context.Background(), 0)
	cancel()
	if status, err, ok := generationCtxError(context.Background(), ctx, 0, deadline); ok {
		t.Errorf("cancelling only the derived ctx (parent alive) must not report expiry, got status=%d err=%v", status, err)
	}

	parent, parentCancel := context.WithCancel(context.Background())
	parentCancel()
	derived, derivedCancel, d2 := generationContext(parent, 0)
	defer derivedCancel()
	status, err, ok := generationCtxError(parent, derived, 0, d2)
	if !ok || status != http.StatusBadGateway || !errors.Is(err, context.Canceled) {
		t.Errorf("off budget + parent cancel: status=%d err=%v ok=%v, want 502/Canceled/true", status, err, ok)
	}

	parentTO, parentTOCancel := context.WithTimeout(context.Background(), -time.Second)
	defer parentTOCancel()
	derivedTO, derivedTOCancel, d3 := generationContext(parentTO, 0)
	defer derivedTOCancel()
	status, err, ok = generationCtxError(parentTO, derivedTO, 0, d3)
	if !ok || status != http.StatusGatewayTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("off budget + parent deadline: status=%d err=%v ok=%v, want 504/DeadlineExceeded/true", status, err, ok)
	}
}

// KEY REGRESSION (off budget): with GOROUTE_OPENCODE_CLI_TIMEOUT_MS=0 a
// normal turn whose reply takes any real time completes — the
// generation context is not already expired — and nothing is interrupted.
func TestPollOffBudgetNormalTurnCompletes(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "0")

	srv, interrupts := newPollTestServer(400 * time.Millisecond)
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion with off budget: %v (status %d)", err, status)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if !strings.Contains(string(data), "late reply") {
		t.Fatalf("unexpected body: %s", data)
	}
	if n := interrupts.Load(); n != 0 {
		t.Errorf("off-budget success must not interrupt the session, got %d interrupts", n)
	}
}

// Same guarantee with no env at all: the default budget is off, so a
// normal turn completes instead of expiring against a zero deadline.
func TestPollDefaultBudgetOffNormalTurnCompletes(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "")

	srv, interrupts := newPollTestServer(400 * time.Millisecond)
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion with default (off) budget: %v (status %d)", err, status)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if !strings.Contains(string(data), "late reply") {
		t.Fatalf("unexpected body: %s", data)
	}
	if n := interrupts.Load(); n != 0 {
		t.Errorf("default-off success must not interrupt the session, got %d interrupts", n)
	}
}

// Off budget is not "unbounded and unstoppable": cancelling the parent
// context still aborts the poll promptly, interrupts the session
// exactly once, and keeps the parent-cancellation shape (502 wrapping
// context.Canceled, NOT a generation-timeout 504).
func TestPollOffBudgetParentCancelStillAborts(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_SLOW_RESPONSE_MS", "")
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "0")

	srv, interrupts := newPollTestServer(time.Hour)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	p := New("opencode-cli", srv.URL, "", nil)
	start := time.Now()
	_, _, status, err := p.ChatCompletion(ctx, &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("want error after parent cancellation under off budget")
	}
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want wrapping context.Canceled only (parent shape, not generation timeout)", err)
	}
	if status != http.StatusBadGateway {
		t.Errorf("status = %d, want %d (parent-cancel shape)", status, http.StatusBadGateway)
	}
	if elapsed > 3*time.Second {
		t.Errorf("parent cancel took %s to abort an off-budget poll", elapsed)
	}
	if n := interrupts.Load(); n != 1 {
		t.Errorf("parent cancellation must interrupt the session exactly once, got %d interrupts", n)
	}
}
