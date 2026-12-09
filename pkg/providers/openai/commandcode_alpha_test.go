package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

// TestCommandCodeAlphaFallback exercises the 403-on-chat → /alpha/generate
// fallback: the alpha SSE events must be translated into OpenAI chat chunks.
func TestCommandCodeAlphaFallback(t *testing.T) {
	var alphaPath, sessionID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/provider/v1/chat/completions":
			// Go-plan: no provider API access.
			w.WriteHeader(http.StatusForbidden)
		case "/alpha/generate":
			alphaPath = r.URL.Path
			sessionID = r.Header.Get("x-session-id")
			if r.Header.Get("x-command-code-version") == "" {
				t.Errorf("missing CLI version header on alpha request")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "data: {\"type\":\"text-delta\",\"text\":\"Hel\"}\n\n")
			io.WriteString(w, "data: {\"type\":\"text-delta\",\"text\":\"lo\"}\n\n")
			io.WriteString(w, "data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{
		Model:    "deepseek/deepseek-v4-flash",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, code, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !isStream || code != http.StatusOK {
		t.Fatalf("stream=%v code=%d, want true/200", isStream, code)
	}
	out, _ := io.ReadAll(body)
	body.Close()
	got := string(out)

	if alphaPath != "/alpha/generate" {
		t.Errorf("did not fall back to /alpha/generate (path=%q)", alphaPath)
	}
	if sessionID == "" {
		t.Errorf("alpha request missing x-session-id")
	}
	if !strings.Contains(got, `"content":"Hel"`) || !strings.Contains(got, `"content":"lo"`) {
		t.Errorf("alpha text-deltas not translated to content chunks: %s", got)
	}
	if !strings.Contains(got, `"finish_reason":"stop"`) {
		t.Errorf("missing finish chunk: %s", got)
	}
	if !strings.Contains(got, "data: [DONE]") {
		t.Errorf("missing [DONE]: %s", got)
	}
}

// TestCommandCodeAlphaEnvelopeNoTools verifies a tool-less request serializes
// params.tools as [] (not null), which the gateway rejects.
func TestCommandCodeAlphaEnvelopeNoTools(t *testing.T) {
	envelope := ccBuildCLIBody("m", &chatLike{})
	params, _ := envelope["params"].(map[string]interface{})
	if params["tools"] == nil {
		t.Fatalf("params.tools is nil, want []")
	}
	if _, ok := params["tools"].([]interface{}); !ok {
		t.Fatalf("params.tools = %T, want []interface{}", params["tools"])
	}
	b, _ := json.Marshal(params["tools"])
	if string(b) != "[]" {
		t.Errorf("params.tools marshals to %s, want []", b)
	}
}

// TestCommandCodeAlphaReasoning checks reasoning-delta → reasoning_content.
func TestCommandCodeAlphaReasoning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/provider/v1/chat/completions" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"reasoning-delta\",\"text\":\"think\"}\n\n")
		io.WriteString(w, "data: {\"type\":\"text-delta\",\"text\":\"answer\"}\n\n")
		io.WriteString(w, "data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n")
	}))
	defer server.Close()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{Model: "m", Stream: true, Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}}}
	body, _, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	out, _ := io.ReadAll(body)
	body.Close()
	if !strings.Contains(string(out), `"reasoning_content":"think"`) {
		t.Errorf("reasoning not translated: %s", out)
	}
}

// TestCommandCodeAlphaNonStream checks aggregation into a single completion.
func TestCommandCodeAlphaNonStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/provider/v1/chat/completions" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"text-delta\",\"text\":\"Hi there\"}\n\n")
		io.WriteString(w, "data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n")
	}))
	defer server.Close()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{Model: "m", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}}}
	body, isStream, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if isStream {
		t.Fatal("expected non-stream JSON")
	}
	out, _ := io.ReadAll(body)
	body.Close()
	if !strings.Contains(string(out), `"content":"Hi there"`) {
		t.Errorf("aggregated content missing: %s", out)
	}
}
