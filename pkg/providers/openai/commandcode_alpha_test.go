package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ziuus/goroute/pkg/oauth"
	"github.com/ziuus/goroute/pkg/providers"
)

// TestCommandCodeAlphaFallback exercises the 403-on-chat → /alpha/generate
// fallback: the alpha SSE events must be translated into OpenAI chat chunks.
func TestCommandCodeAlphaFallback(t *testing.T) {
	var alphaPath string
	var alphaHeaders http.Header
	var alphaBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/provider/v1/chat/completions":
			// Go-plan: no provider API access.
			w.WriteHeader(http.StatusForbidden)
		case "/alpha/generate":
			alphaPath = r.URL.Path
			alphaHeaders = r.Header.Clone()
			json.NewDecoder(r.Body).Decode(&alphaBody)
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
	// CLI 1.100.0 fingerprint: x-session-id (the CLI's literal SESSION_ID
	// constant) is present, and equals the envelope threadId — both are set
	// from the same derived sessionID. CommandCode-Session-Id is absent: the
	// official CLI never sends it (zero matches in its cli.mjs).
	ocSid := alphaHeaders.Get("x-session-id")
	if ocSid == "" {
		t.Errorf("alpha x-session-id must be present")
	}
	if v := alphaHeaders.Get("CommandCode-Session-Id"); v != "" {
		t.Errorf("alpha CommandCode-Session-Id=%q, want absent (official CLI never sends it)", v)
	}
	if tid, _ := alphaBody["threadId"].(string); tid == "" || tid != ocSid {
		t.Errorf("alpha envelope threadId=%q != x-session-id=%q", tid, ocSid)
	}
	if v := alphaHeaders.Get("x-command-code-version"); v != oauth.CommandCodeVersion {
		t.Errorf("alpha x-command-code-version=%q, want %q", v, oauth.CommandCodeVersion)
	}
	if v := alphaHeaders.Get("User-Agent"); v != "cli" {
		t.Errorf("alpha User-Agent=%q, want %q", v, "cli")
	}
	if v := alphaHeaders.Get("x-cli-surface"); v != "cli" {
		t.Errorf("alpha x-cli-surface=%q, want %q", v, "cli")
	}
	if v := alphaHeaders.Get("x-cli-environment"); v != "production" {
		t.Errorf("alpha x-cli-environment=%q, want %q", v, "production")
	}
	if v := alphaHeaders.Get("x-project-slug"); v != "pi-cc" {
		t.Errorf("alpha x-project-slug=%q, want %q", v, "pi-cc")
	}
	if v := alphaHeaders.Get("x-taste-learning"); v != "false" {
		t.Errorf("alpha x-taste-learning=%q, want %q", v, "false")
	}
	if v := alphaHeaders.Get("x-co-flag"); v != "" {
		t.Errorf("alpha x-co-flag=%q, want absent (CLI 1.100.0 sends no x-co-flag)", v)
	}
	if v := alphaHeaders.Get("x-cli-surface-version"); v != "" {
		t.Errorf("alpha x-cli-surface-version=%q, want absent for surface cli", v)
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

// TestCCSessionIDGolden is the openai half of the cross-package golden vector
// shared with oauth.TestCommandCodeSessionIDGolden. It pins the ccSessionID
// wrapper to the exact derived UUID and to oauth.CommandCodeSessionID, so the
// chat/alpha hash cannot drift from the single oauth implementation. The
// literal was computed from the pre-dedupe openai.ccSessionID and is unchanged
// by delegating to oauth.
func TestCCSessionIDGolden(t *testing.T) {
	tenant, system := "tenant", "sys"
	msgs := []interface{}{map[string]interface{}{"role": "user", "content": "hello"}}
	const want = "a19e69f8-007e-4259-9834-a7dba0179125"

	got := ccSessionID(tenant, system, msgs)
	if got != want {
		t.Errorf("ccSessionID golden drift: got %q, want %q", got, want)
	}
	oa := oauth.CommandCodeSessionID(tenant, system, msgs)
	if oa != want {
		t.Errorf("oauth.CommandCodeSessionID golden drift: got %q, want %q", oa, want)
	}
	if got != oa {
		t.Errorf("ccSessionID %q != oauth.CommandCodeSessionID %q", got, oa)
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

func ccIntPtr(v int) *int { return &v }

func ccParams(t *testing.T, model string, cl *chatLike) map[string]interface{} {
	t.Helper()
	env := ccBuildCLIBody(model, cl)
	params, _ := env["params"].(map[string]interface{})
	if params == nil {
		t.Fatal("envelope params missing")
	}
	return params
}

// TestCCMuseFloorRaisesSmallBudget: Muse models run a hidden server-side
// reasoning phase that eats a small caller budget (observed ~6.7k reasoning
// tokens), so an explicit small max_tokens is floored.
func TestCCMuseFloorRaisesSmallBudget(t *testing.T) {
	for _, model := range []string{"meta/muse-ember-1.1:free", "muse-spark-1.3-contributor", "cmd/meta/muse-ember-1.1-free"} {
		params := ccParams(t, model, &chatLike{MaxTokens: ccIntPtr(1024)})
		if got := params["max_tokens"]; got != providers.MuseMinOutputTokens {
			t.Errorf("%s: max_tokens=%v, want floored %d", model, got, providers.MuseMinOutputTokens)
		}
	}
	// Budgets at/above the floor are untouched.
	params := ccParams(t, "meta/muse-ember-1.1:free", &chatLike{MaxTokens: ccIntPtr(20000)})
	if got := params["max_tokens"]; got != 20000 {
		t.Errorf("above-floor budget changed: got %v, want 20000", got)
	}
}

// TestCCNonMuseBudgetUnchanged: the floor is Muse-scoped; other models keep
// the caller's explicit budget (tests/probes legitimately send tiny ones).
func TestCCNonMuseBudgetUnchanged(t *testing.T) {
	params := ccParams(t, "deepseek/deepseek-v4-flash", &chatLike{MaxTokens: ccIntPtr(1024)})
	if got := params["max_tokens"]; got != 1024 {
		t.Fatalf("non-muse max_tokens=%v, want 1024", got)
	}
}

// TestCCMuseNoBudgetStaysAbsent: no caller budget ⇒ no synthesized budget
// (the gateway default applies), even for Muse models.
func TestCCMuseNoBudgetStaysAbsent(t *testing.T) {
	params := ccParams(t, "meta/muse-ember-1.1:free", &chatLike{})
	if _, ok := params["max_tokens"]; ok {
		t.Fatalf("max_tokens synthesized: %v", params["max_tokens"])
	}
}

// TestCCMaxCompletionTokensMapped: the newer OpenAI spelling normalizes into
// the budget the alpha envelope actually sends.
func TestCCMaxCompletionTokensMapped(t *testing.T) {
	cl := ccBuildChatLike(ChatRequestView{MaxCompletionTokens: ccIntPtr(2048)})
	if cl.MaxTokens == nil || *cl.MaxTokens != 2048 {
		t.Fatalf("chatLike.MaxTokens=%v, want 2048", cl.MaxTokens)
	}
	params := ccParams(t, "deepseek/deepseek-v4-flash", cl)
	if got := params["max_tokens"]; got != 2048 {
		t.Fatalf("params max_tokens=%v, want 2048", got)
	}
	// Explicit max_tokens wins over max_completion_tokens.
	cl2 := ccBuildChatLike(ChatRequestView{MaxTokens: ccIntPtr(512), MaxCompletionTokens: ccIntPtr(2048)})
	if cl2.MaxTokens == nil || *cl2.MaxTokens != 512 {
		t.Fatalf("chatLike.MaxTokens=%v, want 512 (max_tokens wins)", cl2.MaxTokens)
	}
}

// TestCCReasoningPassthrough: reasoning controls reach the alpha params so
// the gateway default effort doesn't silently apply.
func TestCCReasoningPassthrough(t *testing.T) {
	cl := &chatLike{ReasoningEffort: "high", Thinking: map[string]interface{}{"type": "enabled", "budget_tokens": 4096}}
	params := ccParams(t, "deepseek/deepseek-v4-flash", cl)
	if params["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort=%v, want high", params["reasoning_effort"])
	}
	if _, ok := params["thinking"].(map[string]interface{}); !ok {
		t.Fatalf("thinking passthrough missing: %v", params["thinking"])
	}
}

// alphaTestServer returns a fake Command Code whose alpha endpoint plays the
// given raw SSE bodies in order.
func alphaTestServer(t *testing.T, alphaBodies ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/provider/v1/chat/completions" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, b := range alphaBodies {
			io.WriteString(w, b)
		}
	}))
}

func alphaStreamChat(t *testing.T, server *httptest.Server) string {
	t.Helper()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{
		Model:    "meta/muse-ember-1.1:free",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, _, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	defer body.Close()
	out, _ := io.ReadAll(body)
	return string(out)
}

// TestCommandCodeAlphaStreamCut: EOF before a finish event after output was
// sent is a cut — surfaced as finish_reason=error (not a fake stop), with
// exactly one [DONE].
func TestCommandCodeAlphaStreamCut(t *testing.T) {
	server := alphaTestServer(t, "data: {\"type\":\"text-delta\",\"text\":\"partial\"}\n\n")
	defer server.Close()
	got := alphaStreamChat(t, server)
	if !strings.Contains(got, `"content":"partial"`) {
		t.Fatalf("partial content missing: %s", got)
	}
	if !strings.Contains(got, `"finish_reason":"error"`) {
		t.Fatalf("cut not surfaced as error finish: %s", got)
	}
	if n := strings.Count(got, "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] count=%d, want 1: %s", n, got)
	}
}

// TestCommandCodeAlphaErrorEvent: an alpha error event ends the stream with
// an error finish and a single [DONE].
func TestCommandCodeAlphaErrorEvent(t *testing.T) {
	server := alphaTestServer(t,
		"data: {\"type\":\"text-delta\",\"text\":\"hi\"}\n\n",
		"data: {\"type\":\"error\",\"error\":{\"message\":\"boom\"}}\n\n",
		"data: {\"type\":\"text-delta\",\"text\":\"late\"}\n\n",
	)
	defer server.Close()
	got := alphaStreamChat(t, server)
	if !strings.Contains(got, `"finish_reason":"error"`) {
		t.Fatalf("error finish missing: %s", got)
	}
	if strings.Contains(got, `"content":"late"`) {
		t.Fatalf("deltas after error leaked through: %s", got)
	}
	if n := strings.Count(got, "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] count=%d, want 1: %s", n, got)
	}
}

// TestCommandCodeAlphaSingleDoneAfterFinish: events after finish (e.g.
// provider-metadata) must not produce a second finish/DONE pair.
func TestCommandCodeAlphaSingleDoneAfterFinish(t *testing.T) {
	server := alphaTestServer(t,
		"data: {\"type\":\"text-delta\",\"text\":\"done\"}\n\n",
		"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n",
		"data: {\"type\":\"provider-metadata\",\"providerMetadata\":{}}\n\n",
	)
	defer server.Close()
	got := alphaStreamChat(t, server)
	if n := strings.Count(got, "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] count=%d, want 1: %s", n, got)
	}
	if n := strings.Count(got, `"finish_reason":"stop"`); n != 1 {
		t.Fatalf("stop finish count=%d, want 1: %s", n, got)
	}
}

// TestCCShouldContinueNarration pins the narration-stop heuristic: short
// action announcements with no tool calls continue; completed answers and
// long reports do not.
func TestCCShouldContinueNarration(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"Verifying Salam's two should-fixes and the OPS-06 range nit myself now.", true},
		{"Spot-checking the remaining cited lines the verdict didn't cover.", true},
		{"Now systematically verifying every citation the verdict claimed, starting with the ones it may have skimmed.", true},
		{"Resuming — verifying the two should-fixes against the code.", true},
		{"Both should-fixes verified true. Spot-checking the remaining cited lines the verdict didn't cover.", true},
		{"Initial pass complete — now verifying synchronization claims against callers.", true},
		{"I'll verify those lines now.", true},
		{"Let me check the remaining citations:", true},
		{"models.dart:2915 is indeed the `DiscussionPrompt` comment. Now confirming the doc sides — what MODERATION_SYSTEM.md/VIRAL…/OPERATIONAL_REVIEW actually say.", true},
		{"Should-fix #1 citations check out (`moderation_service.go:84`). Done.", false},
		{"My pending verification just got cut off by the verdict landing. Verifying Salam's two should-fixes and the OPS-06 range nit myself now.", true},
		{"Done — verified true.", false},
		{"Verification complete.", false},
		{"Each composite exhibits a divisor strictly between 1 and itself, so is not prime.", false},
		{"The primes never terminate.", false},
		{"Final answer: Day 14.", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := ccShouldContinueNarration(tc.text, 0); got != tc.want {
			t.Errorf("ccShouldContinueNarration(%q)=%v want %v", tc.text, got, tc.want)
		}
	}
	// Tool calls already made: never continue.
	if ccShouldContinueNarration("Verifying the lines now.", 1) {
		t.Error("toolCalls>0 must not continue")
	}
	// Long reports: never continue, even with a gerund ending.
	long := strings.Repeat("This section explains the behavior in detail. ", 120) + "Now verifying the final claim."
	if ccShouldContinueNarration(long, 0) {
		t.Error("long report must not continue")
	}
}

// alphaSeqServer plays back per-call alpha SSE bodies and counts calls.
func alphaSeqServer(t *testing.T, bodies []string, calls *int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/provider/v1/chat/completions" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		n := *calls
		*calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n < len(bodies) {
			io.WriteString(w, bodies[n])
		}
	}))
}

func alphaToolsChat(t *testing.T, server *httptest.Server) string {
	t.Helper()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{
		Model:    "meta/muse-ember-1.1:free",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "verify the lines"}},
		Tools: []interface{}{map[string]interface{}{
			"type":     "function",
			"function": map[string]interface{}{"name": "read", "parameters": map[string]interface{}{"type": "object"}},
		}},
	}
	body, _, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	defer body.Close()
	out, _ := io.ReadAll(body)
	return string(out)
}

// TestCommandCodeAlphaNarrationContinuation: a tools-enabled turn that stops
// after announcing an action (no tool calls) is continued in the same
// stream; the intermediate finish is suppressed (single finish + [DONE]).
func TestCommandCodeAlphaNarrationContinuation(t *testing.T) {
	calls := 0
	server := alphaSeqServer(t, []string{
		"data: {\"type\":\"text-delta\",\"text\":\"Verifying the cited lines now.\"}\n\n" +
			"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n",
		"data: {\"type\":\"tool-call\",\"toolCallId\":\"call_1\",\"toolName\":\"read\",\"input\":{\"path\":\"x.go\"}}\n\n" +
			"data: {\"type\":\"finish\",\"finishReason\":\"tool-calls\"}\n\n",
	}, &calls)
	defer server.Close()

	got := alphaToolsChat(t, server)
	if calls != 2 {
		t.Fatalf("alpha calls=%d, want 2 (initial + 1 continuation)", calls)
	}
	if !strings.Contains(got, "Verifying the cited lines now.") {
		t.Fatalf("narration missing: %s", got)
	}
	if !strings.Contains(got, `"tool_calls"`) {
		t.Fatalf("continued tool call missing: %s", got)
	}
	if strings.Contains(got, `"finish_reason":"stop"`) {
		t.Fatalf("intermediate stop leaked: %s", got)
	}
	if n := strings.Count(got, "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] count=%d, want 1: %s", n, got)
	}
	if n := strings.Count(got, `"finish_reason":"tool_calls"`); n != 1 {
		t.Fatalf("tool_calls finish count=%d, want 1: %s", n, got)
	}
}

// TestCommandCodeAlphaNoContinueOnFinalAnswer: a completed answer (no
// action-announcing ending) is not continued.
func TestCommandCodeAlphaNoContinueOnFinalAnswer(t *testing.T) {
	calls := 0
	server := alphaSeqServer(t, []string{
		"data: {\"type\":\"text-delta\",\"text\":\"Both should-fixes verified true. The verdict stands as written.\"}\n\n" +
			"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n",
	}, &calls)
	defer server.Close()

	got := alphaToolsChat(t, server)
	if calls != 1 {
		t.Fatalf("alpha calls=%d, want 1 (no continuation for final answer)", calls)
	}
	if n := strings.Count(got, "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] count=%d, want 1: %s", n, got)
	}
}

// TestCommandCodeAlphaPreContentErrorFailsOver: an alpha SSE whose FIRST
// event is an error (no text/reasoning/tool-call/finish before it) must not
// be returned to the client as a committed 200 stream with an in-band
// finish_reason=error (which interrupts the client session). ChatCompletion
// must instead return a non-stream 502 JSON error body so the router fails
// over to the next combo target.
func TestCommandCodeAlphaPreContentErrorFailsOver(t *testing.T) {
	server := alphaTestServer(t,
		"data: {\"type\":\"error\",\"error\":{\"message\":\"Bad Request\"}}\n\n",
	)
	defer server.Close()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{
		Model:    "recursive/flint-v1.1:free",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, code, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err=%v, want nil (non-2xx body result)", err)
	}
	if isStream {
		t.Fatalf("isStream=true, want false (pre-content error must not commit a stream)")
	}
	if code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", code)
	}
	if body == nil {
		t.Fatal("body=nil, want JSON error body")
	}
	defer body.Close()
	out, _ := io.ReadAll(body)
	got := string(out)
	if !strings.Contains(got, "Bad Request") {
		t.Fatalf("error body missing alpha message: %s", got)
	}
	if strings.Contains(got, `"finish_reason":"error"`) || strings.Contains(got, "data: [DONE]") {
		t.Fatalf("pre-content error leaked an in-band stream finish to the client: %s", got)
	}
}

// TestCommandCodeAlphaPreContentEOFIs502: an alpha stream that ends (EOF)
// with zero events before any content/finish is a pre-content failure, not
// a silent empty stop: ChatCompletion returns a non-stream 502.
func TestCommandCodeAlphaPreContentEOFIs502(t *testing.T) {
	server := alphaTestServer(t, "")
	defer server.Close()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{
		Model:    "recursive/flint-v1.1:free",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, code, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err=%v, want nil (non-2xx body result)", err)
	}
	if isStream {
		t.Fatalf("isStream=true, want false (pre-content EOF must not commit a stream)")
	}
	if code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", code)
	}
	if body == nil {
		t.Fatal("body=nil, want JSON error body")
	}
	defer body.Close()
	out, _ := io.ReadAll(body)
	got := string(out)
	if strings.Contains(got, `"finish_reason":"stop"`) {
		t.Fatalf("pre-content EOF surfaced as silent stop: %s", got)
	}
}

// TestCommandCodeAlphaFinishOnlyCommits: a finish event as the first
// meaningful event commits the 200 (empty but successful stream still ends
// with a stop finish and one [DONE]), mirroring opencodecli's streamGate.
func TestCommandCodeAlphaFinishOnlyCommits(t *testing.T) {
	server := alphaTestServer(t,
		"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n",
	)
	defer server.Close()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{
		Model:    "m",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, code, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !isStream || code != http.StatusOK {
		t.Fatalf("stream=%v code=%d, want true/200 (finish commits)", isStream, code)
	}
	out, _ := io.ReadAll(body)
	body.Close()
	if !strings.Contains(string(out), `"finish_reason":"stop"`) {
		t.Fatalf("finish-only stream missing stop finish: %s", out)
	}
	if n := strings.Count(string(out), "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] count=%d, want 1: %s", n, out)
	}
}

// TestCommandCodeAlphaNonStreamPreContentError: a non-streaming alpha
// stream containing only an error event (no content) returns a 502 JSON
// error body, not a 200 completion with empty content.
func TestCommandCodeAlphaNonStreamPreContentError(t *testing.T) {
	server := alphaTestServer(t,
		"data: {\"type\":\"error\",\"error\":{\"message\":\"Bad Request\"}}\n\n",
	)
	defer server.Close()
	prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
	req := &providers.ChatRequest{
		Model:    "recursive/flint-v1.1:free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, code, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("err=%v, want nil (non-2xx body result)", err)
	}
	if isStream {
		t.Fatalf("isStream=true, want false")
	}
	if code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", code)
	}
	if body == nil {
		t.Fatal("body=nil, want JSON error body")
	}
	defer body.Close()
	out, _ := io.ReadAll(body)
	if !strings.Contains(string(out), "Bad Request") {
		t.Fatalf("error body missing alpha message: %s", out)
	}
}

// TestCommandCodeAlphaStartEventGating: non-meaningful preamble events
// (e.g. type=start) neither commit the 200 nor are lost: start-then-error
// still fails over with a 502, and start-then-content still streams the
// content normally.
func TestCommandCodeAlphaStartEventGating(t *testing.T) {
	t.Run("start then error is 502", func(t *testing.T) {
		server := alphaTestServer(t,
			"data: {\"type\":\"start\"}\n\n",
			"data: {\"type\":\"error\",\"error\":{\"message\":\"Bad Request\"}}\n\n",
		)
		defer server.Close()
		prov := NewProvider("commandcode", server.URL+"/provider/v1", "cc_key", nil)
		req := &providers.ChatRequest{
			Model:    "recursive/flint-v1.1:free",
			Stream:   true,
			Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		}
		body, isStream, code, err := prov.ChatCompletion(context.Background(), req)
		if err != nil {
			t.Fatalf("err=%v, want nil", err)
		}
		if isStream || code != http.StatusBadGateway {
			t.Fatalf("stream=%v code=%d, want false/502", isStream, code)
		}
		out, _ := io.ReadAll(body)
		body.Close()
		if !strings.Contains(string(out), "Bad Request") {
			t.Fatalf("error body missing alpha message: %s", out)
		}
	})
	t.Run("start then content streams", func(t *testing.T) {
		server := alphaTestServer(t,
			"data: {\"type\":\"start\"}\n\n",
			"data: {\"type\":\"text-delta\",\"text\":\"hi\"}\n\n",
			"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n",
		)
		defer server.Close()
		got := alphaStreamChat(t, server)
		if !strings.Contains(got, `"content":"hi"`) {
			t.Fatalf("content after start missing: %s", got)
		}
		if !strings.Contains(got, `"finish_reason":"stop"`) {
			t.Fatalf("stop finish missing: %s", got)
		}
		if n := strings.Count(got, "data: [DONE]"); n != 1 {
			t.Fatalf("[DONE] count=%d, want 1: %s", n, got)
		}
	})
}

// TestCommandCodeAlphaContinuationBounded: a model that keeps narrating
// without tool calls is continued at most ccMaxContinuations times, then
// the stream finishes normally with a single [DONE].
func TestCommandCodeAlphaContinuationBounded(t *testing.T) {
	calls := 0
	narrate := "data: {\"type\":\"text-delta\",\"text\":\"Verifying the next lines now.\"}\n\n" +
		"data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n"
	server := alphaSeqServer(t, []string{narrate, narrate, narrate, narrate}, &calls)
	defer server.Close()

	got := alphaToolsChat(t, server)
	if calls != 1+ccMaxContinuations {
		t.Fatalf("alpha calls=%d, want %d (initial + bounded continuations)", calls, 1+ccMaxContinuations)
	}
	if n := strings.Count(got, "data: [DONE]"); n != 1 {
		t.Fatalf("[DONE] count=%d, want 1: %s", n, got)
	}
	if n := strings.Count(got, `"finish_reason":"stop"`); n != 1 {
		t.Fatalf("final stop count=%d, want 1: %s", n, got)
	}
}
