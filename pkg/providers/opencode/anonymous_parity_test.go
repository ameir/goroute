package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

var (
	b3FourSegRe  = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-1-[0-9a-f]{16}$`)
	b3ThreeSegRe = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-1$`)
)

// captureChatServer records the last /chat/completions request and serves a
// minimal SSE stream. /models reports the given model as chat-completions.
func captureChatServer(t *testing.T, model string) (*httptest.Server, **http.Request, *map[string]interface{}) {
	t.Helper()
	var lastReq *http.Request
	var lastBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"data":[{"id":%q,"api":{"chat-completions":{}}}]}`, model)
		case "/chat/completions":
			lastReq = r
			lastBody = decodeRequestBody(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\""+model+"\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &lastReq, &lastBody
}

// Anonymous free-lane requests must carry the genuine CLI 2.4.6 anonymous
// shape captured live: Bearer public, 2.4.6 UA, four-segment b3, Accept
// */*, gzipped body with stream_options + max_completion_tokens, and no
// reasoning_effort.
func TestAnonymousFreeChatMatchesGenuineCLIShape(t *testing.T) {
	srv, lastReq, lastBody := captureChatServer(t, "hy4-flash-free")
	t.Setenv("HOME", t.TempDir()) // no local CLI credential anywhere

	prov := NewProvider("opencode", srv.URL, "", nil)
	prov.SetHarness("SYS", []interface{}{
		map[string]interface{}{"type": "function", "name": "edit", "description": "d", "parameters": map[string]interface{}{"type": "object"}},
	})
	effort := "medium"
	body, isStream, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:           "hy4-flash-free",
		Messages:        []providers.ChatMessage{{Role: "user", Content: "hi"}},
		ReasoningEffort: effort,
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	defer body.Close()
	io.Copy(io.Discard, body)
	if status != http.StatusOK || isStream {
		t.Fatalf("status=%d isStream=%v, want 200/false (collapsed)", status, isStream)
	}

	h := (*lastReq).Header
	if got := h.Get("Authorization"); got != "Bearer public" {
		t.Errorf("Authorization = %q, want Bearer public", got)
	}
	if got := h.Get("User-Agent"); got != AnonymousUserAgent {
		t.Errorf("User-Agent = %q, want genuine anonymous %q", got, AnonymousUserAgent)
	}
	if got := h.Get("b3"); !b3FourSegRe.MatchString(got) {
		t.Errorf("b3 = %q, want four-segment trace-span-1-parent", got)
	}
	if got := h.Get("Accept"); got != "*/*" {
		t.Errorf("Accept = %q, want */*", got)
	}
	if got := h.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
	b := *lastBody
	if b["stream"] != true {
		t.Errorf("stream = %v, want true", b["stream"])
	}
	so, _ := b["stream_options"].(map[string]interface{})
	if so["include_usage"] != true {
		t.Errorf("stream_options = %v, want include_usage=true", b["stream_options"])
	}
	if b["max_completion_tokens"] != float64(65536) {
		t.Errorf("max_completion_tokens = %v, want 65536", b["max_completion_tokens"])
	}
	if _, ok := b["reasoning_effort"]; ok {
		t.Errorf("reasoning_effort must be absent on anonymous lane, got %v", b["reasoning_effort"])
	}
	if _, ok := b["max_tokens"]; ok {
		t.Errorf("max_tokens must not be synthesized, got %v", b["max_tokens"])
	}
}

// Authenticated free-lane requests must remain exactly as before: 2.4.3
// UA, three-segment b3, plain JSON, reasoning_effort preserved, no
// stream_options/max_completion_tokens synthesis.
func TestAuthenticatedFreeChatShapeUnchanged(t *testing.T) {
	srv, lastReq, lastBody := captureChatServer(t, "hy4-flash-free")
	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", srv.URL, "test-secret", nil)
	prov.SetHarness("SYS", []interface{}{
		map[string]interface{}{"type": "function", "name": "edit", "description": "d", "parameters": map[string]interface{}{"type": "object"}},
	})
	body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:           "hy4-flash-free",
		Messages:        []providers.ChatMessage{{Role: "user", Content: "hi"}},
		ReasoningEffort: "medium",
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	defer body.Close()
	io.Copy(io.Discard, body)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}

	h := (*lastReq).Header
	if got := h.Get("Authorization"); got != "Bearer test-secret" {
		t.Errorf("Authorization = %q, want Bearer test-secret", got)
	}
	if got := h.Get("User-Agent"); got != UserAgent {
		t.Errorf("User-Agent = %q, want unchanged %q", got, UserAgent)
	}
	if got := h.Get("b3"); !b3ThreeSegRe.MatchString(got) {
		t.Errorf("b3 = %q, want unchanged three-segment form", got)
	}
	if got := h.Get("Accept"); got != "" {
		t.Errorf("Accept = %q, want unset as before", got)
	}
	if got := h.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want plain JSON as before", got)
	}
	b := *lastBody
	if _, ok := b["stream_options"]; ok {
		t.Errorf("authenticated body must not gain stream_options: %v", b["stream_options"])
	}
	if _, ok := b["max_completion_tokens"]; ok {
		t.Errorf("authenticated body must not gain max_completion_tokens: %v", b["max_completion_tokens"])
	}
	if b["reasoning_effort"] != "medium" {
		t.Errorf("reasoning_effort = %v, want preserved medium", b["reasoning_effort"])
	}
}

// A caller-configured User-Agent must win even on the anonymous lane.
func TestAnonymousCallerUAOverridePreserved(t *testing.T) {
	srv, lastReq, _ := captureChatServer(t, "hy4-flash-free")
	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", srv.URL, "", map[string]string{"user-agent": "custom/9.9"})
	body, _, _, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	defer body.Close()
	io.Copy(io.Discard, body)

	h := (*lastReq).Header
	if got := h.Get("User-Agent"); got != "custom/9.9" {
		t.Errorf("User-Agent = %q, want caller override custom/9.9", got)
	}
	if got := h.Get("b3"); !b3FourSegRe.MatchString(got) {
		t.Errorf("b3 = %q, want four-segment on anonymous lane", got)
	}
}

// A caller-set output budget must not be overridden by the anonymous
// max_completion_tokens default.
func TestAnonymousMaxTokensPreserved(t *testing.T) {
	harness := harnessConfig{prompt: "P"}
	req := &providers.ChatRequest{
		Model:     "hy4-flash-free",
		Messages:  []providers.ChatMessage{{Role: "user", Content: "hi"}},
		MaxTokens: intPtr(1234),
	}
	got := buildFreeLaneChatRequest(req, harness, true)
	if got.MaxCompletionTokens != nil {
		t.Errorf("MaxCompletionTokens = %d, want nil when caller set max_tokens", *got.MaxCompletionTokens)
	}
	if got.StreamOptions == nil {
		t.Error("StreamOptions must be set on anonymous lane")
	}
	if *got.MaxTokens != 1234 {
		t.Errorf("MaxTokens = %d, want caller 1234 preserved", *got.MaxTokens)
	}

	// And the marshaled form carries caller max_tokens only.
	payload, err := freeLaneChatPayload(req, harness, true)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if body["max_tokens"] != float64(1234) {
		t.Errorf("max_tokens = %v, want 1234", body["max_tokens"])
	}
	if _, ok := body["max_completion_tokens"]; ok {
		t.Errorf("max_completion_tokens must be absent when caller set max_tokens: %v", body["max_completion_tokens"])
	}
}

func intPtr(v int) *int { return &v }

// Anonymous Responses-surface requests are gzipped with the genuine
// anonymous identity too.
func TestAnonymousResponsesGzipAndIdentity(t *testing.T) {
	var lastReq *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"muse-ember-1.1-free","api":{"responses":{}}}]}`))
		case "/responses":
			lastReq = r
			_ = decodeRequestBody(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", srv.URL, "", nil)
	body, isStream, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "muse-ember-1.1-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	defer body.Close()
	io.Copy(io.Discard, body)
	if status != http.StatusOK || !isStream {
		t.Fatalf("status=%d isStream=%v, want 200/true", status, isStream)
	}
	if lastReq == nil {
		t.Fatal("upstream /responses never called")
	}
	h := lastReq.Header
	if got := h.Get("Authorization"); got != "Bearer public" {
		t.Errorf("Authorization = %q, want Bearer public", got)
	}
	if got := h.Get("User-Agent"); got != AnonymousUserAgent {
		t.Errorf("User-Agent = %q, want %q", got, AnonymousUserAgent)
	}
	if got := h.Get("b3"); !b3FourSegRe.MatchString(got) {
		t.Errorf("b3 = %q, want four-segment", got)
	}
	if got := h.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
	if got := h.Get("Accept"); got != "text/event-stream" {
		t.Errorf("Accept = %q, want call-site text/event-stream preserved", got)
	}
	if !strings.HasPrefix(h.Get("x-opencode-session-id"), "ses_") {
		t.Errorf("session id = %q, want ses_ prefix", h.Get("x-opencode-session-id"))
	}
}
