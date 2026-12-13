package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

// strictChatCall is one message.tool_calls entry of a collapsed
// (non-streaming) chat completion, in emitted order.
type strictChatCall struct {
	id   string
	name string
	args string
}

// strictChatResult is the strict view of a collapsed completion:
// every emitted tool call must carry a non-empty id and function
// name, no id may appear twice, and finish_reason must agree with
// the emitted calls (tool_calls iff at least one call, mirroring
// the hardened Responses strict assembler).
type strictChatResult struct {
	content    string
	finish     string
	calls      []strictChatCall
	hasToolset bool
	raw        map[string]interface{}
}

func strictParseCollapsedChat(t *testing.T, out []byte) strictChatResult {
	t.Helper()
	var got map[string]interface{}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("collapsed completion is not JSON: %v\n%s", err, out)
	}
	res := strictChatResult{raw: got}
	choices, _ := got["choices"].([]interface{})
	if len(choices) == 0 {
		t.Fatalf("collapsed completion has no choices: %s", out)
	}
	ch, _ := choices[0].(map[string]interface{})
	res.finish, _ = ch["finish_reason"].(string)
	msg, _ := ch["message"].(map[string]interface{})
	res.content, _ = msg["content"].(string)
	seenIDs := make(map[string]int)
	if rawTCs, ok := msg["tool_calls"].([]interface{}); ok {
		res.hasToolset = true
		for i, rawTC := range rawTCs {
			tc, _ := rawTC.(map[string]interface{})
			fn, _ := tc["function"].(map[string]interface{})
			id, _ := tc["id"].(string)
			name, _ := fn["name"].(string)
			args, _ := fn["arguments"].(string)
			if id == "" {
				t.Errorf("strict: tool_calls[%d] has empty/missing id: %#v", i, tc)
			}
			if name == "" {
				t.Errorf("strict: tool_calls[%d] has empty/missing function name: %#v", i, tc)
			}
			if prev, dup := seenIDs[id]; id != "" && dup {
				t.Errorf("strict: id %q appears on both tool_calls[%d] and tool_calls[%d]", id, prev, i)
			}
			if id != "" {
				seenIDs[id] = i
			}
			res.calls = append(res.calls, strictChatCall{id: id, name: name, args: args})
		}
	}
	if res.finish == "tool_calls" && len(res.calls) == 0 {
		t.Errorf("strict: finish_reason=tool_calls but no tool call was emitted")
	}
	if len(res.calls) > 0 && res.finish != "tool_calls" {
		t.Errorf("strict: finish_reason=%q but %d tool call(s) were emitted", res.finish, len(res.calls))
	}
	return res
}

func strictCollapseChatSSE(t *testing.T, sse string) strictChatResult {
	t.Helper()
	out, err := chatCompletionFromSSE(strings.NewReader(sse), "hy4-flash-free")
	if err != nil {
		t.Fatalf("chatCompletionFromSSE: %v", err)
	}
	return strictParseCollapsedChat(t, out)
}

// (a)/(b) Undeliverable calls (never any name, or never any id) are
// dropped whole: no tool_calls in the output and no tool_calls
// finish claim, with content preserved.
func TestStrictChatCollapseUndeliverableDropped(t *testing.T) {
	t.Run("nameless only, upstream finish tool_calls", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"content":"checking "},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"echo hi\"}"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		got := strictCollapseChatSSE(t, sse)
		if len(got.calls) != 0 || got.hasToolset {
			t.Fatalf("calls = %v (tool_calls present=%v), want none (nameless call dropped)", got.calls, got.hasToolset)
		}
		if got.finish != "stop" {
			t.Errorf("finish=%q, want stop", got.finish)
		}
		if got.content != "checking " {
			t.Errorf("content = %q, want preserved %q", got.content, "checking ")
		}
	})

	t.Run("nameless only, no upstream finish", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"content":"checking "},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"arguments":"{}"}}]},"finish_reason":null}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		got := strictCollapseChatSSE(t, sse)
		if len(got.calls) != 0 || got.hasToolset {
			t.Fatalf("calls = %v (tool_calls present=%v), want none (nameless call dropped)", got.calls, got.hasToolset)
		}
		if got.finish != "stop" {
			t.Errorf("finish=%q, want stop (no deliverable call may derive tool_calls)", got.finish)
		}
		if got.content != "checking " {
			t.Errorf("content = %q, want preserved %q", got.content, "checking ")
		}
	})

	t.Run("id-less only", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"content":"hi "},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"shell","arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"echo hi\"}"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		got := strictCollapseChatSSE(t, sse)
		if len(got.calls) != 0 || got.hasToolset {
			t.Fatalf("calls = %v (tool_calls present=%v), want none (id-less call dropped)", got.calls, got.hasToolset)
		}
		if got.finish != "stop" {
			t.Errorf("finish=%q, want stop", got.finish)
		}
		if got.content != "hi " {
			t.Errorf("content = %q, want preserved %q", got.content, "hi ")
		}
	})
}

// (c) The same id arriving on two indexes collapses to exactly one
// emitted call: the first (lowest-index) deliverable instance.
func TestStrictChatCollapseDuplicateID(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":"{\"a\":1}"}},{"index":1,"id":"call_1","type":"function","function":{"name":"edit","arguments":"{\"b\":2}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	got := strictCollapseChatSSE(t, sse)
	if len(got.calls) != 1 {
		t.Fatalf("calls = %v, want exactly one (duplicate id dropped)", got.calls)
	}
	if got.calls[0].id != "call_1" || got.calls[0].name != "shell" || got.calls[0].args != `{"a":1}` {
		t.Errorf("call = %+v, want first instance call_1/shell/{\"a\":1}", got.calls[0])
	}
	if got.finish != "tool_calls" {
		t.Errorf("finish=%q, want tool_calls", got.finish)
	}
}

// (d) Mixed deliverable + undeliverable: only the deliverable call
// is emitted, with finish tool_calls.
func TestStrictChatCollapseMixedDeliverable(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"content":"go "},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_bad","type":"function","function":{"arguments":"{}"}},{"index":1,"id":"call_2","type":"function","function":{"name":"shell","arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"echo hi\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	got := strictCollapseChatSSE(t, sse)
	if len(got.calls) != 1 {
		t.Fatalf("calls = %v, want exactly the deliverable call", got.calls)
	}
	if got.calls[0].id != "call_2" || got.calls[0].name != "shell" || got.calls[0].args != `{"command":"echo hi"}` {
		t.Errorf("call = %+v, want call_2/shell with assembled arguments", got.calls[0])
	}
	if got.finish != "tool_calls" {
		t.Errorf("finish=%q, want tool_calls", got.finish)
	}
	if got.content != "go " {
		t.Errorf("content = %q, want %q", got.content, "go ")
	}
}

// (e) Regression: the normal captured shape (header-ish first
// delta with id+name, then bare argument tails) assembles to
// exactly one well-formed call with finish tool_calls.
func TestStrictChatCollapseNormalCallRegression(t *testing.T) {
	t.Run("upstream finish tool_calls", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"edit","arguments":"{\"a\":"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		got := strictCollapseChatSSE(t, sse)
		if len(got.calls) != 1 {
			t.Fatalf("calls = %v, want exactly one", got.calls)
		}
		if got.calls[0].id != "call_1" || got.calls[0].name != "edit" || got.calls[0].args != `{"a":1}` {
			t.Errorf("call = %+v, want call_1/edit/{\"a\":1}", got.calls[0])
		}
		if got.finish != "tool_calls" {
			t.Errorf("finish=%q, want tool_calls", got.finish)
		}
		if _, ok := got.raw["usage"]; !ok {
			t.Errorf("usage dropped from collapsed body: %s", got.raw)
		}
	})

	t.Run("no upstream finish derives tool_calls", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"edit","arguments":"{\"a\":"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		got := strictCollapseChatSSE(t, sse)
		if len(got.calls) != 1 {
			t.Fatalf("calls = %v, want exactly one", got.calls)
		}
		if got.calls[0].args != `{"a":1}` {
			t.Errorf("args = %q, want {\"a\":1}", got.calls[0].args)
		}
		if got.finish != "tool_calls" {
			t.Errorf("finish=%q, want derived tool_calls", got.finish)
		}
	})
}

// Finish precedence vs length, mirroring the Responses/CLI lanes:
// a deliverable call beats length; a dropped-only turn keeps
// length (it does not collapse to stop).
func TestStrictChatCollapseFinishPrecedence(t *testing.T) {
	t.Run("deliverable beats length", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":"{}"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		got := strictCollapseChatSSE(t, sse)
		if len(got.calls) != 1 {
			t.Fatalf("calls = %v, want exactly one", got.calls)
		}
		if got.finish != "tool_calls" {
			t.Errorf("finish=%q, want tool_calls (deliverable beats length)", got.finish)
		}
	})

	t.Run("dropped-only keeps length", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"content":"part"},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"arguments":"{}"}}]},"finish_reason":null}]}`,
			`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		got := strictCollapseChatSSE(t, sse)
		if len(got.calls) != 0 || got.hasToolset {
			t.Fatalf("calls = %v (tool_calls present=%v), want none", got.calls, got.hasToolset)
		}
		if got.finish != "length" {
			t.Errorf("finish=%q, want length", got.finish)
		}
		if got.content != "part" {
			t.Errorf("content = %q, want %q", got.content, "part")
		}
	})
}

// Dropped undeliverable/duplicate calls are logged once per call
// with index/id/name state and reason (never silently).
func TestStrictChatCollapseDropLoggedOnce(t *testing.T) {
	logged := captureHarnessLog(t)
	sse := strings.Join([]string{
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":"{}"}},{"index":1,"id":"call_2","type":"function","function":{"arguments":"{}"}},{"index":2,"id":"call_1","type":"function","function":{"name":"edit","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	got := strictCollapseChatSSE(t, sse)
	if len(got.calls) != 1 || got.calls[0].id != "call_1" {
		t.Fatalf("calls = %v, want only the first call_1", got.calls)
	}
	out := logged()
	if n := strings.Count(out, "dropping tool call"); n != 2 {
		t.Errorf("drop log lines = %d, want exactly 2 (one per dropped call)\nlog=%s", n, out)
	}
	if !strings.Contains(out, `index=1 id="call_2" name=""`) || !strings.Contains(out, "undeliverable") {
		t.Errorf("log missing undeliverable index=1 state:\n%s", out)
	}
	if !strings.Contains(out, `index=2 id="call_1" name="edit"`) || !strings.Contains(out, "duplicate id") {
		t.Errorf("log missing duplicate index=2 state:\n%s", out)
	}
}

// (f) The production caller path: a non-streaming free-lane
// ChatCompletion collapses the upstream stream through the same
// lane, so its JSON output must satisfy the strict discipline too.
func TestStrictChatCollapseViaProvider(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"hy4-flash-free","api":{"chat-completions":{}}}]}`))
		case "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"created\":1700000000,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"working \"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"created\":1700000000,\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"created\":1700000000,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", server.URL, "", nil)
	prov.SetHarness("SYS", nil)
	req := &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	defer body.Close()
	if isStream {
		t.Fatalf("non-streaming caller must not receive a stream")
	}
	if statusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", statusCode)
	}
	raw, _ := io.ReadAll(body)
	got := strictParseCollapsedChat(t, raw)
	if len(got.calls) != 0 || got.hasToolset {
		t.Fatalf("calls = %v (tool_calls present=%v), want none (nameless call dropped)", got.calls, got.hasToolset)
	}
	if got.finish != "stop" {
		t.Errorf("finish=%q, want stop", got.finish)
	}
	if got.content != "working " {
		t.Errorf("content = %q, want preserved %q", got.content, "working ")
	}
}

// (f) Streaming callers on this lane are pure upstream SSE
// passthrough (no collapse): the raw stream is forwarded
// untouched. This pins that the fix above did not (and must not)
// rewrite the passthrough lane.
func TestStrictChatStreamPassthroughUntouched(t *testing.T) {
	upstream := strings.Join([]string{
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"echo hi\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"big-pickle","api":{"chat-completions":{}}}]}`))
		case "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, upstream)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", server.URL, "", nil)
	prov.SetHarness("SYS", nil)
	req := &providers.ChatRequest{
		Model:    "big-pickle",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:   true,
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	defer body.Close()
	if !isStream || statusCode != http.StatusOK {
		t.Fatalf("status=%d isStream=%v, want 200/true (streaming passthrough)", statusCode, isStream)
	}
	raw, _ := io.ReadAll(body)
	if string(raw) != upstream {
		t.Errorf("streaming passthrough altered upstream SSE:\n got %q\nwant %q", raw, upstream)
	}
}
