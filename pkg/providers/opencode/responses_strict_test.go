package opencode

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// strictToolAssembler mirrors a strict OpenAI client (OpenCode
// 2.4.6 tool-stream): the FIRST fragment for an index CREATES the
// call and must carry a non-empty id and function name; a bare
// arguments tail is legal only after that header. It fails on any
// of: a fragment for an index before its header, a header with
// empty id or name, a tail for an index that never got a valid
// header, one id on two indexes, or a changed id/name mid-stream.
// Unlike collectTranslatedStream (last-non-empty id/name per index
// wins), nothing here is forgiven.
type strictRespCall struct {
	id   string
	name string
	args string
}

type strictRespAssembler struct {
	t       *testing.T
	calls   map[int]*strictRespCall
	idIndex map[string]int
	finish  string
	sawDone bool
	content string
}

func strictCollectStream(t *testing.T, sse string) *strictRespAssembler {
	t.Helper()
	a := &strictRespAssembler{
		t:       t,
		calls:   make(map[int]*strictRespCall),
		idIndex: make(map[string]int),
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
			a.sawDone = true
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
			a.finish = fr
		}
		delta, _ := choice["delta"].(map[string]interface{})
		if v, ok := delta["content"].(string); ok {
			a.content += v
		}
		tcs, _ := delta["tool_calls"].([]interface{})
		for _, rawTC := range tcs {
			tc, _ := rawTC.(map[string]interface{})
			a.add(tc)
		}
	}
	for idx, call := range a.calls {
		if call.id == "" || call.name == "" {
			t.Errorf("strict: index %d never got a valid header (id=%q name=%q)", idx, call.id, call.name)
		}
	}
	if a.finish == "tool_calls" && len(a.calls) == 0 {
		t.Errorf("strict: finish_reason=tool_calls but no tool call was emitted")
	}
	if a.finish != "" && a.finish != "tool_calls" && a.finish != "error" && len(a.calls) > 0 {
		t.Errorf("strict: finish_reason=%q but %d tool call(s) were emitted", a.finish, len(a.calls))
	}
	return a
}

func (a *strictRespAssembler) add(tc map[string]interface{}) {
	idxVal, present := tc["index"]
	if !present {
		a.t.Errorf("strict: tool_calls fragment missing index: %#v", tc)
		return
	}
	idxF, ok := idxVal.(float64)
	if !ok {
		a.t.Errorf("strict: tool_calls fragment has non-numeric index %T: %#v", idxVal, tc)
		return
	}
	idx := int(idxF)
	fn, _ := tc["function"].(map[string]interface{})
	call, exists := a.calls[idx]
	if !exists {
		id, _ := tc["id"].(string)
		name, _ := fn["name"].(string)
		if id == "" {
			a.t.Errorf("strict: first fragment for index %d has empty/missing id: %#v", idx, tc)
		}
		if name == "" {
			a.t.Errorf("strict: first fragment for index %d has empty/missing name: %#v", idx, tc)
		}
		if prev, seen := a.idIndex[id]; id != "" && seen {
			a.t.Errorf("strict: id %q appears on both index %d and index %d", id, prev, idx)
		}
		if id != "" {
			a.idIndex[id] = idx
		}
		call = &strictRespCall{id: id, name: name}
		a.calls[idx] = call
	} else {
		// A second header-shaped fragment (id + function name)
		// on an existing index is a re-creation, not a tail —
		// the duplicated-arguments corruption shape. Flag it
		// even when id/name happen to agree.
		if _, hasID := tc["id"]; hasID {
			if name, _ := fn["name"].(string); name != "" {
				a.t.Errorf("strict: second header for index %d: %#v", idx, tc)
			}
		}
		if id, present := tc["id"].(string); present && id != "" && id != call.id {
			a.t.Errorf("strict: index %d id changed mid-stream: %q -> %q", idx, call.id, id)
		}
		if name, _ := fn["name"].(string); name != "" && name != call.name {
			a.t.Errorf("strict: index %d name changed mid-stream: %q -> %q", idx, call.name, name)
		}
	}
	if args, ok := fn["arguments"].(string); ok {
		call.args += args
	}
}

// (c) response.function_call_arguments.delta arriving BEFORE any
// output_item.added: the fragments are held until the added frame
// supplies id+name, then the header precedes the (held) tail. No
// headerless fragment may appear downstream.
func TestStrictResponsesDeltaBeforeAddedHeaderPrecedesTail(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"response.function_call_arguments.delta","sequence_number":0,"output_index":0,"item_id":"fc_1","delta":"{\"command\":"}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":1,"output_index":0,"item_id":"fc_1","delta":"\"echo hi\"}"}`,
		`data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","name":"shell","call_id":"call_1","arguments":""}}`,
		`data: {"type":"response.function_call_arguments.done","sequence_number":3,"output_index":0,"item_id":"fc_1","arguments":"{\"command\":\"echo hi\"}","name":"shell"}`,
		`data: {"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","name":"shell","call_id":"call_1","arguments":"{\"command\":\"echo hi\"}"}}`,
		`data: {"type":"response.completed","sequence_number":5,"response":{"id":"resp_1","status":"completed","model":"muse-ember-1.1-free"}}`,
	}, "\n\n") + "\n\n"

	got := strictCollectStream(t, sse)
	if len(got.calls) != 1 {
		t.Fatalf("strict calls = %v, want exactly index 0", got.calls)
	}
	call := got.calls[0]
	if call.id != "call_1" || call.name != "shell" {
		t.Errorf("id/name = %q/%q, want call_1/shell", call.id, call.name)
	}
	if decoded := decodeArgs(t, call.args); len(decoded) != 1 || decoded["command"] != "echo hi" {
		t.Errorf("decoded arguments = %#v (raw %q), want command echo hi exactly once", decoded, call.args)
	}
	if got.finish != "tool_calls" || !got.sawDone {
		t.Errorf("finish=%q done=%v, want tool_calls/true", got.finish, got.sawDone)
	}
}

// A first delta that itself carries id+name (some backends): the
// downstream header must still precede its tail.
func TestStrictResponsesDeltaWithIdentityEmitsHeaderFirst(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"response.function_call_arguments.delta","sequence_number":0,"output_index":0,"item_id":"fc_1","call_id":"call_1","name":"shell","delta":"{\"command\":\"echo hi\"}"}`,
		`data: {"type":"response.completed","sequence_number":1,"response":{"id":"resp_2","status":"completed"}}`,
	}, "\n\n") + "\n\n"

	got := strictCollectStream(t, sse)
	if len(got.calls) != 1 {
		t.Fatalf("strict calls = %v, want exactly index 0", got.calls)
	}
	call := got.calls[0]
	if call.id != "call_1" || call.name != "shell" {
		t.Errorf("id/name = %q/%q, want call_1/shell", call.id, call.name)
	}
	if decoded := decodeArgs(t, call.args); decoded["command"] != "echo hi" {
		t.Errorf("decoded arguments = %#v, want echo hi", decoded)
	}
	if got.finish != "tool_calls" {
		t.Errorf("finish=%q, want tool_calls", got.finish)
	}
}

// Undeliverable calls (empty name, or empty id) are dropped whole:
// no header, no tail, and no tool_calls finish claim.
func TestStrictResponsesUndeliverableCallsDropped(t *testing.T) {
	t.Run("no name ever", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","arguments":""}}`,
			`data: {"type":"response.function_call_arguments.delta","sequence_number":1,"output_index":0,"item_id":"fc_1","delta":"{\"command\":\"echo hi\"}"}`,
			`data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","arguments":"{\"command\":\"echo hi\"}"}}`,
			`data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_3","status":"completed"}}`,
		}, "\n\n") + "\n\n"

		got := strictCollectStream(t, sse)
		if len(got.calls) != 0 {
			t.Fatalf("strict calls = %v, want none (nameless call dropped)", got.calls)
		}
		if got.finish != "stop" {
			t.Errorf("finish=%q, want stop", got.finish)
		}
		if !got.sawDone {
			t.Error("stream must terminate with [DONE]")
		}
	})

	t.Run("no id ever", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"type":"function_call","status":"in_progress","name":"shell","arguments":""}}`,
			`data: {"type":"response.function_call_arguments.delta","sequence_number":1,"output_index":0,"delta":"{}"}`,
			`data: {"type":"response.function_call_arguments.done","sequence_number":2,"output_index":0,"arguments":"{}","name":"shell"}`,
			`data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_4","status":"completed"}}`,
		}, "\n\n") + "\n\n"

		got := strictCollectStream(t, sse)
		if len(got.calls) != 0 {
			t.Fatalf("strict calls = %v, want none (id-less call dropped)", got.calls)
		}
		if got.finish != "stop" {
			t.Errorf("finish=%q, want stop", got.finish)
		}
	})
}

// Split identity (Responses collector already dual-registers item
// and call ids): frames alternating item_id-only and call_id-only
// for one call stay on ONE index with the id appearing once.
func TestStrictResponsesSplitIdentityOneIndex(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","name":"shell","call_id":"call_1","arguments":""}}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":1,"output_index":0,"call_id":"call_1","delta":"{\"command\":"}`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_1","delta":"\"echo hi\"}"}`,
		`data: {"type":"response.function_call_arguments.done","sequence_number":3,"output_index":0,"call_id":"call_1","arguments":"{\"command\":\"echo hi\"}","name":"shell"}`,
		`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_5","status":"completed"}}`,
	}, "\n\n") + "\n\n"

	got := strictCollectStream(t, sse)
	if len(got.calls) != 1 {
		t.Fatalf("strict calls = %v, want exactly index 0", got.calls)
	}
	call := got.calls[0]
	if call.id != "call_1" || call.name != "shell" {
		t.Errorf("id/name = %q/%q, want call_1/shell", call.id, call.name)
	}
	if decoded := decodeArgs(t, call.args); decoded["command"] != "echo hi" {
		t.Errorf("decoded arguments = %#v (raw %q), want echo hi exactly once", decoded, call.args)
	}
}

// (e) Regression: the captured real two-fragment call still
// reassembles under the strict rules to exactly one well-formed
// call with finish_reason tool_calls.
func TestStrictResponsesCapturedCallRegression(t *testing.T) {
	got := strictCollectStream(t, capturedResponsesToolCallSSE)
	if len(got.calls) != 1 {
		t.Fatalf("strict calls = %v, want exactly index 0", got.calls)
	}
	call := got.calls[0]
	if call.id != capturedCallID || call.name != "shell" {
		t.Errorf("id/name = %q/%q, want %q/shell", call.id, call.name, capturedCallID)
	}
	if call.args != `{"command":"echo x2"}` {
		t.Errorf("args = %q, want exactly one emission", call.args)
	}
	if got.finish != "tool_calls" || !got.sawDone {
		t.Errorf("finish=%q done=%v, want tool_calls/true", got.finish, got.sawDone)
	}
}
