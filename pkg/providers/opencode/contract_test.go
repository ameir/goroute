package opencode

// Consolidated per-lane contract tests for the direct OpenCode provider.
//
// The older suites pin individual mechanisms (anonymous parity, free-lane
// harness injection, session stability, uTLS, Responses tool calls). These
// tests pin the resulting wire contract as a whole, per lane and auth class
// -- the exact header set and body shape one captured outgoing request must
// carry -- plus the gaps those suites did not cover (authenticated non-free
// chat passthrough, Responses/Messages body keys, cross-lane session/project
// identity, reserved-header wire guard). Where an assertion already exists
// in a mechanism suite it is referenced in a comment rather than duplicated.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

// contractModelsJSON is the /models catalog for the contract capture server:
// one free chat model, one non-free chat model, one free Responses model.
const contractModelsJSON = `{"data":[` +
	`{"id":"hy4-flash-free","api":{"chat-completions":{}}},` +
	`{"id":"mimo-v2.6","api":{"chat-completions":{}}},` +
	`{"id":"muse-ember-1.1-free","api":{"responses":{}}}` +
	`]}`

type contractCaptured struct {
	path   string
	header http.Header
	raw    []byte
}

// decodedBody returns the captured request body as JSON, transparently
// gunzipping when the anonymous lane sent Content-Encoding: gzip.
func (c contractCaptured) decodedBody(t *testing.T) map[string]interface{} {
	t.Helper()
	raw := c.raw
	if strings.EqualFold(c.header.Get("Content-Encoding"), "gzip") {
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("gunzip captured %s body: %v", c.path, err)
		}
		defer gr.Close()
		raw, _ = io.ReadAll(gr)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("captured %s body is not JSON: %v (%q)", c.path, err, raw)
	}
	return body
}

type contractCapture struct {
	mu   sync.Mutex
	reqs []contractCaptured
}

func (c *contractCapture) record(r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reqs = append(c.reqs, contractCaptured{path: r.URL.Path, header: r.Header.Clone(), raw: raw})
}

func (c *contractCapture) snapshot() []contractCaptured {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]contractCaptured(nil), c.reqs...)
}

func (c *contractCapture) last(t *testing.T) contractCaptured {
	t.Helper()
	all := c.snapshot()
	if len(all) == 0 {
		t.Fatal("capture server saw no inference request")
	}
	return all[len(all)-1]
}

// newContractServer serves the /models catalog plus chat, responses and
// messages inference endpoints, recording every inference request. Bodies
// are minimal valid streams for each surface so collapsing/translating
// caller paths complete normally.
func newContractServer(t *testing.T) (*httptest.Server, *contractCapture) {
	t.Helper()
	cap := &contractCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, contractModelsJSON)
		case "/chat/completions":
			cap.record(r)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"contract\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case "/responses":
			cap.record(r)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		case "/messages":
			cap.record(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, cap
}

// contractDrain fails the test on transport error or a non-200 upstream
// status and drains the response body.
func contractDrain(t *testing.T, body io.ReadCloser, status int, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("upstream call error: %v", err)
	}
	defer body.Close()
	io.Copy(io.Discard, body)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
}

func contractFloatPtr(v float64) *float64 { return &v }

// contractFlatTool is one harness tool in the flat Responses form.
func contractFlatTool(name string) map[string]interface{} {
	return map[string]interface{}{
		"type":        "function",
		"name":        name,
		"description": name + " tool",
		"parameters":  map[string]interface{}{"type": "object"},
	}
}

func contractHarnessTools(names ...string) []interface{} {
	tools := make([]interface{}, 0, len(names))
	for _, n := range names {
		tools = append(tools, contractFlatTool(n))
	}
	return tools
}

// contractChatTool is one caller tool in chat-completions form
// {type:function, function:{name,...}}.
func contractChatTool(name string) map[string]interface{} {
	return map[string]interface{}{
		"type": "function",
		"function": map[string]interface{}{
			"name":        name,
			"description": "caller " + name,
			"parameters":  map[string]interface{}{"type": "object"},
		},
	}
}

// assertContractSessionHeaders pins the CLI session-header contract: the
// primary x-opencode-session-id and x-session-affinity, x-session-id and
// x-opencode-session all carry the same full ses_ id. Returns that id.
func assertContractSessionHeaders(t *testing.T, h http.Header) string {
	t.Helper()
	id := h.Get("x-opencode-session-id")
	if !strings.HasPrefix(id, "ses_") {
		t.Errorf("x-opencode-session-id = %q, want ses_ prefix", id)
	}
	for _, name := range []string{"x-session-affinity", "x-session-id", "x-opencode-session"} {
		if got := h.Get(name); got != id {
			t.Errorf("%s = %q, want same session id as x-opencode-session-id %q", name, got, id)
		}
	}
	return id
}

func assertContractNoKeys(t *testing.T, body map[string]interface{}, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if v, present := body[k]; present {
			t.Errorf("body must not carry %q key, got %v", k, v)
		}
	}
}

func contractToolNames(body map[string]interface{}) map[string]bool {
	names := map[string]bool{}
	tools, _ := body["tools"].([]interface{})
	for _, raw := range tools {
		if n := toolNameOf(raw); n != "" {
			names[n] = true
		}
	}
	return names
}

func contractMessages(t *testing.T, body map[string]interface{}) []map[string]interface{} {
	t.Helper()
	raw, _ := body["messages"].([]interface{})
	msgs := make([]map[string]interface{}, 0, len(raw))
	for _, m := range raw {
		mm, _ := m.(map[string]interface{})
		msgs = append(msgs, mm)
	}
	return msgs
}

// ---------------------------------------------------------------------------
// Section 1: authenticated chat lane contract (non-free).
//
// The authenticated FREE chat lane is already pinned by
// TestAuthenticatedFreeChatShapeUnchanged (harness/stream shaping with the
// authenticated identity); the gap was the authenticated NON-free lane,
// which must pass the caller's request through unmodified. Reasoning
// effort here is the caller's value preserved verbatim: the provider adds
// no default of its own (buildFreeLaneChatRequest clears the field only
// on the anonymous lane, chat_free.go), so changing that is a deliberate
// contract change, not a silent drift.
// ---------------------------------------------------------------------------

func TestContractAuthenticatedNonFreeChatLane(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir()) // hermetic: no local CLI credential
	clearHarnessEnv(t)

	prov := NewProvider("opencode", srv.URL, "contract-secret", nil)
	prov.SetHarness("HARNESS_MUST_NOT_APPEAR", contractHarnessTools("edit"))

	padded := strings.Repeat("x", 2048) // > anonymous gzip threshold; auth must stay plain
	body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "mimo-v2.6",
		Messages: []providers.ChatMessage{
			{Role: "system", Content: "CALLER SYSTEM"},
			{Role: "user", Content: padded},
		},
		Tools:           []interface{}{contractChatTool("mine")},
		ToolChoice:      "auto",
		Temperature:     contractFloatPtr(0.7),
		TopP:            contractFloatPtr(0.9),
		MaxTokens:       intPtr(1234),
		ReasoningEffort: "medium",
		// Stream deliberately false: the non-free lane mirrors the caller.
	})
	contractDrain(t, body, status, err)

	req := cap.last(t)
	if req.path != "/chat/completions" {
		t.Fatalf("path = %q, want /chat/completions", req.path)
	}
	h := req.header
	// Authenticated identity: the configured key, never the public placeholder.
	if got, want := h.Get("Authorization"), "Bearer contract-secret"; got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}
	if got := h.Get("Authorization"); got == "Bearer "+PublicKey {
		t.Errorf("Authorization must not be the public placeholder on the authenticated lane")
	}
	// Authenticated requests keep the long-verified 2.4.3 CLI identity.
	if got := h.Get("User-Agent"); got != UserAgent {
		t.Errorf("User-Agent = %q, want authenticated %q", got, UserAgent)
	}
	if got := h.Get("x-opencode-client"); got != ClientName {
		t.Errorf("x-opencode-client = %q, want %q", got, ClientName)
	}
	assertContractSessionHeaders(t, h)
	if tp := h.Get("traceparent"); !traceparentRe.MatchString(tp) {
		t.Errorf("traceparent = %q, want 00-<32hex>-<16hex>-01", tp)
	}
	// Authenticated b3 is the historical three-segment form (anonymous is four).
	if got := h.Get("b3"); !b3ThreeSegRe.MatchString(got) {
		t.Errorf("b3 = %q, want three-segment <32hex>-<16hex>-1", got)
	}
	// No inbound or configured project -> literal global fallback.
	if got := h.Get("x-opencode-project"); got != ProjectGlobal {
		t.Errorf("x-opencode-project = %q, want %q", got, ProjectGlobal)
	}
	if got := h.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want plain JSON on the authenticated lane", got)
	}
	if got := h.Get("Accept"); got != "" {
		t.Errorf("Accept = %q, want unset on authenticated chat (applyHeaders defaults Accept only for anonymous)", got)
	}

	b := req.decodedBody(t)
	if b["model"] != "mimo-v2.6" {
		t.Errorf("model = %v, want mimo-v2.6", b["model"])
	}
	// Caller messages pass through unmodified: no harness system prompt.
	msgs := contractMessages(t, b)
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d, want exactly the 2 caller messages (%v)", len(msgs), b["messages"])
	}
	if msgs[0]["role"] != "system" || msgs[0]["content"] != "CALLER SYSTEM" {
		t.Errorf("messages[0] = %v, want caller system verbatim", msgs[0])
	}
	if msgs[1]["role"] != "user" || msgs[1]["content"] != padded {
		t.Errorf("messages[1] must be the caller user message verbatim")
	}
	// Caller tools pass through unmodified (no harness merge on this lane).
	tools, _ := b["tools"].([]interface{})
	if len(tools) != 1 {
		t.Fatalf("tools len = %d, want exactly the caller tool (%v)", len(tools), b["tools"])
	}
	if tm, _ := tools[0].(map[string]interface{}); tm["type"] != "function" {
		t.Errorf("caller tool type = %v, want function", tm["type"])
	} else if fn, _ := tm["function"].(map[string]interface{}); fn["name"] != "mine" || fn["description"] != "caller mine" {
		t.Errorf("caller tool reshaped: %v", tm)
	}
	if b["tool_choice"] != "auto" {
		t.Errorf("tool_choice = %v, want caller auto preserved", b["tool_choice"])
	}
	// No anonymous-lane synthesis on the authenticated lane.
	assertContractNoKeys(t, b, "stream_options", "max_completion_tokens")
	// Caller reasoning_effort is preserved verbatim on the authenticated
	// lane; the anonymous lane is the one that clears it (see section 2).
	if b["reasoning_effort"] != "medium" {
		t.Errorf("reasoning_effort = %v, want caller medium preserved", b["reasoning_effort"])
	}
	// Non-free lane mirrors the caller's stream flag (false -> omitted).
	if v, present := b["stream"]; present && v != false {
		t.Errorf("stream = %v, want absent/false (caller false, no forcing)", v)
	}
}

// ---------------------------------------------------------------------------
// Section 2: anonymous chat lane contracts.
// ---------------------------------------------------------------------------

// TestContractAnonymousFreeChatLane consolidates the anonymous free-lane
// shape. The header/gzip essentials overlap
// TestAnonymousFreeChatMatchesGenuineCLIShape; the new pins here are the
// harness system prompt and fingerprint tools on the wire, the full
// session/trace header set, and constant-referenced budget values.
func TestContractAnonymousFreeChatLane(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir()) // no key + no local credential -> anonymous
	clearHarnessEnv(t)

	prov := NewProvider("opencode", srv.URL, "", nil)
	prov.SetHarness("CONTRACT_HARNESS_PROMPT", contractHarnessTools("read", "shell", "glob", "grep"))

	body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:           "hy4-flash-free",
		Messages:        []providers.ChatMessage{{Role: "user", Content: strings.Repeat("x", 2048)}},
		ReasoningEffort: "medium", // anonymous lane must strip this
		// Stream false: upstream stream is still forced (free-tier gate).
	})
	contractDrain(t, body, status, err)

	req := cap.last(t)
	if req.path != "/chat/completions" {
		t.Fatalf("path = %q, want /chat/completions", req.path)
	}
	h := req.header
	// Anonymous identity: Bearer public, genuine 2.4.6 UA, four-segment b3,
	// Accept */* -- the genuine CLI 2.4.6 capture
	// (/tmp/opencode/authcap/captures/4-headers.json) sends "*/*" even
	// though the request streams (stream:true), so the free lane must
	// never send text/event-stream here.
	assertAnonymousIdentity(t, h, "*/*")
	if got := h.Get("Authorization"); got != "Bearer "+PublicKey {
		t.Errorf("Authorization = %q, want Bearer %s", got, PublicKey)
	}
	assertContractSessionHeaders(t, h)
	if tp := h.Get("traceparent"); !traceparentRe.MatchString(tp) {
		t.Errorf("traceparent = %q, want 00-<32hex>-<16hex>-01", tp)
	}
	if got := h.Get("x-opencode-client"); got != ClientName {
		t.Errorf("x-opencode-client = %q, want %q", got, ClientName)
	}
	if got := h.Get("x-opencode-project"); got != ProjectGlobal {
		t.Errorf("x-opencode-project = %q, want %q", got, ProjectGlobal)
	}
	// Padded past anonymousGzipMinSize: body is gzipped with Content-Encoding.
	if got := h.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip at/above anonymousGzipMinSize", got)
	}

	b := req.decodedBody(t)
	if b["model"] != "hy4-flash-free" {
		t.Errorf("model = %v, want hy4-flash-free", b["model"])
	}
	if b["stream"] != true {
		t.Errorf("stream = %v, want true forced upstream on the free lane", b["stream"])
	}
	so, _ := b["stream_options"].(map[string]interface{})
	if so["include_usage"] != true {
		t.Errorf("stream_options = %v, want include_usage=true synthesized", b["stream_options"])
	}
	if b["max_completion_tokens"] != float64(anonymousMaxCompletionTokens) {
		t.Errorf("max_completion_tokens = %v, want anonymous default %d", b["max_completion_tokens"], anonymousMaxCompletionTokens)
	}
	assertContractNoKeys(t, b, "reasoning_effort", "max_tokens")

	// Harness system prompt is the first message upstream.
	msgs := contractMessages(t, b)
	if len(msgs) != 2 || msgs[0]["role"] != "system" || msgs[0]["content"] != "CONTRACT_HARNESS_PROMPT" {
		t.Fatalf("messages = %v, want [harness system, user]", b["messages"])
	}
	// Fingerprint tools are present, in nested chat form.
	names := contractToolNames(b)
	for _, want := range []string{"read", "shell", "glob", "grep"} {
		if !names[want] {
			t.Errorf("fingerprint tool %q missing on wire (have %v)", want, names)
		}
	}
	tools, _ := b["tools"].([]interface{})
	for _, raw := range tools {
		tm, _ := raw.(map[string]interface{})
		fn, isChatForm := tm["function"].(map[string]interface{})
		if !isChatForm || tm["type"] != "function" {
			t.Errorf("chat-lane tool must be {type:function,function:{...}}, got %v", tm)
			continue
		}
		if fn["name"] == "" {
			t.Errorf("chat-lane tool missing function.name: %v", tm)
		}
		if _, flat := tm["name"]; flat {
			t.Errorf("chat-lane tool must not carry flat top-level name: %v", tm)
		}
	}
}

// TestContractAnonymousNonFreeChatLane pins that the anonymous identity and
// gzip apply lane-wide, but the free-lane body synthesis does not: a
// non-free anonymous request keeps the caller's messages/tools/stream flag
// and gains no stream_options or budget default. Accept is */* for both
// stream flags -- the genuine CLI capture
// (/tmp/opencode/authcap/captures/4-headers.json) sends "*/*" even on
// streamed requests. The Accept half overlaps TestAnonymousAcceptNonFree,
// which discards the body; the shaping pins here are new.
func TestContractAnonymousNonFreeChatLane(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	cases := []struct {
		name       string
		stream     bool
		wantAccept string
	}{
		{"non-streaming caller gets */*", false, "*/*"},
		{"streaming caller gets */* (capture value)", true, "*/*"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := NewProvider("opencode", srv.URL, "", nil)
			prov.SetHarness("HARNESS_MUST_NOT_APPEAR", contractHarnessTools("edit"))
			padded := strings.Repeat("x", 2048)
			body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
				Model:    "mimo-v2.6",
				Messages: []providers.ChatMessage{{Role: "user", Content: padded}},
				Tools:    []interface{}{contractChatTool("mine")},
				Stream:   tc.stream,
			})
			contractDrain(t, body, status, err)

			req := cap.last(t)
			h := req.header
			assertAnonymousIdentity(t, h, tc.wantAccept)
			assertContractSessionHeaders(t, h)
			// Anonymous gzip applies on this lane too (padded past threshold).
			if got := h.Get("Content-Encoding"); got != "gzip" {
				t.Errorf("Content-Encoding = %q, want gzip for large anonymous body", got)
			}

			b := req.decodedBody(t)
			// No free-lane shaping: caller messages/tools only, no harness
			// prompt, no synthesized stream_options/budget.
			msgs := contractMessages(t, b)
			if len(msgs) != 1 || msgs[0]["role"] != "user" || msgs[0]["content"] != padded {
				t.Errorf("messages = %v, want the single caller message unmodified", b["messages"])
			}
			if names := contractToolNames(b); len(names) != 1 || !names["mine"] {
				t.Errorf("tools = %v, want only the caller tool", b["tools"])
			}
			assertContractNoKeys(t, b, "stream_options", "max_completion_tokens", "max_tokens")
			if tc.stream && b["stream"] != true {
				t.Errorf("stream = %v, want true (caller true preserved)", b["stream"])
			}
			if !tc.stream {
				if v, present := b["stream"]; present && v != false {
					t.Errorf("stream = %v, want absent/false (caller false preserved)", v)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Section 3: Responses lane contract.
// ---------------------------------------------------------------------------

func TestContractResponsesLane(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	cases := []struct {
		name         string
		apiKey       string
		anonymous    bool
		callerStream bool
	}{
		{"anonymous free", "", true, false},
		{"authenticated free", "contract-secret", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := NewProvider("opencode", srv.URL, tc.apiKey, nil)
			prov.SetHarness("RESP_HARNESS_PROMPT", contractHarnessTools("read", "shell"))

			padded := strings.Repeat("x", 2048)
			body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
				Model:    "muse-ember-1.1-free",
				Messages: []providers.ChatMessage{{Role: "user", Content: padded}},
				Tools:    []interface{}{contractChatTool("mine")},
				Stream:   tc.callerStream,
			})
			contractDrain(t, body, status, err)

			req := cap.last(t)
			if req.path != "/responses" {
				t.Fatalf("path = %q, want /responses", req.path)
			}
			h := req.header
			// Identity per auth class; Accept is always text/event-stream on
			// the Responses surface (set by doResponses before applyHeaders).
			// No genuine CLI /responses capture exists in
			// /tmp/opencode/authcap/captures/, so this is retained as-is,
			// unlike the captured */* on chat/completions.
			if tc.anonymous {
				assertAnonymousIdentity(t, h, "text/event-stream")
				if got := h.Get("Content-Encoding"); got != "gzip" {
					t.Errorf("Content-Encoding = %q, want gzip on anonymous Responses (padded body)", got)
				}
			} else {
				assertAuthenticatedIdentity(t, h, "Bearer contract-secret", "text/event-stream")
			}
			if got := h.Get("x-opencode-client"); got != ClientName {
				t.Errorf("x-opencode-client = %q, want %q", got, ClientName)
			}
			sessionID := assertContractSessionHeaders(t, h)
			if tp := h.Get("traceparent"); !traceparentRe.MatchString(tp) {
				t.Errorf("traceparent = %q, want 00-<32hex>-<16hex>-01", tp)
			}
			if got := h.Get("x-opencode-project"); got != ProjectGlobal {
				t.Errorf("x-opencode-project = %q, want %q", got, ProjectGlobal)
			}

			b := req.decodedBody(t)
			if b["model"] != "muse-ember-1.1-free" {
				t.Errorf("model = %v, want muse-ember-1.1-free", b["model"])
			}
			// Upstream always streams on this surface, whatever the caller asked.
			if b["stream"] != true {
				t.Errorf("stream = %v, want true (Responses surface always streams upstream)", b["stream"])
			}
			if v, present := b["store"]; !present || v != false {
				t.Errorf("store = %v (present=%v), want explicit false", v, present)
			}
			// prompt_cache_key is the resolved upstream session id.
			if got := b["prompt_cache_key"]; got != sessionID {
				t.Errorf("prompt_cache_key = %v, want session id %q", got, sessionID)
			}
			if inc, _ := b["include"].([]interface{}); len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
				t.Errorf("include = %v, want [reasoning.encrypted_content]", b["include"])
			}
			// No caller budget -> buildResponsesRequest's 256000 default
			// (responses.go; there is no named constant for it).
			if b["max_output_tokens"] != float64(256000) {
				t.Errorf("max_output_tokens = %v, want 256000 default", b["max_output_tokens"])
			}
			// Free lane: unset tool_choice defaults to auto (upstream 403s on none).
			if b["tool_choice"] != "auto" {
				t.Errorf("tool_choice = %v, want auto default on the free Responses lane", b["tool_choice"])
			}
			// Tools are in flat Responses form; caller tool preserved and
			// harness fingerprint tools merged in on the free lane.
			names := contractToolNames(b)
			for _, want := range []string{"mine", "read", "shell"} {
				if !names[want] {
					t.Errorf("tool %q missing on Responses wire (have %v)", want, names)
				}
			}
			for _, raw := range b["tools"].([]interface{}) {
				tm, _ := raw.(map[string]interface{})
				if _, nested := tm["function"]; nested {
					t.Errorf("Responses tool must be flat (no nested function), got %v", tm)
				}
				if tm["type"] != "function" || tm["name"] == "" {
					t.Errorf("Responses tool must carry type=function and top-level name, got %v", tm)
				}
			}
			// input[0] is the developer harness message, input[1] the caller turn.
			input, _ := b["input"].([]interface{})
			if len(input) != 2 {
				t.Fatalf("input len = %d, want [harness developer, user] (%v)", len(input), b["input"])
			}
			first, _ := input[0].(map[string]interface{})
			if first["type"] != "message" || first["role"] != "developer" {
				t.Fatalf("input[0] = %v, want developer harness message", first)
			}
			parts, _ := first["content"].([]interface{})
			if len(parts) != 1 {
				t.Fatalf("input[0].content = %v, want one text part", first["content"])
			}
			// The harness prompt leads the developer message; because harness
			// tools were merged alongside the caller's own tool, the
			// placeholder note is appended to it (appendPlaceholderToolNote).
			if part, _ := parts[0].(map[string]interface{}); part["type"] != "input_text" ||
				!strings.HasPrefix(fmt.Sprint(part["text"]), "RESP_HARNESS_PROMPT") ||
				!strings.Contains(fmt.Sprint(part["text"]), "placeholders") {
				t.Errorf("input[0] part = %v, want harness prompt (+ placeholder note) as input_text", part)
			}
			second, _ := input[1].(map[string]interface{})
			if second["role"] != "user" {
				t.Errorf("input[1] = %v, want caller user turn", second)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Section 4: Messages lane contract (AnthropicMessages).
// ---------------------------------------------------------------------------

func TestContractMessagesLane(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	padded := strings.Repeat("x", 2048)
	cases := []struct {
		name         string
		apiKey       string
		anonymous    bool
		stream       bool
		inbound      http.Header
		wantVersion  string
		wantBeta     string
		wantAccept   string
		wantEncoding string
	}{
		{
			name:   "authenticated, no caller version gets the default",
			apiKey: "contract-secret", wantVersion: "2023-06-01", wantAccept: "", wantEncoding: "",
		},
		{
			name:   "authenticated, caller anthropic-version wins",
			apiKey: "contract-secret", wantVersion: "2024-10-22", wantAccept: "", wantEncoding: "",
			inbound: http.Header{"Anthropic-Version": []string{"2024-10-22"}},
		},
		{
			name:      "anonymous, caller version and beta win, gzipped",
			anonymous: true, wantVersion: "2024-10-22", wantBeta: "contract-beta",
			wantAccept: "*/*", wantEncoding: "gzip",
			inbound: http.Header{"Anthropic-Version": []string{"2024-10-22"}, "Anthropic-Beta": []string{"contract-beta"}},
		},
		{
			name:      "anonymous streaming gets */* accept (capture value)",
			anonymous: true, stream: true, wantVersion: "2023-06-01",
			wantAccept: "*/*", wantEncoding: "gzip",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := NewProvider("opencode", srv.URL, tc.apiKey, nil)
			payload := map[string]interface{}{
				"model":      "claude-sonnet-4",
				"max_tokens": 10,
				"messages":   []interface{}{map[string]interface{}{"role": "user", "content": padded}},
			}
			if tc.stream {
				payload["stream"] = true
			}
			rawBody, _ := json.Marshal(payload)
			inbound := tc.inbound
			if inbound == nil {
				inbound = http.Header{}
			}
			body, _, status, err := prov.AnthropicMessages(context.Background(), rawBody, inbound)
			contractDrain(t, body, status, err)

			req := cap.last(t)
			if req.path != "/messages" {
				t.Fatalf("path = %q, want /messages", req.path)
			}
			h := req.header
			// Same identity/session headers as every other lane, per auth class.
			if tc.anonymous {
				assertAnonymousIdentity(t, h, tc.wantAccept)
			} else {
				assertAuthenticatedIdentity(t, h, "Bearer contract-secret", tc.wantAccept)
			}
			if got := h.Get("x-opencode-client"); got != ClientName {
				t.Errorf("x-opencode-client = %q, want %q", got, ClientName)
			}
			assertContractSessionHeaders(t, h)
			if tp := h.Get("traceparent"); !traceparentRe.MatchString(tp) {
				t.Errorf("traceparent = %q, want 00-<32hex>-<16hex>-01", tp)
			}
			if got := h.Get("x-opencode-project"); got != ProjectGlobal {
				t.Errorf("x-opencode-project = %q, want %q", got, ProjectGlobal)
			}
			if got := h.Get("Content-Encoding"); got != tc.wantEncoding {
				t.Errorf("Content-Encoding = %q, want %q", got, tc.wantEncoding)
			}
			// anthropic-version: caller value wins; the literal default is
			// AnthropicMessages' "2023-06-01" (opencode.go; no named constant).
			if got := h.Get("anthropic-version"); got != tc.wantVersion {
				t.Errorf("anthropic-version = %q, want %q", got, tc.wantVersion)
			}
			if got := h.Get("anthropic-beta"); got != tc.wantBeta {
				t.Errorf("anthropic-beta = %q, want %q (caller passthrough, absent otherwise)", got, tc.wantBeta)
			}

			// The caller's Anthropic body passes through verbatim.
			b := req.decodedBody(t)
			if b["model"] != "claude-sonnet-4" || b["max_tokens"] != float64(10) {
				t.Errorf("body model/max_tokens = %v/%v, want claude-sonnet-4/10 verbatim", b["model"], b["max_tokens"])
			}
			msgs := contractMessages(t, b)
			if len(msgs) != 1 || msgs[0]["content"] != padded {
				t.Errorf("messages must pass through verbatim, got %v", b["messages"])
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Section 5: project + session precedence.
//
// The main project precedence (inbound > configured > global) is pinned by
// TestResolveProjectPrecedence and session stability/model-switch reuse by
// TestSessionStablePerConversation / TestSessionReusedAcrossModelSwitchDirect
// / TestSessionInboundHeaderKeying / TestSessionNativeVerbatim -- those are
// not duplicated here. The gaps pinned below are the trim/blank/case edges
// of resolveProject, the alias precedence of providers.InboundSessionID (no
// test existed), and wire-level cross-lane session/project identity.
// ---------------------------------------------------------------------------

func TestContractResolveProjectPrecedenceEdges(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	cases := []struct {
		name    string
		headers map[string]string
		inbound string
		want    string
	}{
		{"blank configured falls through to global", map[string]string{"x-opencode-project": "   "}, "", ProjectGlobal},
		{"blank inbound and blank configured fall to global", map[string]string{"x-opencode-project": ""}, "  ", ProjectGlobal},
		{"configured key is case-insensitive", map[string]string{"X-OpenCode-Project": "cfg-case"}, "", "cfg-case"},
		{"inbound is trimmed", map[string]string{"x-opencode-project": "cfg"}, "  inbound-proj  ", "inbound-proj"},
		{"configured is trimmed", map[string]string{"x-opencode-project": "  cfg-proj  "}, "", "cfg-proj"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := NewProvider("opencode", "https://example.invalid", "", tc.headers)
			if got := prov.resolveProject(tc.inbound); got != tc.want {
				t.Errorf("resolveProject(%q) = %q, want %q", tc.inbound, got, tc.want)
			}
		})
	}
}

func TestContractSessionAndProjectAcrossLanes(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	prov := NewProvider("opencode", srv.URL, "contract-secret", map[string]string{
		"x-opencode-project": "cfg-proj",
	})
	prov.SetHarness("SYS", contractHarnessTools("edit"))

	// A native-shaped downstream id (ses_ + 12 hex + 14 base62) is the real
	// CLI's own session and must be used verbatim on every lane.
	native := "ses_0123456789abABCDEFGHIJKLMN"
	if !nativeSessionRe.MatchString(native) {
		t.Fatalf("fixture %q is not a native session id", native)
	}

	chat := func(session, project, first string) contractCaptured {
		t.Helper()
		body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
			Model:     "mimo-v2.6",
			SessionID: session,
			ProjectID: project,
			Messages:  []providers.ChatMessage{{Role: "user", Content: first}},
		})
		contractDrain(t, body, status, err)
		return cap.last(t)
	}
	messages := func(headers http.Header, first string) contractCaptured {
		t.Helper()
		raw, _ := json.Marshal(map[string]interface{}{
			"model":      "claude-sonnet-4",
			"max_tokens": 10,
			"messages":   []interface{}{map[string]interface{}{"role": "user", "content": first}},
		})
		body, _, status, err := prov.AnthropicMessages(context.Background(), raw, headers)
		contractDrain(t, body, status, err)
		return cap.last(t)
	}
	assertSessionIs := func(req contractCaptured, want string) {
		t.Helper()
		if got := assertContractSessionHeaders(t, req.header); got != want {
			t.Errorf("%s session = %q, want %q", req.path, got, want)
		}
	}

	// Native id verbatim on chat; inbound project wins over configured on wire.
	req := chat(native, "inbound-proj", "native-one")
	assertSessionIs(req, native)
	if got := req.header.Get("x-opencode-project"); got != "inbound-proj" {
		t.Errorf("chat x-opencode-project = %q, want inbound value over configured cfg-proj", got)
	}
	if got := prov.sessions().Len(); got != 0 {
		t.Errorf("session store len = %d after native chat, want 0 (verbatim ids are never stored)", got)
	}

	// Native id verbatim on messages too, keyed from the inbound header.
	req = messages(http.Header{
		"X-Opencode-Session": []string{native},
		"X-Opencode-Project": []string{"msg-proj"},
	}, "native-two")
	assertSessionIs(req, native)
	if got := req.header.Get("x-opencode-project"); got != "msg-proj" {
		t.Errorf("messages x-opencode-project = %q, want inbound header value", got)
	}
	if got := prov.sessions().Len(); got != 0 {
		t.Errorf("session store len = %d after native messages, want 0", got)
	}

	// Non-native inbound identity keys the store, shared across lanes:
	// chat SessionID field and messages x-session-id header resolve to the
	// same minted session, whatever the later messages say.
	req = chat("conv-contract-1", "", "one")
	minted1 := req.header.Get("x-opencode-session-id")
	if !nativeSessionRe.MatchString(minted1) {
		t.Fatalf("minted session %q does not match CLI shape", minted1)
	}
	assertSessionIs(messages(http.Header{"X-Session-Id": []string{"conv-contract-1"}}, "two"), minted1)
	assertSessionIs(chat("conv-contract-1", "", "three"), minted1)
	if got := prov.sessions().Len(); got != 1 {
		t.Fatalf("session store len = %d, want 1 shared cross-lane entry", got)
	}

	// Alias precedence: x-opencode-session outranks x-session-id
	// (providers.InboundSessionID order), so the minted id above is reused.
	assertSessionIs(messages(http.Header{
		"X-Session-Id":       []string{"conv-contract-2"},
		"X-Opencode-Session": []string{"conv-contract-1"},
	}, "alias"), minted1)

	// A different inbound identity mints a different session.
	req = messages(http.Header{"X-Conversation-Id": []string{"conv-contract-2"}}, "one")
	if got := req.header.Get("x-opencode-session-id"); got == minted1 || !nativeSessionRe.MatchString(got) {
		t.Errorf("conv-contract-2 session = %q, want a fresh minted id distinct from %q", got, minted1)
	}
	if got := prov.sessions().Len(); got != 2 {
		t.Errorf("session store len = %d, want 2", got)
	}
}

// ---------------------------------------------------------------------------
// Section 6: body shape invariants across lanes.
// ---------------------------------------------------------------------------

func TestContractBodyShapeInvariants(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	callerTool := func() []interface{} { return []interface{}{contractChatTool("mine")} }
	cases := []struct {
		name          string
		apiKey        string
		wantPath      string
		wantStream    bool // expected upstream stream value when the key is present
		streamPresent bool
		responsesKeys bool // store/include/prompt_cache_key belong to Responses only
		toolsForm     string
		wantToolNames []string
		wantMaxKey    string
		wantMaxVal    float64
		req           *providers.ChatRequest
	}{
		{
			name: "authenticated non-free chat", apiKey: "contract-secret",
			wantPath: "/chat/completions", streamPresent: false,
			toolsForm: "chat", wantToolNames: []string{"mine"},
			wantMaxKey: "max_tokens", wantMaxVal: 1234,
			req: &providers.ChatRequest{
				Model: "mimo-v2.6", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
				Tools: callerTool(), Temperature: contractFloatPtr(0.7), TopP: contractFloatPtr(0.9),
				MaxTokens: intPtr(1234),
			},
		},
		{
			name: "anonymous free chat forces stream", apiKey: "",
			wantPath: "/chat/completions", streamPresent: true, wantStream: true,
			toolsForm: "chat", wantToolNames: []string{"mine", "read", "shell"},
			wantMaxKey: "max_tokens", wantMaxVal: 1234,
			req: &providers.ChatRequest{
				Model: "hy4-flash-free", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
				Tools: callerTool(), Temperature: contractFloatPtr(0.7), TopP: contractFloatPtr(0.9),
				MaxTokens: intPtr(1234),
				// Stream false: the free lane forces upstream stream=true.
			},
		},
		{
			name: "anonymous non-free chat keeps caller stream", apiKey: "",
			wantPath: "/chat/completions", streamPresent: true, wantStream: true,
			toolsForm: "chat", wantToolNames: []string{"mine"},
			wantMaxKey: "max_tokens", wantMaxVal: 1234,
			req: &providers.ChatRequest{
				Model: "mimo-v2.6", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
				Tools: callerTool(), Temperature: contractFloatPtr(0.7), TopP: contractFloatPtr(0.9),
				MaxTokens: intPtr(1234), Stream: true,
			},
		},
		{
			name: "responses lane", apiKey: "",
			wantPath: "/responses", streamPresent: true, wantStream: true, responsesKeys: true,
			toolsForm: "responses", wantToolNames: []string{"mine", "read", "shell"},
			wantMaxKey: "max_output_tokens", wantMaxVal: 999,
			req: &providers.ChatRequest{
				Model: "muse-ember-1.1-free", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
				Tools: callerTool(), Temperature: contractFloatPtr(0.7), TopP: contractFloatPtr(0.9),
				MaxTokens: intPtr(999),
				// Stream false: the Responses surface still streams upstream.
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := NewProvider("opencode", srv.URL, tc.apiKey, nil)
			prov.SetHarness("CONTRACT_SYS", contractHarnessTools("read", "shell"))

			body, _, status, err := prov.ChatCompletion(context.Background(), tc.req)
			contractDrain(t, body, status, err)

			req := cap.last(t)
			if req.path != tc.wantPath {
				t.Fatalf("path = %q, want %q", req.path, tc.wantPath)
			}
			b := req.decodedBody(t)

			// Model is the bare id the provider was handed (the router strips
			// the opencode/ routing prefix before calling this provider) and
			// is forwarded unchanged -- never re-prefixed on the wire.
			if b["model"] != tc.req.Model {
				t.Errorf("model = %v, want bare %q", b["model"], tc.req.Model)
			}
			if strings.Contains(fmt.Sprint(b["model"]), "/") {
				t.Errorf("model = %v must not carry a provider prefix", b["model"])
			}
			// Stream presence/value per lane (see table rationale above).
			if v, present := b["stream"]; present != tc.streamPresent {
				t.Errorf("stream present = %v (value %v), want present=%v", present, v, tc.streamPresent)
			} else if present && v != tc.wantStream {
				t.Errorf("stream = %v, want %v", v, tc.wantStream)
			}
			// Responses-only keys never leak onto the chat lane and vice versa.
			if tc.responsesKeys {
				if v, present := b["store"]; !present || v != false {
					t.Errorf("store = %v (present=%v), want explicit false on Responses", v, present)
				}
				if _, present := b["include"]; !present {
					t.Errorf("include missing on Responses lane")
				}
				if b["prompt_cache_key"] != req.header.Get("x-opencode-session-id") {
					t.Errorf("prompt_cache_key = %v, want the session id", b["prompt_cache_key"])
				}
			} else {
				assertContractNoKeys(t, b, "store", "include", "prompt_cache_key")
			}
			// The legacy functions key never appears on either lane.
			assertContractNoKeys(t, b, "functions")
			// Caller sampling parameters survive on both lanes.
			if got, _ := b["temperature"].(float64); got != 0.7 {
				t.Errorf("temperature = %v, want caller 0.7 preserved", b["temperature"])
			}
			if got, _ := b["top_p"].(float64); got != 0.9 {
				t.Errorf("top_p = %v, want caller 0.9 preserved", b["top_p"])
			}
			// The caller budget survives under the lane's own spelling, and
			// the other spellings are not synthesized alongside it.
			if b[tc.wantMaxKey] != tc.wantMaxVal {
				t.Errorf("%s = %v, want caller budget %v", tc.wantMaxKey, b[tc.wantMaxKey], tc.wantMaxVal)
			}
			for _, other := range []string{"max_tokens", "max_output_tokens", "max_completion_tokens"} {
				if other != tc.wantMaxKey {
					assertContractNoKeys(t, b, other)
				}
			}
			// Tools use the lane's own form: nested chat form vs flat Responses.
			names := contractToolNames(b)
			for _, want := range tc.wantToolNames {
				if !names[want] {
					t.Errorf("tool %q missing (have %v)", want, names)
				}
			}
			for _, raw := range b["tools"].([]interface{}) {
				tm, _ := raw.(map[string]interface{})
				_, nested := tm["function"]
				_, flatName := tm["name"]
				switch tc.toolsForm {
				case "chat":
					if !nested || flatName {
						t.Errorf("chat tool must be {type:function,function:{name,...}} with no flat name, got %v", tm)
					}
				case "responses":
					if nested || !flatName {
						t.Errorf("Responses tool must be flat {type:function,name,...} with no nested function, got %v", tm)
					}
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Section 7: negative / guard tests.
// ---------------------------------------------------------------------------

// TestContractReservedHeadersNeverOnWire is the security guard: the
// reserved config-only headers (harness file pointers and the legacy TLS
// switch) steer construction only and must never leak onto an outgoing
// request, on any lane. Existing tests pin them stripped from the
// provider's header map; this pins the wire.
func TestContractReservedHeadersNeverOnWire(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	// Point the reserved file headers at readable files so construction
	// uses them (and quietens fallback logging), in mixed case to prove
	// the strip is case-insensitive.
	promptFile := writeHarnessFile(t, "prompt.txt", "GUARD_HARNESS_PROMPT")
	toolsFile := writeHarnessFile(t, "tools.json", `[{"type":"function","name":"read","description":"r","parameters":{"type":"object"}}]`)
	reserved := []string{"x-goroute-harness-prompt-file", "x-goroute-harness-tools-file", "x-goroute-tls-fingerprint"}

	prov := NewProvider("opencode", srv.URL, "", map[string]string{
		"X-Goroute-Harness-Prompt-File": promptFile,
		"x-goroute-harness-tools-file":  toolsFile,
		"X-GOROUTE-TLS-FINGERPRINT":     "bun",
		"x-custom-contract":             "keep-me",
	})
	for _, name := range reserved {
		if v := headerValue(prov.headers, name); v != "" {
			t.Errorf("provider headers retain reserved %q = %q after construction", name, v)
		}
	}

	// One call per lane on the same provider.
	body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "hy4-flash-free", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	contractDrain(t, body, status, err)
	body, _, status, err = prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "muse-ember-1.1-free", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	contractDrain(t, body, status, err)
	raw, _ := json.Marshal(map[string]interface{}{
		"model": "claude-sonnet-4", "max_tokens": 10,
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
	})
	body, _, status, err = prov.AnthropicMessages(context.Background(), raw, http.Header{})
	contractDrain(t, body, status, err)

	captured := cap.snapshot()
	if len(captured) != 3 {
		t.Fatalf("captured %d inference requests, want 3 (chat, responses, messages)", len(captured))
	}
	for _, req := range captured {
		for key := range req.header {
			for _, name := range reserved {
				if strings.EqualFold(key, name) {
					t.Errorf("%s wire request carries reserved header %q -- config-only headers must never be sent upstream", req.path, key)
				}
			}
		}
	}
	// Non-reserved configured headers still pass through (the guard is not
	// a blanket strip).
	if got := captured[0].header.Get("x-custom-contract"); got != "keep-me" {
		t.Errorf("x-custom-contract = %q, want configured value passed through", got)
	}
}

// TestContractNonFreeChatNeverFreeShaped guards the other direction: a
// non-free model must never receive free-lane shaping, authenticated or
// anonymous. Complements TestNonFreeChatRequestNotInjected (authenticated,
// no caller tools) with caller-tools passthrough, the anonymous row, and a
// caller-stream-true row.
func TestContractNonFreeChatNeverFreeShaped(t *testing.T) {
	srv, cap := newContractServer(t)
	t.Setenv("HOME", t.TempDir())
	clearHarnessEnv(t)

	cases := []struct {
		name   string
		apiKey string
		stream bool
	}{
		{"authenticated stream false", "contract-secret", false},
		{"anonymous stream false", "", false},
		{"authenticated stream true", "contract-secret", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := NewProvider("opencode", srv.URL, tc.apiKey, nil)
			prov.SetHarness("HARNESS_MUST_NOT_APPEAR", contractHarnessTools("edit"))

			body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
				Model:    "mimo-v2.6",
				Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
				Tools:    []interface{}{contractChatTool("mine")},
				Stream:   tc.stream,
			})
			contractDrain(t, body, status, err)

			b := cap.last(t).decodedBody(t)
			// No harness system prompt prepended, no harness tools merged.
			msgs := contractMessages(t, b)
			if len(msgs) != 1 || msgs[0]["role"] != "user" {
				t.Errorf("messages = %v, want only the caller message (no harness injection)", b["messages"])
			}
			if names := contractToolNames(b); len(names) != 1 || !names["mine"] {
				t.Errorf("tools = %v, want only the caller tool (no harness merge)", b["tools"])
			}
			// No anonymous-lane synthesis either.
			assertContractNoKeys(t, b, "stream_options", "max_completion_tokens")
			// Stream mirrors the caller; it is never forced on this lane.
			if tc.stream && b["stream"] != true {
				t.Errorf("stream = %v, want true (caller true)", b["stream"])
			}
			if !tc.stream {
				if v, present := b["stream"]; present && v != false {
					t.Errorf("stream = %v, want absent/false (caller false, not forced)", v)
				}
			}
		})
	}
}
