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

// sessionDeleteOpts configures newSessionDeleteTestServer. deleteStatus
// of 0 means the DELETE handler answers 200.
type sessionDeleteOpts struct {
	createFail     bool
	promptFail     bool
	assistantError bool
	reply          bool
	deleteStatus   int
}

// newSessionDeleteTestServer builds a minimal explicit-URL opencode
// service counting DELETE /api/session/sess-1 and interrupt calls.
func newSessionDeleteTestServer(opts sessionDeleteOpts) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	var deletes, interrupts atomic.Int32
	empty := []byte(`{"data":[]}`)
	reply := []byte(`{"data":[{"type":"assistant","time":{"created":1.0},"content":[{"type":"text","text":"late reply"}]}]}`)
	errPayload := []byte(`{"data":[{"type":"assistant","error":{"message":"assistant exploded"}}]}`)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		if opts.createFail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("create boom"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-1"})
	})
	mux.HandleFunc("/api/session/sess-1/model", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/prompt", func(w http.ResponseWriter, r *http.Request) {
		if opts.promptFail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("prompt boom"))
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/interrupt", func(w http.ResponseWriter, r *http.Request) {
		interrupts.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"interrupted": true})
	})
	mux.HandleFunc("/api/session/sess-1", func(w http.ResponseWriter, r *http.Request) {
		deletes.Add(1)
		status := opts.deleteStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
	})
	mux.HandleFunc("/api/experimental/session/sess-1/wait", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})
	mux.HandleFunc("/api/session/sess-1/message", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case opts.assistantError:
			w.Write(errPayload)
		case opts.reply:
			w.Write(reply)
		default:
			w.Write(empty)
		}
	})
	return httptest.NewServer(mux), &deletes, &interrupts
}

func sessionDeleteChatRequest() *providers.ChatRequest {
	return &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
}

// Success keeps the service session for reuse by the next turn of the
// conversation: it must NOT be deleted (and never interrupted),
// leaving the returned body/status unchanged.
func TestSessionRetainedOnSuccess(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")

	srv, deletes, interrupts := newSessionDeleteTestServer(sessionDeleteOpts{reply: true})
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	body, _, status, err := p.ChatCompletion(context.Background(), sessionDeleteChatRequest())
	if err != nil {
		t.Fatalf("ChatCompletion: %v (status %d)", err, status)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if status != http.StatusOK || !strings.Contains(string(data), "late reply") {
		t.Fatalf("status = %d, body = %s, want 200 with the reply", status, data)
	}
	if n := deletes.Load(); n != 0 {
		t.Errorf("success must retain the session for reuse, got %d deletes", n)
	}
	if n := interrupts.Load(); n != 0 {
		t.Errorf("successful request must not interrupt the session, got %d interrupts", n)
	}
}

// An assistant error after the prompt was accepted still interrupts
// the session exactly once, but the session (whose service-side
// history now holds this turn's prompt) is retained for reuse rather
// than deleted. The extracted status/error is unchanged.
func TestSessionRetainedOnAssistantError(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")

	srv, deletes, interrupts := newSessionDeleteTestServer(sessionDeleteOpts{assistantError: true})
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	_, _, status, err := p.ChatCompletion(context.Background(), sessionDeleteChatRequest())
	if err == nil || !strings.Contains(err.Error(), "assistant exploded") {
		t.Fatalf("err = %v, want the extracted assistant error", err)
	}
	if status != http.StatusBadGateway {
		t.Errorf("status = %d, want %d (assistant-error status unchanged)", status, http.StatusBadGateway)
	}
	if n := deletes.Load(); n != 0 {
		t.Errorf("assistant error must retain the session for reuse, got %d deletes", n)
	}
	if n := interrupts.Load(); n != 1 {
		t.Errorf("assistant error must interrupt the session exactly once, got %d interrupts", n)
	}
}

// Budget expiry while polling interrupts the session exactly once but
// retains it for reuse, with the 504 generation-timeout unchanged.
func TestSessionRetainedOnExpiry(t *testing.T) {
	shrinkPollInterval(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "250")

	srv, deletes, interrupts := newSessionDeleteTestServer(sessionDeleteOpts{})
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	_, _, status, err := p.ChatCompletion(context.Background(), sessionDeleteChatRequest())
	if err == nil || status != http.StatusGatewayTimeout {
		t.Fatalf("err = %v status = %d, want 504 generation timeout", err, status)
	}
	if n := deletes.Load(); n != 0 {
		t.Errorf("expiry must retain the session for reuse, got %d deletes", n)
	}
	if n := interrupts.Load(); n != 1 {
		t.Errorf("expiry must interrupt the session exactly once, got %d interrupts", n)
	}
}

// When session creation fails there is no session id, so nothing is
// deleted (or interrupted).
func TestSessionNotDeletedWhenCreationFails(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")

	srv, deletes, interrupts := newSessionDeleteTestServer(sessionDeleteOpts{createFail: true})
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	_, _, _, err := p.ChatCompletion(context.Background(), sessionDeleteChatRequest())
	if err == nil {
		t.Fatal("want a create-session error")
	}
	if n := deletes.Load(); n != 0 {
		t.Errorf("creation failure must not delete any session, got %d deletes", n)
	}
	if n := interrupts.Load(); n != 0 {
		t.Errorf("creation failure must not interrupt any session, got %d interrupts", n)
	}
}

// A MISS-created session whose prompt was never accepted (prompt POST
// fails) is abandoned: it is deleted exactly once, and the
// prompt-failure status/error is unchanged. No interrupt fires on
// this path (none did before reuse either).
func TestAbandonedMissSessionDeletedExactlyOnce(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")

	srv, deletes, interrupts := newSessionDeleteTestServer(sessionDeleteOpts{promptFail: true})
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	_, _, status, err := p.ChatCompletion(context.Background(), sessionDeleteChatRequest())
	if err == nil || !strings.Contains(err.Error(), "prompt failed") {
		t.Fatalf("err = %v, want the prompt-failure error", err)
	}
	if status != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (prompt status unchanged)", status, http.StatusInternalServerError)
	}
	if n := deletes.Load(); n != 1 {
		t.Errorf("abandoned miss-created session must be deleted exactly once, got %d deletes", n)
	}
	if n := interrupts.Load(); n != 0 {
		t.Errorf("prompt failure must not interrupt, got %d interrupts", n)
	}
}

// A failing DELETE of an abandoned session must never mask the real
// result: a 404 (already gone) and a 500 both leave the
// prompt-failure status/error exactly as-is.
func TestAbandonedDeleteFailureDoesNotChangeResult(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")

	for name, deleteStatus := range map[string]int{
		"delete 404":              http.StatusNotFound,
		"delete 500":              http.StatusInternalServerError,
		"delete hangs then fails": http.StatusOK,
	} {
		t.Run(name, func(t *testing.T) {
			srv, deletes, _ := newSessionDeleteTestServer(sessionDeleteOpts{promptFail: true, deleteStatus: deleteStatus})
			defer srv.Close()

			p := New("opencode-cli", srv.URL, "", nil)
			_, _, status, err := p.ChatCompletion(context.Background(), sessionDeleteChatRequest())
			if err == nil || !strings.Contains(err.Error(), "prompt failed") {
				t.Fatalf("err = %v, want the prompt-failure error despite delete %d", err, deleteStatus)
			}
			if status != http.StatusInternalServerError {
				t.Errorf("status = %d, want %d despite delete %d", status, http.StatusInternalServerError, deleteStatus)
			}
			if n := deletes.Load(); n != 1 {
				t.Errorf("want exactly one delete attempt, got %d", n)
			}
		})
	}
}

// Deleting an abandoned session happens before ChatCompletion
// returns, so it must stay cheap: a DELETE that hangs is cut off by
// the ~3s cap instead of stalling the response indefinitely. (Kept
// loose: just proves the call returns promptly after one attempt.)
func TestAbandonedDeleteIsCapped(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")

	var deletes atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-1"})
	})
	mux.HandleFunc("/api/session/sess-1/model", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/api/session/sess-1/prompt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("prompt boom"))
	})
	mux.HandleFunc("/api/session/sess-1", func(w http.ResponseWriter, r *http.Request) {
		deletes.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	mux.HandleFunc("/api/experimental/session/sess-1/wait", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})
	mux.HandleFunc("/api/session/sess-1/message", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	p := New("opencode-cli", srv.URL, "", nil)
	start := time.Now()
	_, _, status, err := p.ChatCompletion(context.Background(), sessionDeleteChatRequest())
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "prompt failed") || status != http.StatusInternalServerError {
		t.Fatalf("err = %v status = %d, want the prompt failure despite hanging delete", err, status)
	}
	if elapsed > 5*time.Second {
		t.Errorf("hanging delete took %s, want the ~3s cap to bound it", elapsed)
	}
	if n := deletes.Load(); n != 1 {
		t.Errorf("want exactly one delete attempt, got %d", n)
	}
}
