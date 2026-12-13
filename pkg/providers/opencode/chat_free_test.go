package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

// TestChatCompletionFromSSEMidStreamError: an upstream SSE error event after
// content must fail the collapse with the upstream detail, not synthesize a
// fake successful completion with finish_reason=stop.
func TestChatCompletionFromSSEMidStreamError(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}`,
		`data: {"error":{"message":"upstream overloaded","type":"server_error","status":503}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	out, err := chatCompletionFromSSE(strings.NewReader(sse), "hy4-flash-free")
	if err == nil {
		t.Fatalf("mid-stream error must return an error, got success body %s", out)
	}
	if len(out) != 0 {
		t.Errorf("error path must not return a completion body, got %s", out)
	}
	var se *sseUpstreamError
	if !errors.As(err, &se) {
		t.Fatalf("error = %T %v, want *sseUpstreamError", err, err)
	}
	if se.Status != 503 {
		t.Errorf("status = %d, want upstream-carried 503", se.Status)
	}
	if !strings.Contains(se.Msg, "upstream overloaded") {
		t.Errorf("msg = %q, want upstream detail", se.Msg)
	}
	if !strings.Contains(string(se.Body), "upstream overloaded") {
		t.Errorf("body = %s, want raw upstream error payload", se.Body)
	}
}

func TestChatCompletionFromSSEMidStreamErrorNoStatus(t *testing.T) {
	cases := []struct {
		name       string
		errLine    string
		wantStatus int // se.Status
		wantMapped int // sseErrorResponse status
	}{
		{"object without status", `data: {"error":{"message":"boom","type":"server_error","code":"server_error"}}`, 0, http.StatusBadGateway},
		{"string error", `data: {"error":"boom-string"}`, 0, http.StatusBadGateway},
		{"type error event", `data: {"type":"error","message":"boom-typed","code":"overloaded"}`, 0, http.StatusBadGateway},
		{"string rate_limit_exceeded code", `data: {"error":{"message":"boom-slow","type":"rate_limit_error","code":"rate_limit_exceeded"}}`, http.StatusTooManyRequests, http.StatusTooManyRequests},
		{"top-level rate_limit_exceeded code", `data: {"type":"error","code":"rate_limit_exceeded","message":"boom-toplevel"}`, http.StatusTooManyRequests, http.StatusTooManyRequests},
		{"free usage limit code", `data: {"error":{"message":"boom-free","code":"FreeUsageLimitError"}}`, http.StatusTooManyRequests, http.StatusTooManyRequests},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sse := "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n" + tc.errLine + "\n\n"
			out, err := chatCompletionFromSSE(strings.NewReader(sse), "hy4-flash-free")
			if err == nil {
				t.Fatalf("expected error, got body %s", out)
			}
			var se *sseUpstreamError
			if !errors.As(err, &se) {
				t.Fatalf("error = %T %v, want *sseUpstreamError", err, err)
			}
			if se.Status != tc.wantStatus {
				t.Errorf("status = %d, want %d", se.Status, tc.wantStatus)
			}
			if !strings.Contains(se.Msg, "boom") {
				t.Errorf("msg = %q, want upstream detail", se.Msg)
			}
			// The mapping the caller applies.
			body, status, ok := sseErrorResponse(err)
			if !ok || status != tc.wantMapped || !strings.Contains(string(body), "boom") {
				t.Errorf("sseErrorResponse = (%s, %d, %v), want upstream detail with %d", body, status, ok, tc.wantMapped)
			}
		})
	}
}

// Numeric statuses keep passing through untouched, even alongside a string
// code that would map elsewhere; unknown string codes stay unmapped.
func TestSSEStatusFromMapStringCodes(t *testing.T) {
	cases := []struct {
		name string
		m    map[string]interface{}
		want int
	}{
		{"numeric status wins over rate_limit code", map[string]interface{}{"error": map[string]interface{}{"status": 503, "code": "rate_limit_exceeded"}}, 503},
		{"numeric code string wins", map[string]interface{}{"code": "429"}, 429},
		{"nested string code", map[string]interface{}{"error": map[string]interface{}{"code": "rate_limit_exceeded"}}, 429},
		{"nested string type", map[string]interface{}{"error": map[string]interface{}{"type": "rate_limit_error"}}, 429},
		{"responses wrapped error", map[string]interface{}{"response": map[string]interface{}{"error": map[string]interface{}{"code": "rate_limit_exceeded"}}}, 0},
		{"unknown string code", map[string]interface{}{"error": map[string]interface{}{"code": "server_error", "type": "server_error"}}, 0},
		{"no code at all", map[string]interface{}{"error": map[string]interface{}{"message": "boom"}}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sseStatusFromMap(tc.m); got != tc.want {
				t.Errorf("sseStatusFromMap = %d, want %d", got, tc.want)
			}
		})
	}

	// response.failed path: status is derived from the nested response map.
	if got := sseStatusFromMap(map[string]interface{}{"error": map[string]interface{}{"code": "rate_limit_exceeded", "message": "slow"}}); got != http.StatusTooManyRequests {
		t.Errorf("nested response error map = %d, want 429", got)
	}
	// Body fallback in sseErrorResponse covers the fully-wrapped Responses
	// event shape (error only visible in the raw body).
	raw := []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"slow down"}}}`)
	_, status, ok := sseErrorResponse(&sseUpstreamError{Body: raw, Msg: "slow down"})
	if !ok || status != http.StatusTooManyRequests {
		t.Errorf("sseErrorResponse(wrapped rate_limit) = (%d, %v), want (429, true)", status, ok)
	}
}

// TestFreeChatMidStreamErrorPropagates: through ChatCompletion, a non-streaming
// caller receives the upstream error status/body (or 502 with the detail),
// never a synthesized stop completion.
func TestFreeChatMidStreamErrorPropagates(t *testing.T) {
	cases := []struct {
		name       string
		errorEvent string
		wantStatus int
		wantMsg    string
	}{
		{
			name:       "status carried",
			errorEvent: `{"error":{"message":"slow down","type":"rate_limit_error","status":429}}`,
			wantStatus: http.StatusTooManyRequests,
			wantMsg:    "slow down",
		},
		{
			name:       "no status defaults to 502",
			errorEvent: `{"error":{"message":"model exploded","type":"server_error","code":"server_error"}}`,
			wantStatus: http.StatusBadGateway,
			wantMsg:    "model exploded",
		},
		{
			name:       "string rate_limit_exceeded code maps to 429",
			errorEvent: `{"error":{"message":"slow down now","type":"rate_limit_error","code":"rate_limit_exceeded"}}`,
			wantStatus: http.StatusTooManyRequests,
			wantMsg:    "slow down now",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/models":
					w.Header().Set("Content-Type", "application/json")
					w.Write([]byte(`{"data":[{"id":"hy4-flash-free","api":{"chat-completions":{}}}]}`))
				case "/chat/completions":
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					fmt.Fprintf(w, "data: %s\n\n", `{"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}`)
					fmt.Fprintf(w, "data: %s\n\n", tc.errorEvent)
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
				t.Fatalf("upstream SSE error must pass through as status/body, got err %v", err)
			}
			defer body.Close()
			if isStream {
				t.Fatalf("non-streaming caller must not receive a stream")
			}
			if statusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", statusCode, tc.wantStatus)
			}
			raw, _ := io.ReadAll(body)
			if !strings.Contains(string(raw), tc.wantMsg) {
				t.Errorf("body = %s, want upstream detail %q", raw, tc.wantMsg)
			}
			if strings.Contains(string(raw), `"finish_reason":"stop"`) || strings.Contains(string(raw), `"object":"chat.completion"`) {
				t.Errorf("body = %s, must not be a fake successful completion", raw)
			}
			var errBody map[string]interface{}
			if json.Unmarshal(raw, &errBody) != nil || errBody["error"] == nil {
				t.Errorf("body = %s, want upstream error JSON", raw)
			}
		})
	}
}

// TestFreeChatStreamMidStreamErrorPassesThrough locks the unchanged streaming
// behavior: the raw upstream SSE (including the error event) is forwarded.
func TestFreeChatStreamMidStreamErrorPassesThrough(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"big-pickle","api":{"chat-completions":{}}}]}`))
		case "/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"boom-stream\"}}\n\n")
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
		Model:    "big-pickle",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:   true,
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion error: %v", err)
	}
	defer body.Close()
	if statusCode != http.StatusOK || !isStream {
		t.Fatalf("status=%d isStream=%v, want 200/true (streaming passthrough unchanged)", statusCode, isStream)
	}
	raw, _ := io.ReadAll(body)
	if !strings.Contains(string(raw), "boom-stream") {
		t.Errorf("streaming caller must receive the raw upstream stream incl. error event, got %q", raw)
	}
}

// TestChatCompletionFromSSEMultiToolCalls: interleaved fragments for two tool
// calls collapse into one completion carrying both calls, ordered by index,
// with each call's arguments fully assembled.
func TestChatCompletionFromSSEMultiToolCalls(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"edit","arguments":"{\"a\":"}},{"index":1,"id":"call_2","type":"function","function":{"name":"write","arguments":"{\"b\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}},{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	out, err := chatCompletionFromSSE(strings.NewReader(sse), "hy4-flash-free")
	if err != nil {
		t.Fatalf("chatCompletionFromSSE: %v", err)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	ch := got["choices"].([]interface{})[0].(map[string]interface{})
	if ch["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason = %v, want tool_calls", ch["finish_reason"])
	}
	msg := ch["message"].(map[string]interface{})
	tcs, ok := msg["tool_calls"].([]interface{})
	if !ok || len(tcs) != 2 {
		t.Fatalf("tool_calls = %#v, want two calls", msg["tool_calls"])
	}
	want := []struct {
		id, name, args string
	}{
		{"call_1", "edit", `{"a":1}`},
		{"call_2", "write", `{"b":2}`},
	}
	for i, w := range want {
		tc := tcs[i].(map[string]interface{})
		fn := tc["function"].(map[string]interface{})
		if tc["id"] != w.id || fn["name"] != w.name || fn["arguments"] != w.args {
			t.Errorf("tool_calls[%d] = %#v, want id=%s name=%s arguments=%s", i, tc, w.id, w.name, w.args)
		}
	}
}

// TestToChatToolsPreservesStrict: converting flat harness tools to chat form
// must carry "strict" (including explicit false) into the nested function.
func TestToChatToolsPreservesStrict(t *testing.T) {
	tools := []interface{}{
		map[string]interface{}{
			"type": "function", "name": "edit", "description": "d",
			"parameters": map[string]interface{}{"type": "object"},
			"strict":     false,
		},
		map[string]interface{}{"type": "function", "name": "shell", "strict": true},
		map[string]interface{}{"type": "function", "name": "plain"},
	}
	out := toChatTools(tools)
	if len(out) != 3 {
		t.Fatalf("tools len = %d, want 3", len(out))
	}
	fnOf := func(i int) map[string]interface{} {
		t.Helper()
		tm, ok := out[i].(map[string]interface{})
		if !ok {
			t.Fatalf("tool %d = %T, want map", i, out[i])
		}
		fn, _ := tm["function"].(map[string]interface{})
		return fn
	}
	if v, ok := fnOf(0)["strict"]; !ok || v != false {
		t.Errorf("strict:false must be preserved, got %#v (present=%v)", fnOf(0)["strict"], ok)
	}
	if v, ok := fnOf(1)["strict"]; !ok || v != true {
		t.Errorf("strict:true must be preserved, got %#v (present=%v)", fnOf(1)["strict"], ok)
	}
	if _, ok := fnOf(2)["strict"]; ok {
		t.Errorf("absent strict must stay absent, got %#v", fnOf(2))
	}
	if fnOf(0)["name"] != "edit" || fnOf(0)["description"] != "d" || fnOf(0)["parameters"] == nil {
		t.Errorf("standard fields lost: %#v", fnOf(0))
	}

	// Already chat-form definitions pass through untouched (strict included).
	chatForm := []interface{}{
		map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "x", "strict": false}},
	}
	got := toChatTools(chatForm)
	fn := got[0].(map[string]interface{})["function"].(map[string]interface{})
	if v, ok := fn["strict"]; !ok || v != false {
		t.Errorf("chat-form passthrough lost strict: %#v", fn)
	}
}

// TestResponsesTextFromSSEFailed: response.failed (and generic error events)
// must propagate as errors instead of partial text treated as a stop
// completion; completed/incomplete remain successful collapses.
func TestResponsesTextFromSSEFailed(t *testing.T) {
	t.Run("response.failed propagates", func(t *testing.T) {
		sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hel\"}\n\n" +
			"data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"model exploded\"}}}\n\n"
		text, finish, _, err := responsesTextFromSSE(strings.NewReader(sse))
		if err == nil {
			t.Fatalf("response.failed must return an error, got text %q", text)
		}
		if finish != "" {
			t.Errorf("finish = %q, want empty on error path", finish)
		}
		var se *sseUpstreamError
		if !errors.As(err, &se) {
			t.Fatalf("error = %T %v, want *sseUpstreamError", err, err)
		}
		if !strings.Contains(se.Msg, "model exploded") {
			t.Errorf("msg = %q, want upstream detail", se.Msg)
		}
		if _, status, ok := sseErrorResponse(err); !ok || status != http.StatusBadGateway {
			t.Errorf("want 502 mapping for status-less Responses error, got status=%d ok=%v", status, ok)
		}
	})

	t.Run("generic error event propagates", func(t *testing.T) {
		sse := "data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"slow down\",\"param\":null}\n\n"
		_, _, _, err := responsesTextFromSSE(strings.NewReader(sse))
		if err == nil {
			t.Fatal("error event must return an error")
		}
		if _, status, ok := sseErrorResponse(err); !ok || status != http.StatusTooManyRequests {
			t.Errorf("rate_limit_exceeded must map to 429 (router retry/cooldown semantics), got status=%d ok=%v", status, ok)
		}
	})

	t.Run("completed still returns text", func(t *testing.T) {
		sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello\"}\n\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"
		text, finish, _, err := responsesTextFromSSE(strings.NewReader(sse))
		if err != nil || text != "Hello" || finish != "stop" {
			t.Errorf("text=%q finish=%q err=%v, want Hello/stop/nil", text, finish, err)
		}
	})

	t.Run("incomplete still returns partial text", func(t *testing.T) {
		// Incomplete (e.g. max_output_tokens truncation) carries usable
		// partial text; the streaming translator likewise terminates it
		// normally (length/stop), so it is not treated as an upstream error.
		// The non-streaming finish_reason must align with the streaming
		// translator: length for token truncation, not hardcoded stop.
		sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"part\"}\n\n" +
			"data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"
		text, finish, _, err := responsesTextFromSSE(strings.NewReader(sse))
		if err != nil || text != "part" || finish != "length" {
			t.Errorf("text=%q finish=%q err=%v, want part/length/nil", text, finish, err)
		}
	})

	t.Run("incomplete non-token reason finishes stop", func(t *testing.T) {
		sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"part\"}\n\n" +
			"data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"content_filter\"}}}\n\n"
		text, finish, _, err := responsesTextFromSSE(strings.NewReader(sse))
		if err != nil || text != "part" || finish != "stop" {
			t.Errorf("text=%q finish=%q err=%v, want part/stop/nil", text, finish, err)
		}
	})

	t.Run("incomplete after tool call finishes tool_calls", func(t *testing.T) {
		sse := "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{}\",\"item_id\":\"fc_1\",\"name\":\"shell\"}\n\n" +
			"data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"
		_, finish, _, err := responsesTextFromSSE(strings.NewReader(sse))
		if err != nil || finish != "tool_calls" {
			t.Errorf("finish=%q err=%v, want tool_calls/nil (streaming parity)", finish, err)
		}
	})
}
