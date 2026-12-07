package opencode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

func TestChatCompletionSendsCLIHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":"chatcmpl-123","choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
	}))
	defer server.Close()

	prov := NewProvider("opencode", server.URL, "test-secret", nil)

	req := &providers.ChatRequest{
		Model:    "claude-sonnet-4",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if statusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", statusCode)
	}
	if isStream {
		t.Errorf("expected isStream false")
	}

	if got.Get("Authorization") != "Bearer test-secret" {
		t.Errorf("Authorization = %q", got.Get("Authorization"))
	}
	if got.Get("User-Agent") != UserAgent {
		t.Errorf("User-Agent = %q, want %q", got.Get("User-Agent"), UserAgent)
	}
	if got.Get("x-opencode-client") != "cli" {
		t.Errorf("x-opencode-client = %q", got.Get("x-opencode-client"))
	}
	sessionID := got.Get("x-opencode-session-id")
	if !strings.HasPrefix(sessionID, "ses_") {
		t.Errorf("x-opencode-session-id = %q, want ses_ prefix", sessionID)
	}
	affinity := strings.TrimPrefix(sessionID, "ses_")
	if got.Get("x-session-affinity") != affinity {
		t.Errorf("x-session-affinity = %q, want %q", got.Get("x-session-affinity"), affinity)
	}
	if got.Get("X-Session-Id") != affinity {
		t.Errorf("X-Session-Id = %q, want %q", got.Get("X-Session-Id"), affinity)
	}
	if got.Get("x-opencode-session") != affinity {
		t.Errorf("x-opencode-session = %q, want %q", got.Get("x-opencode-session"), affinity)
	}
	if !strings.HasPrefix(got.Get("x-opencode-project"), "prj_") {
		t.Errorf("x-opencode-project = %q, want prj_ prefix", got.Get("x-opencode-project"))
	}
}

func TestChatCompletionCallerCanOverrideHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	prov := NewProvider("opencode", server.URL, "", map[string]string{"user-agent": "custom/1.0"})
	req := &providers.ChatRequest{Model: "m", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}}}
	body, _, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()

	if got.Get("User-Agent") != "custom/1.0" {
		t.Errorf("User-Agent = %q, want caller override", got.Get("User-Agent"))
	}
	if got.Get("x-opencode-client") != "cli" {
		t.Errorf("x-opencode-client = %q, want default", got.Get("x-opencode-client"))
	}
}

func TestSessionIDShape(t *testing.T) {
	id := newSessionID()
	if !strings.HasPrefix(id, "ses_") {
		t.Fatalf("id = %q", id)
	}
	rest := strings.TrimPrefix(id, "ses_")
	if len(rest) != 26 {
		t.Errorf("expected 26 chars after ses_, got %d (%q)", len(rest), rest)
	}
	for _, c := range rest[:12] {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Errorf("expected hex prefix, got %q", rest[:12])
			break
		}
	}
}

func TestProjectIDStable(t *testing.T) {
	a := ProjectID("/tmp/example")
	b := ProjectID("/tmp/example")
	if a != b {
		t.Errorf("project id not stable: %q vs %q", a, b)
	}
	if !strings.HasPrefix(a, "prj_") || len(a) != 60 {
		t.Errorf("project id = %q, want prj_ + 56 chars", a)
	}
	if ProjectID("") != ProjectGlobal {
		t.Errorf("empty dir should map to global")
	}
}
