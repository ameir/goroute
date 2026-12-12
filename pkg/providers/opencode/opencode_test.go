package opencode

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

// decodeRequestBody returns the request body JSON-decoded, transparently
// gunzipping when the anonymous lane sent Content-Encoding: gzip.
func decodeRequestBody(t *testing.T, r *http.Request) map[string]interface{} {
	t.Helper()
	raw, _ := io.ReadAll(r.Body)
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gr, err := gzip.NewReader(strings.NewReader(string(raw)))
		if err != nil {
			t.Fatalf("gunzip upstream body: %v", err)
		}
		defer gr.Close()
		raw, _ = io.ReadAll(gr)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("upstream body not JSON: %v (%q)", err, raw)
	}
	return body
}

var (
	traceparentRe = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)
	b3Re          = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-1$`)
)

func TestFreeChatBareNonStreamCollapsesSSE(t *testing.T) {
	var upstreamBody map[string]interface{}
	var upstreamStream bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"hy4-flash-free","api":{"chat-completions":{}}}]}`))
			return
		case "/chat/completions":
			upstreamBody = decodeRequestBody(t, r)
			upstreamStream, _ = upstreamBody["stream"].(bool)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`{"id":"chatcmpl-up","object":"chat.completion.chunk","created":1700000000,"model":"hy4-flash-free","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
				`{"id":"chatcmpl-up","object":"chat.completion.chunk","created":1700000000,"model":"hy4-flash-free","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}`,
				`{"id":"chatcmpl-up","object":"chat.completion.chunk","created":1700000000,"model":"hy4-flash-free","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}`,
				`{"id":"chatcmpl-up","object":"chat.completion.chunk","created":1700000000,"model":"hy4-flash-free","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			}
			for _, c := range chunks {
				fmt.Fprintf(w, "data: %s\n\n", c)
				if flusher != nil {
					flusher.Flush()
				}
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Setenv("HOME", t.TempDir()) // no local CLI credential -> Bearer public

	prov := NewProvider("opencode", server.URL, "", nil)
	prov.SetHarness("SYS_PROMPT", []interface{}{
		map[string]interface{}{"type": "function", "name": "edit", "description": "d", "parameters": map[string]interface{}{"type": "object"}},
	})

	req := &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		// Stream deliberately false: the gate still requires upstream stream.
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion error: %v", err)
	}
	defer body.Close()
	if statusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", statusCode)
	}
	if isStream {
		t.Fatalf("non-streaming caller must receive a collapsed JSON body, not a stream")
	}

	// Upstream saw the gate-shaped body.
	if !upstreamStream {
		t.Errorf("upstream stream = false, want true forced for the free-tier gate")
	}
	msgs, _ := upstreamBody["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("upstream messages len = %d, want 2", len(msgs))
	}
	first := msgs[0].(map[string]interface{})
	if first["role"] != "system" || first["content"] != "SYS_PROMPT" {
		t.Errorf("upstream first message = %v, want harness system", first)
	}
	if _, ok := upstreamBody["tools"].([]interface{}); !ok {
		t.Errorf("upstream tools missing or wrong type: %#v", upstreamBody["tools"])
	}

	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read collapsed body: %v", err)
	}
	var out map[string]interface{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("collapsed body not JSON: %v\n%s", err, raw)
	}
	if out["object"] != "chat.completion" {
		t.Errorf("object = %v, want chat.completion", out["object"])
	}
	choices := out["choices"].([]interface{})
	ch := choices[0].(map[string]interface{})
	if ch["finish_reason"] != "stop" {
		t.Errorf("finish_reason = %v, want stop", ch["finish_reason"])
	}
	msg := ch["message"].(map[string]interface{})
	if msg["content"] != "Hello world" {
		t.Errorf("content = %v, want Hello world", msg["content"])
	}
}

func TestFreeChatStreamCallerPassesThrough(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"big-pickle","api":{"chat-completions":{}}}]}`))
		case "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", server.URL, "", nil)
	prov.SetHarness("SYS", []interface{}{
		map[string]interface{}{"type": "function", "name": "edit"},
	})

	req := &providers.ChatRequest{
		Model:    "big-pickle",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:   true,
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion error: %v", err)
	}
	defer body.Close()
	if statusCode != http.StatusOK {
		t.Fatalf("status = %d", statusCode)
	}
	if !isStream {
		t.Fatalf("streaming caller must get the upstream SSE stream passed through")
	}
	raw, _ := io.ReadAll(body)
	if !strings.Contains(string(raw), "data:") {
		t.Errorf("expected raw SSE passthrough, got %q", raw)
	}
}

func TestNonFreeChatRequestNotInjected(t *testing.T) {
	var upstreamBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			// Empty catalog: heuristicAPIs maps "mimo" to chat-completions.
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[]}`))
		case "/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &upstreamBody)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"id":"chatcmpl-paid","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", server.URL, "paid-key", nil)
	prov.SetHarness("SYS", []interface{}{
		map[string]interface{}{"type": "function", "name": "edit"},
	})

	// "mimo-v2.6" heuristically speaks chat-completions but is not free lane
	// (no -free suffix, not in freeLaneModels).
	req := &providers.ChatRequest{
		Model:    "mimo-v2.6",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion error: %v", err)
	}
	defer body.Close()
	if statusCode != http.StatusOK || isStream {
		t.Fatalf("status=%d isStream=%v, want 200/false", statusCode, isStream)
	}
	if upstreamBody["stream"] != nil {
		t.Errorf("paid request stream field = %v, want omitted/false", upstreamBody["stream"])
	}
	msgs, _ := upstreamBody["messages"].([]interface{})
	if len(msgs) != 1 || msgs[0].(map[string]interface{})["role"] != "user" {
		t.Errorf("paid request messages must be untouched, got %v", upstreamBody["messages"])
	}
	if _, ok := upstreamBody["tools"]; ok {
		t.Errorf("paid request must not have harness tools injected: %v", upstreamBody["tools"])
	}
}

func TestChatCompletionFromSSEToolCalls(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"edit","arguments":"{\"a\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	out, err := chatCompletionFromSSE(strings.NewReader(sse), "hy4-flash-free")
	if err != nil {
		t.Fatalf("chatCompletionFromSSE: %v", err)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if got["object"] != "chat.completion" {
		t.Errorf("object = %v", got["object"])
	}
	ch := got["choices"].([]interface{})[0].(map[string]interface{})
	if ch["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason = %v, want tool_calls", ch["finish_reason"])
	}
	msg := ch["message"].(map[string]interface{})
	tcs, ok := msg["tool_calls"].([]interface{})
	if !ok || len(tcs) != 1 {
		t.Fatalf("tool_calls = %#v, want one call", msg["tool_calls"])
	}
	tc := tcs[0].(map[string]interface{})
	if tc["id"] != "call_1" {
		t.Errorf("id = %v", tc["id"])
	}
	fn := tc["function"].(map[string]interface{})
	if fn["name"] != "edit" || fn["arguments"] != `{"a":1}` {
		t.Errorf("function = %#v, want edit with merged args", fn)
	}
	if _, ok := got["usage"]; !ok {
		t.Errorf("usage dropped from collapsed body")
	}
}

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
	// Captured behavior: the full session id is echoed in every session header
	// (the CLI only strips the prefix for ^ses_[0-9a-f]{64}$ ids).
	for _, h := range []string{"x-session-affinity", "x-session-id", "x-opencode-session"} {
		if got.Get(h) != sessionID {
			t.Errorf("%s = %q, want full session id %q", h, got.Get(h), sessionID)
		}
	}
	if tp := got.Get("traceparent"); !traceparentRe.MatchString(tp) {
		t.Errorf("traceparent = %q, want 00-<32 hex>-<16 hex>-01", tp)
	}
	if b3 := got.Get("b3"); !b3Re.MatchString(b3) {
		t.Errorf("b3 = %q, want <32 hex>-<16 hex>-1", b3)
	}
	// With no downstream x-opencode-project header, the fallback is the
	// literal "global" (9router parity); our own cwd is never hashed in.
	if pid := got.Get("x-opencode-project"); pid != "global" {
		t.Errorf("x-opencode-project = %q, want global fallback", pid)
	}
}

func TestFreeTierSendsPublicBearer(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	// Isolate from any local OpenCode CLI credential DB so the no-key path
	// exercises the anonymous free-tier placeholder.
	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", server.URL, "", nil)
	req := &providers.ChatRequest{Model: "m", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}}}
	body, _, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()

	if got.Get("Authorization") != "Bearer public" {
		t.Errorf("Authorization = %q, want the CLI's free-tier placeholder", got.Get("Authorization"))
	}
}

// The same conversation (same first message) reuses one stable
// upstream session across calls; a different conversation gets a
// different one. (Per-request minting burned free-tier quota — see
// session.go.)
func TestSessionStablePerConversation(t *testing.T) {
	var sessions []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[]}`))
			return
		}
		sessions = append(sessions, r.Header.Get("x-opencode-session-id"))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	prov := NewProvider("opencode", server.URL, "k", nil)
	call := func(content string) {
		req := &providers.ChatRequest{Model: "m", Messages: []providers.ChatMessage{{Role: "user", Content: content}}}
		body, _, _, err := prov.ChatCompletion(context.Background(), req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		io.Copy(io.Discard, body)
		body.Close()
	}
	call("hi")
	call("hi")
	call("a different first message")
	if len(sessions) != 3 {
		t.Fatalf("recorded %d upstream sessions, want 3", len(sessions))
	}
	if sessions[0] == "" || sessions[0] != sessions[1] {
		t.Errorf("same conversation must reuse one session, got %v", sessions)
	}
	if sessions[2] == sessions[0] {
		t.Errorf("different conversation must get a different session, got %v", sessions)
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

func TestProjectIDDirectoryHash(t *testing.T) {
	// Verified against a real OpenCode install: sha1("directory:/home/ameir").
	const dir = "/home/ameir"
	const want = "9bc0a702784853a77b3b7499f0515e36b80cbe28"
	if _, err := exec.LookPath("git"); err == nil {
		if out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output(); err == nil {
			t.Skipf("fixture %s is now inside git repo %s", dir, strings.TrimSpace(string(out)))
		}
	}
	if got := ProjectID(dir); got != want {
		t.Errorf("ProjectID(%q) = %q, want %q", dir, got, want)
	}
}

func TestProjectIDGitRemoteHash(t *testing.T) {
	// Verified against a real OpenCode install: sha1 of the normalized remote.
	const want = "7a9b3320804e5b87c94b946c759256000239acfb"
	if got := sha1Hex("git-remote:github.com/ameir/goroute"); got != want {
		t.Errorf("remote hash = %q, want %q", got, want)
	}
}

func TestNormalizeRemote(t *testing.T) {
	cases := map[string]string{
		"https://github.com/ameir/goroute.git": "github.com/ameir/goroute",
		"git@github.com:ameir/goroute.git":     "github.com/ameir/goroute",
		"ssh://git@GitHub.com/ameir/goroute":   "github.com/ameir/goroute",
		"https://github.com/ameir/goroute/":    "github.com/ameir/goroute",
		"file:///home/ameir/Projects/goroute":  "",
		"/home/ameir/Projects/goroute":         "",
	}
	for in, want := range cases {
		if got := normalizeRemote(in); got != want {
			t.Errorf("normalizeRemote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProjectIDMarkerFileWins(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	marker := filepath.Join(dir, "opencode")
	if err := os.WriteFile(marker, []byte("my-custom-project-id"), 0600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if got := ProjectID(dir); got != "my-custom-project-id" {
		t.Errorf("ProjectID with marker = %q, want marker value", got)
	}
}
