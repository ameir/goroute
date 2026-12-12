package opencode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

// capturedResponsesToolCallSSE holds the tool-call frames of a real
// opencode/muse-ember-1.1-free Responses turn, verbatim captures from the
// running local service (service 2.4.6) taken live on 2026-12-12 through a
// throwaway local goroute instance against the real service. The response.
// created / repeated tools arrays are omitted; the frames below are
// byte-for-byte as captured.
//
// Pre-fix, this turn reached downstream clients as three tool_calls chunks
// for ONE call — (a) header {id:"call_01a26ad7a9ee7656a2d2c20baac97775",
// type:"function", index:0, function:{name:"shell", arguments:""}}, (b)
// delta {index:0, function:{arguments:"{\"command\":\"echo x2\"}"}}, then
// (c) the same call again in full form {id:"call_...", type:"function",
// index:0, function:{name:"shell", arguments:"{\"command\":\"echo x2\"}"}}
// — so concatenated arguments were {"command":"echo x2"}{"command":"echo x2"}
// (invalid JSON). The tests below pin the exactly-once behaviour.
const capturedResponsesToolCallSSE = `event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":10,"output_index":2,"item":{"id":"fc_01a26ad7a9ee7656a2d2c20baac97775","type":"function_call","status":"in_progress","name":"shell","call_id":"call_01a26ad7a9ee7656a2d2c20baac97775","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","sequence_number":11,"output_index":2,"item_id":"fc_01a26ad7a9ee7656a2d2c20baac97775","delta":"{\"command\":\"echo x2\"}"}

event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","sequence_number":12,"output_index":2,"item_id":"fc_01a26ad7a9ee7656a2d2c20baac97775","arguments":"{\"command\":\"echo x2\"}","name":"shell"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":13,"output_index":2,"item":{"id":"fc_01a26ad7a9ee7656a2d2c20baac97775","type":"function_call","status":"completed","name":"shell","call_id":"call_01a26ad7a9ee7656a2d2c20baac97775","arguments":"{\"command\":\"echo x2\"}"}}

event: response.completed
data: {"type":"response.completed","sequence_number":14,"response":{"id":"resp_6b1d6650d61bd8390c3b4617","object":"response","created_at":1797088848,"completed_at":1797088848,"status":"completed","parallel_tool_calls":true,"model":"muse-ember-1.1-free","error":null,"incomplete_details":null,"output":[{"id":"fc_01a26ad7a9ee7656a2d2c20baac97775","type":"function_call","status":"completed","name":"shell","call_id":"call_01a26ad7a9ee7656a2d2c20baac97775","arguments":"{\"command\":\"echo x2\"}"}]}}

`

const capturedCallID = "call_01a26ad7a9ee7656a2d2c20baac97775"

// streamedToolCalls is the per-index view of a translated chat-completions
// stream: concatenated arguments, the (stable) id/name seen for the index,
// and the terminal finish_reason.
type streamedToolCalls struct {
	argsByIndex  map[int]string
	idByIndex    map[int]string
	nameByIndex  map[int]string
	finishReason string
	sawDone      bool
}

func collectTranslatedStream(t *testing.T, sse string) streamedToolCalls {
	t.Helper()
	out := streamedToolCalls{
		argsByIndex: make(map[int]string),
		idByIndex:   make(map[int]string),
		nameByIndex: make(map[int]string),
	}
	body := translateResponsesStream(io.NopCloser(strings.NewReader(sse)), "muse-ember-1.1-free")
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read translated stream: %v", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			out.sawDone = true
			continue
		}
		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("translated chunk is not JSON: %v\n%s", err, data)
		}
		choices, _ := chunk["choices"].([]interface{})
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]interface{})
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			out.finishReason = fr
		}
		delta, _ := choice["delta"].(map[string]interface{})
		tcs, _ := delta["tool_calls"].([]interface{})
		for _, rawTC := range tcs {
			tc, _ := rawTC.(map[string]interface{})
			idxF, _ := tc["index"].(float64)
			idx := int(idxF)
			if id, ok := tc["id"].(string); ok && id != "" {
				if prev, seen := out.idByIndex[idx]; seen && prev != id {
					t.Errorf("tool index %d id changed mid-stream: %q -> %q", idx, prev, id)
				}
				out.idByIndex[idx] = id
			}
			fn, _ := tc["function"].(map[string]interface{})
			if name, ok := fn["name"].(string); ok && name != "" {
				out.nameByIndex[idx] = name
			}
			if args, ok := fn["arguments"].(string); ok {
				out.argsByIndex[idx] += args
			}
		}
	}
	return out
}

func decodeArgs(t *testing.T, args string) map[string]interface{} {
	t.Helper()
	var got map[string]interface{}
	if err := json.Unmarshal([]byte(args), &got); err != nil {
		t.Fatalf("arguments %q are not one valid JSON object: %v", args, err)
	}
	return got
}

// Test 1: the captured real frames translate to exactly one valid JSON
// arguments object (catches the {..}{..} duplication).
func TestTranslateResponsesStreamCapturedToolCall(t *testing.T) {
	got := collectTranslatedStream(t, capturedResponsesToolCallSSE)

	if len(got.argsByIndex) != 1 {
		t.Fatalf("tool indexes = %v, want exactly index 0", got.argsByIndex)
	}
	args := got.argsByIndex[0]
	if args != `{"command":"echo x2"}` {
		t.Errorf("concatenated arguments = %q, want exactly one emission %q", args, `{"command":"echo x2"}`)
	}
	if decoded := decodeArgs(t, args); !reflect.DeepEqual(decoded, map[string]interface{}{"command": "echo x2"}) {
		t.Errorf("decoded arguments = %#v, want map[command:echo x2]", decoded)
	}
	if got.idByIndex[0] != capturedCallID {
		t.Errorf("id = %q, want %q", got.idByIndex[0], capturedCallID)
	}
	if got.nameByIndex[0] != "shell" {
		t.Errorf("name = %q, want shell", got.nameByIndex[0])
	}
	if got.finishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", got.finishReason)
	}
	if !got.sawDone {
		t.Error("stream must terminate with [DONE]")
	}
}

// Test 2: two interleaved calls (fragments arriving alternately, done
// snapshots repeating them — one in a spaced textual form) each assemble to
// one valid JSON object at the right index with a stable id.
func TestTranslateResponsesStreamInterleavedToolCalls(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","name":"shell","call_id":"call_1","arguments":""}}`,
		`data: {"type":"response.output_item.added","sequence_number":1,"output_index":1,"item":{"id":"fc_2","type":"function_call","status":"in_progress","name":"read","call_id":"call_2","arguments":""}}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_1","delta":"{\"command\":"}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":3,"output_index":1,"item_id":"fc_2","delta":"{\"path\":"}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":4,"output_index":0,"item_id":"fc_1","delta":"\"echo y\"}"}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":5,"output_index":1,"item_id":"fc_2","delta":"\"/tmp/x\"}"}`,
		`data: {"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","name":"shell","call_id":"call_1","arguments":"{\"command\":\"echo y\"}"}}`,
		`data: {"type":"response.output_item.done","sequence_number":7,"output_index":1,"item":{"id":"fc_2","type":"function_call","status":"completed","name":"read","call_id":"call_2","arguments":"{\"path\": \"/tmp/x\"}"}}`,
		`data: {"type":"response.completed","sequence_number":8,"response":{"id":"resp_2","status":"completed","model":"muse-ember-1.1-free"}}`,
	}, "\n\n") + "\n\n"

	got := collectTranslatedStream(t, sse)
	if len(got.argsByIndex) != 2 {
		t.Fatalf("tool indexes = %v, want exactly 0 and 1", got.argsByIndex)
	}
	if decoded := decodeArgs(t, got.argsByIndex[0]); !reflect.DeepEqual(decoded, map[string]interface{}{"command": "echo y"}) {
		t.Errorf("index 0 arguments = %#v, want command echo y", decoded)
	}
	if decoded := decodeArgs(t, got.argsByIndex[1]); !reflect.DeepEqual(decoded, map[string]interface{}{"path": "/tmp/x"}) {
		t.Errorf("index 1 arguments = %#v, want path /tmp/x", decoded)
	}
	if got.idByIndex[0] != "call_1" || got.nameByIndex[0] != "shell" {
		t.Errorf("index 0 = id %q name %q, want call_1/shell", got.idByIndex[0], got.nameByIndex[0])
	}
	if got.idByIndex[1] != "call_2" || got.nameByIndex[1] != "read" {
		t.Errorf("index 1 = id %q name %q, want call_2/read", got.idByIndex[1], got.nameByIndex[1])
	}
	if got.finishReason != "tool_calls" || !got.sawDone {
		t.Errorf("finish=%q done=%v, want tool_calls/true", got.finishReason, got.sawDone)
	}
}

// Test 3: the non-streaming collector returns the assembled tool call over
// the same captured frames (catches the dropped-calls bug).
func TestResponsesTextFromSSECapturedToolCall(t *testing.T) {
	text, finish, toolCalls, err := responsesTextFromSSE(strings.NewReader(capturedResponsesToolCallSSE))
	if err != nil {
		t.Fatalf("responsesTextFromSSE: %v", err)
	}
	if finish != "tool_calls" {
		t.Errorf("finish = %q, want tool_calls", finish)
	}
	if len(toolCalls) != 1 {
		t.Fatalf("toolCalls = %#v, want exactly one call", toolCalls)
	}
	tc := toolCalls[0]
	if tc["id"] != capturedCallID {
		t.Errorf("id = %v, want %q", tc["id"], capturedCallID)
	}
	if tc["type"] != "function" {
		t.Errorf("type = %v, want function", tc["type"])
	}
	fn, _ := tc["function"].(map[string]interface{})
	if fn["name"] != "shell" {
		t.Errorf("function.name = %v, want shell", fn["name"])
	}
	args, _ := fn["arguments"].(string)
	if decoded := decodeArgs(t, args); !reflect.DeepEqual(decoded, map[string]interface{}{"command": "echo x2"}) {
		t.Errorf("arguments = %q, want decoding to command echo x2", args)
	}
	_ = text
}

// Test 4: the non-streaming collapse end-to-end carries message.tool_calls
// alongside finish_reason=tool_calls, and a plain text turn carries no
// tool_calls key at all.
func TestResponsesNonStreamingCollapseToolCallsEndToEnd(t *testing.T) {
	call := func(t *testing.T, sse string) map[string]interface{} {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/models":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"data":[{"id":"muse-ember-1.1-free","api":{"responses":{}}}]}`))
			case "/responses":
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, sse)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		t.Setenv("HOME", t.TempDir())

		prov := NewProvider("opencode", server.URL, "test-secret", nil)
		body, isStream, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
			Model:    "muse-ember-1.1-free",
			Messages: []providers.ChatMessage{{Role: "user", Content: "Use the shell tool to run: echo x2"}},
			Tools: []interface{}{map[string]interface{}{"type": "function", "function": map[string]interface{}{
				"name":       "shell",
				"parameters": map[string]interface{}{"type": "object"},
			}}},
		})
		if err != nil {
			t.Fatalf("ChatCompletion: %v", err)
		}
		defer body.Close()
		if status != http.StatusOK || isStream {
			t.Fatalf("status=%d isStream=%v, want 200/false", status, isStream)
		}
		raw, _ := io.ReadAll(body)
		var out map[string]interface{}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("collapsed body not JSON: %v\n%s", err, raw)
		}
		return out
	}
	choiceOf := func(t *testing.T, out map[string]interface{}) map[string]interface{} {
		t.Helper()
		choices, _ := out["choices"].([]interface{})
		if len(choices) != 1 {
			t.Fatalf("choices = %#v, want one", out["choices"])
		}
		return choices[0].(map[string]interface{})
	}

	t.Run("tool turn carries tool_calls", func(t *testing.T) {
		ch := choiceOf(t, call(t, capturedResponsesToolCallSSE))
		if ch["finish_reason"] != "tool_calls" {
			t.Errorf("finish_reason = %v, want tool_calls", ch["finish_reason"])
		}
		msg, _ := ch["message"].(map[string]interface{})
		tcs, ok := msg["tool_calls"].([]interface{})
		if !ok || len(tcs) != 1 {
			t.Fatalf("message.tool_calls = %#v, want exactly one call", msg["tool_calls"])
		}
		tc, _ := tcs[0].(map[string]interface{})
		fn, _ := tc["function"].(map[string]interface{})
		if tc["id"] != capturedCallID || fn["name"] != "shell" {
			t.Errorf("tool_call = %#v, want id %q name shell", tc, capturedCallID)
		}
		args, _ := fn["arguments"].(string)
		if decoded := decodeArgs(t, args); !reflect.DeepEqual(decoded, map[string]interface{}{"command": "echo x2"}) {
			t.Errorf("arguments = %q, want decoding to command echo x2", args)
		}
	})

	t.Run("plain text turn has no tool_calls key", func(t *testing.T) {
		sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello\"}\n\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"model\":\"muse-ember-1.1-free\"}}\n\n"
		ch := choiceOf(t, call(t, sse))
		if ch["finish_reason"] != "stop" {
			t.Errorf("finish_reason = %v, want stop", ch["finish_reason"])
		}
		msg, _ := ch["message"].(map[string]interface{})
		if msg["content"] != "Hello" {
			t.Errorf("content = %v, want Hello", msg["content"])
		}
		if _, present := msg["tool_calls"]; present {
			t.Errorf("plain text message must not carry tool_calls, got %#v", msg["tool_calls"])
		}
	})
}

// Test 5: the semantic-equality guard, exercised directly and through the
// stream — the same arguments in a different textual form are one emission.
func TestResponsesSemanticEqualityGuard(t *testing.T) {
	if !sameJSONArgs(`{"command":"x"}`, `{"command": "x"}`) {
		t.Error("sameJSONArgs must treat spaced and compact forms as the same arguments")
	}
	if sameJSONArgs(`{"command":"x"}`, `{"command":"y"}`) {
		t.Error("sameJSONArgs must distinguish different arguments")
	}
	if sameJSONArgs(`{"command":"x"}`, `{"command":`) {
		t.Error("sameJSONArgs must be false when either side does not parse")
	}

	sse := strings.Join([]string{
		`data: {"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","name":"shell","call_id":"call_1","arguments":""}}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":1,"output_index":0,"item_id":"fc_1","delta":"{\"command\":\"x\"}"}`,
		// Same arguments again as a spaced delta…
		`data: {"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_1","delta":"{\"command\": \"x\"}"}`,
		// …and again as the spaced full-form snapshot at done.
		`data: {"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","name":"shell","call_id":"call_1","arguments":"{\"command\": \"x\"}"}}`,
		`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_5","status":"completed","model":"muse-ember-1.1-free"}}`,
	}, "\n\n") + "\n\n"

	got := collectTranslatedStream(t, sse)
	if args := got.argsByIndex[0]; args != `{"command":"x"}` {
		t.Errorf("concatenated arguments = %q, want single emission %q", args, `{"command":"x"}`)
	}
	if decoded := decodeArgs(t, got.argsByIndex[0]); !reflect.DeepEqual(decoded, map[string]interface{}{"command": "x"}) {
		t.Errorf("decoded arguments = %#v, want command x", decoded)
	}

	// The non-streaming collector likewise assembles one call whose
	// arguments are the single JSON object, not a repetition.
	_, finish, toolCalls, err := responsesTextFromSSE(strings.NewReader(sse))
	if err != nil || finish != "tool_calls" || len(toolCalls) != 1 {
		t.Fatalf("finish=%q toolCalls=%#v err=%v, want tool_calls/one/nil", finish, toolCalls, err)
	}
	fn, _ := toolCalls[0]["function"].(map[string]interface{})
	args, _ := fn["arguments"].(string)
	if decoded := decodeArgs(t, args); !reflect.DeepEqual(decoded, map[string]interface{}{"command": "x"}) {
		t.Errorf("assembled arguments = %q, want decoding to command x", args)
	}
}
