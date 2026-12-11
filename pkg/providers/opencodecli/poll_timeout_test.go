package opencodecli

import (
	"context"
	"encoding/json"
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
	_, _, _, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "empty reply") {
		t.Fatalf("want empty-reply error at deadline, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("poll deadline took %s, want ~250ms + slack", elapsed)
	}
	if n := interrupts.Load(); n == 0 {
		t.Error("deadline expiry must interrupt the session on the service")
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
	if n := interrupts.Load(); n == 0 {
		t.Error("context cancellation must interrupt the session on the service")
	}
}
