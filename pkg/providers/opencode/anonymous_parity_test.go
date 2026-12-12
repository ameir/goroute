package opencode

import (
	"bytes"
	"compress/gzip"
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
// shape captured live: Bearer public, 2.4.6 UA, four-segment b3,
// project "global" (9router fallback when the downstream sends none),
// gzipped body with stream_options + max_completion_tokens, and no
// reasoning_effort. Accept is */* -- the genuine CLI capture
// (/tmp/opencode/authcap/captures/4-headers.json, stream:true) sends
// "*/*", never text/event-stream, even though the free lane always
// streams upstream and even when the caller asked for a collapsed
// non-streaming response.
func TestAnonymousFreeChatMatchesGenuineCLIShape(t *testing.T) {
	srv, lastReq, lastBody := captureChatServer(t, "hy4-flash-free")
	t.Setenv("HOME", t.TempDir()) // no local CLI credential anywhere

	prov := NewProvider("opencode", srv.URL, "", nil)
	prov.SetHarness("SYS", []interface{}{
		map[string]interface{}{"type": "function", "name": "edit", "description": "d", "parameters": map[string]interface{}{"type": "object"}},
	})
	effort := "medium"
	body, isStream, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "hy4-flash-free",
		// Padded past the CLI's ~1024-byte gzip threshold: smaller
		// anonymous bodies are sent plain (see TestGzipPayloadMinSize).
		Messages:        []providers.ChatMessage{{Role: "user", Content: strings.Repeat("x", 2048)}},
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
		t.Errorf("Accept = %q, want */* (genuine CLI capture 4-headers.json, even though upstream streams)", got)
	}
	if got := h.Get("x-opencode-project"); got != "global" {
		t.Errorf("x-opencode-project = %q, want literal global fallback", got)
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

// Caller-supplied stream_options must survive anonymous free-lane
// shaping: include_usage is defaulted true only when the caller did not
// specify it, so an explicit false wins (like caller budgets), and
// unknown caller keys are preserved. The authenticated lane never
// synthesizes or rewrites stream_options.
func TestAnonymousStreamOptionsPreserved(t *testing.T) {
	harness := harnessConfig{prompt: "P"}

	// Explicit include_usage:false + an unknown key survive verbatim,
	// on both the shaped-request and marshaled-payload paths.
	caller := map[string]interface{}{"include_usage": false, "other_key": "x"}
	req := &providers.ChatRequest{
		Model:         "hy4-flash-free",
		Messages:      []providers.ChatMessage{{Role: "user", Content: "hi"}},
		StreamOptions: caller,
	}
	got := buildFreeLaneChatRequest(req, harness, true)
	so, ok := got.StreamOptions.(map[string]interface{})
	if !ok {
		t.Fatalf("StreamOptions = %T %v, want map", got.StreamOptions, got.StreamOptions)
	}
	if so["include_usage"] != false {
		t.Errorf("include_usage = %v, want caller false preserved", so["include_usage"])
	}
	if so["other_key"] != "x" {
		t.Errorf("other_key = %v, want caller x preserved", so["other_key"])
	}
	if len(so) != 2 {
		t.Errorf("stream_options = %v, want exactly the caller keys", so)
	}
	if len(caller) != 2 || caller["include_usage"] != false {
		t.Errorf("caller map mutated by shaping: %v", caller)
	}
	payload, err := freeLaneChatPayload(req, harness, true)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	pm := body["stream_options"].(map[string]interface{})
	if pm["include_usage"] != false || pm["other_key"] != "x" || len(pm) != 2 {
		t.Errorf("payload stream_options = %v, want caller keys verbatim", pm)
	}

	// Caller keys without include_usage gain the anonymous default, and
	// the caller map itself is not mutated to add it.
	caller2 := map[string]interface{}{"other_key": "x"}
	req2 := &providers.ChatRequest{
		Model:         "hy4-flash-free",
		Messages:      []providers.ChatMessage{{Role: "user", Content: "hi"}},
		StreamOptions: caller2,
	}
	got2 := buildFreeLaneChatRequest(req2, harness, true)
	so2, _ := got2.StreamOptions.(map[string]interface{})
	if so2["include_usage"] != true || so2["other_key"] != "x" {
		t.Errorf("stream_options = %v, want include_usage defaulted true, other_key preserved", so2)
	}
	if _, present := caller2["include_usage"]; present {
		t.Errorf("caller map mutated by shaping: %v", caller2)
	}

	// Absent stream_options still gets include_usage:true on the
	// anonymous lane.
	got3 := buildFreeLaneChatRequest(&providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}, harness, true)
	so3, _ := got3.StreamOptions.(map[string]interface{})
	if so3["include_usage"] != true || len(so3) != 1 {
		t.Errorf("stream_options = %v, want exactly include_usage=true", so3)
	}

	// Authenticated lane unchanged: caller value passes through with no
	// synthesis or rewrite, and absent stays absent.
	gotAuth := buildFreeLaneChatRequest(req, harness, false)
	soAuth, _ := gotAuth.StreamOptions.(map[string]interface{})
	if soAuth["include_usage"] != false || soAuth["other_key"] != "x" || len(soAuth) != 2 {
		t.Errorf("authenticated stream_options = %v, want caller value unchanged", soAuth)
	}
	gotAuthAbsent := buildFreeLaneChatRequest(&providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}, harness, false)
	if gotAuthAbsent.StreamOptions != nil {
		t.Errorf("authenticated StreamOptions = %v, want nil (no synthesis)", gotAuthAbsent.StreamOptions)
	}
}

// Non-object caller stream_options counts as unspecified on the
// anonymous lane: arrays, strings, and null are replaced with the
// synthesized {include_usage:true} rather than forwarded upstream.
// A present-but-null include_usage likewise defaults to true, while
// an explicit false (with unknown keys) and an absent stream_options
// keep their existing behavior.
func TestAnonymousStreamOptionsNonObjectAndNullIncludeUsage(t *testing.T) {
	harness := harnessConfig{prompt: "P"}
	newReq := func(so interface{}) *providers.ChatRequest {
		return &providers.ChatRequest{
			Model:         "hy4-flash-free",
			Messages:      []providers.ChatMessage{{Role: "user", Content: "hi"}},
			StreamOptions: so,
		}
	}
	wantSynthesized := func(name string, so interface{}) {
		t.Helper()
		got := buildFreeLaneChatRequest(newReq(so), harness, true)
		gotSO, ok := got.StreamOptions.(map[string]interface{})
		if !ok {
			t.Fatalf("%s: StreamOptions = %T %v, want synthesized map", name, got.StreamOptions, got.StreamOptions)
		}
		if gotSO["include_usage"] != true || len(gotSO) != 1 {
			t.Errorf("%s: stream_options = %v, want exactly include_usage=true", name, gotSO)
		}
	}

	wantSynthesized("array stream_options", []interface{}{"bogus"})
	wantSynthesized("string stream_options", "bogus")
	wantSynthesized("null stream_options", nil)

	// Absent (no stream_options at all) is unchanged: synthesized too.
	gotAbsent := buildFreeLaneChatRequest(&providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}, harness, true)
	soAbsent, _ := gotAbsent.StreamOptions.(map[string]interface{})
	if soAbsent["include_usage"] != true || len(soAbsent) != 1 {
		t.Errorf("absent stream_options: stream_options = %v, want exactly include_usage=true", soAbsent)
	}

	// include_usage present-but-null counts as unspecified.
	nullCaller := map[string]interface{}{"include_usage": nil}
	gotNull := buildFreeLaneChatRequest(newReq(nullCaller), harness, true)
	soNull, _ := gotNull.StreamOptions.(map[string]interface{})
	if soNull["include_usage"] != true || len(soNull) != 1 {
		t.Errorf("include_usage:null: stream_options = %v, want exactly include_usage=true", soNull)
	}
	if val, present := nullCaller["include_usage"]; !present || val != nil {
		t.Errorf("caller map mutated by shaping: %v", nullCaller)
	}

	// Explicit false + unknown key is preserved unchanged (also
	// covered by TestAnonymousStreamOptionsPreserved; pinned here
	// alongside the null case it contrasts with).
	falseCaller := map[string]interface{}{"include_usage": false, "other": "x"}
	gotFalse := buildFreeLaneChatRequest(newReq(falseCaller), harness, true)
	soFalse, _ := gotFalse.StreamOptions.(map[string]interface{})
	if soFalse["include_usage"] != false || soFalse["other"] != "x" || len(soFalse) != 2 {
		t.Errorf("include_usage:false: stream_options = %v, want caller keys verbatim", soFalse)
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
		Messages: []providers.ChatMessage{{Role: "user", Content: strings.Repeat("x", 2048)}},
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

// assertAnonymousIdentity pins the headers every anonymous surface must
// carry when the effective key is empty/"public" (wantAccept is the
// per-surface Accept: */* on chat/messages per the genuine CLI
// capture, text/event-stream on Responses where doResponses presets
// it and no capture exists yet).
func assertAnonymousIdentity(t *testing.T, h http.Header, wantAccept string) {
	t.Helper()
	if got := h.Get("Authorization"); got != "Bearer public" {
		t.Errorf("Authorization = %q, want Bearer public", got)
	}
	if got := h.Get("User-Agent"); got != AnonymousUserAgent {
		t.Errorf("User-Agent = %q, want %q", got, AnonymousUserAgent)
	}
	if got := h.Get("b3"); !b3FourSegRe.MatchString(got) {
		t.Errorf("b3 = %q, want four-segment", got)
	}
	if got := h.Get("Accept"); got != wantAccept {
		t.Errorf("Accept = %q, want %q", got, wantAccept)
	}
}

// assertAuthenticatedIdentity pins the unchanged headers for a real key.
func assertAuthenticatedIdentity(t *testing.T, h http.Header, wantAuth, wantAccept string) {
	t.Helper()
	if got := h.Get("Authorization"); got != wantAuth {
		t.Errorf("Authorization = %q, want %q", got, wantAuth)
	}
	if got := h.Get("User-Agent"); got != UserAgent {
		t.Errorf("User-Agent = %q, want unchanged %q", got, UserAgent)
	}
	if got := h.Get("b3"); !b3ThreeSegRe.MatchString(got) {
		t.Errorf("b3 = %q, want unchanged three-segment", got)
	}
	if got := h.Get("Accept"); got != wantAccept {
		t.Errorf("Accept = %q, want %q", got, wantAccept)
	}
	if got := h.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want plain JSON", got)
	}
}

// A configured key literally equal to "public" is anonymous on every
// surface — the effective key actually sent decides, not whether a key
// was configured. Chat: shaped + gzipped like the no-key anonymous lane.
func TestLiteralPublicKeyChatAnonymousLane(t *testing.T) {
	srv, lastReq, lastBody := captureChatServer(t, "hy4-flash-free")
	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", srv.URL, "public", nil)
	prov.SetHarness("SYS", []interface{}{
		map[string]interface{}{"type": "function", "name": "edit", "description": "d", "parameters": map[string]interface{}{"type": "object"}},
	})
	body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:           "hy4-flash-free",
		Messages:        []providers.ChatMessage{{Role: "user", Content: strings.Repeat("x", 2048)}},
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
	assertAnonymousIdentity(t, h, "*/*")
	if got := h.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip for literal-public chat", got)
	}
	b := *lastBody
	so, _ := b["stream_options"].(map[string]interface{})
	if so["include_usage"] != true {
		t.Errorf("stream_options = %v, want include_usage=true (anonymous shaping)", b["stream_options"])
	}
	if b["max_completion_tokens"] != float64(65536) {
		t.Errorf("max_completion_tokens = %v, want 65536 (anonymous shaping)", b["max_completion_tokens"])
	}
	if _, ok := b["reasoning_effort"]; ok {
		t.Errorf("reasoning_effort must be absent on anonymous lane, got %v", b["reasoning_effort"])
	}
}

// Responses surface: literal "public" is anonymous (gzipped, genuine
// identity); a real key on the same surface stays authenticated.
func TestLiteralPublicKeyResponsesAnonymousLane(t *testing.T) {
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

	call := func(prov *Provider) {
		t.Helper()
		prov.SetHarness("SYS", nil)
		body, isStream, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
			Model:    "muse-ember-1.1-free",
			Messages: []providers.ChatMessage{{Role: "user", Content: strings.Repeat("x", 2048)}},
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
	}

	call(NewProvider("opencode", srv.URL, "public", nil))
	assertAnonymousIdentity(t, lastReq.Header, "text/event-stream")
	if got := lastReq.Header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip for literal-public responses", got)
	}

	call(NewProvider("opencode", srv.URL, "test-secret", nil))
	assertAuthenticatedIdentity(t, lastReq.Header, "Bearer test-secret", "text/event-stream")
}

// Messages surface: literal "public" is anonymous (gzipped, genuine
// identity); a real key on the same surface stays authenticated.
func TestLiteralPublicKeyMessagesAnonymousLane(t *testing.T) {
	var lastReq *http.Request
	var lastBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/messages" {
			http.NotFound(w, r)
			return
		}
		lastReq = r
		lastBody = decodeRequestBody(t, r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}]}`)
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())

	rawBody := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4","max_tokens":10,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("x", 2048)))
	call := func(prov *Provider) {
		t.Helper()
		body, _, status, err := prov.AnthropicMessages(context.Background(), rawBody, http.Header{})
		if err != nil {
			t.Fatalf("AnthropicMessages: %v", err)
		}
		defer body.Close()
		io.Copy(io.Discard, body)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		if lastReq == nil {
			t.Fatal("upstream /messages never called")
		}
	}

	call(NewProvider("opencode", srv.URL, "public", nil))
	assertAnonymousIdentity(t, lastReq.Header, "*/*")
	if got := lastReq.Header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip for literal-public messages", got)
	}
	if lastBody["model"] != "claude-sonnet-4" {
		t.Errorf("upstream model = %v, want claude-sonnet-4 preserved", lastBody["model"])
	}

	call(NewProvider("opencode", srv.URL, "test-secret", nil))
	assertAuthenticatedIdentity(t, lastReq.Header, "Bearer test-secret", "")
}

// The CLI's fetch stack skips gzip below ~1024 bytes: gzipPayload must
// return small anonymous bodies unchanged (gzipped=false, so callers
// send no Content-Encoding) and compress at the threshold.
func TestGzipPayloadMinSize(t *testing.T) {
	small := []byte(strings.Repeat("x", anonymousGzipMinSize-1))
	out, gzipped, err := gzipPayload(small)
	if err != nil {
		t.Fatalf("gzipPayload(small): %v", err)
	}
	if gzipped {
		t.Error("body below threshold must not be gzipped")
	}
	if !bytes.Equal(out, small) {
		t.Error("body below threshold must be returned unchanged")
	}

	exact := []byte(strings.Repeat("x", anonymousGzipMinSize))
	out, gzipped, err = gzipPayload(exact)
	if err != nil {
		t.Fatalf("gzipPayload(exact): %v", err)
	}
	if !gzipped {
		t.Fatal("body at threshold must be gzipped")
	}
	gr, err := gzip.NewReader(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("gunzip threshold body: %v", err)
	}
	roundTrip, _ := io.ReadAll(gr)
	gr.Close()
	if !bytes.Equal(roundTrip, exact) {
		t.Error("gzipped body must round-trip to the original")
	}
}
