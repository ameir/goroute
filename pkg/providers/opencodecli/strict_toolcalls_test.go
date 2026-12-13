package opencodecli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// strictToolAssembler reassembles streamed tool_calls fragments the
// way a strict OpenAI client (OpenCode 2.4.6 tool-stream) does: the
// FIRST fragment for an index CREATES the call and must carry a
// non-empty id and function name; a bare arguments tail is legal
// only for an index whose header already arrived. It fails the test
// on any of: a fragment for an index before its header, a header
// with empty id or name, a tail for an index that never got a valid
// header, one id on two indexes, or a second header for an index.
// Unlike the lenient per-index reassembly in
// TestHybridStreamingToolCallReassembles (last-non-empty id/name
// wins), nothing here is forgiven.
type strictToolCall struct {
	id   string
	name string
	args string
}

type strictToolAssembler struct {
	t       *testing.T
	calls   map[int]*strictToolCall
	idIndex map[string]int
	// finishReason, when set by the caller from the wire, is
	// cross-checked against the reassembled calls at finish():
	// tool_calls requires at least one call, and any other finish
	// requires none.
	finishReason string
}

func newStrictToolAssembler(t *testing.T) *strictToolAssembler {
	t.Helper()
	return &strictToolAssembler{
		t:       t,
		calls:   make(map[int]*strictToolCall),
		idIndex: make(map[string]int),
	}
}

func strictIndex(t *testing.T, tc map[string]any) int {
	t.Helper()
	switch v := tc["index"].(type) {
	case int:
		return v
	case float64:
		return int(v)
	default:
		t.Fatalf("tool_calls fragment has no numeric index: %#v", tc)
		return 0
	}
}

func (a *strictToolAssembler) add(tc map[string]any) {
	idx := strictIndex(a.t, tc)
	fn, _ := tc["function"].(map[string]any)
	call, exists := a.calls[idx]
	if !exists {
		// Creation fragment: id+name are required NOW.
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
		call = &strictToolCall{id: id, name: name}
		a.calls[idx] = call
	} else {
		// A second header-shaped fragment (id + function name)
		// on an existing index is a re-creation, not a tail —
		// the duplicated-arguments corruption shape. Flag it
		// even when id/name happen to agree.
		_, hasID := tc["id"]
		if hasID {
			if name, _ := fn["name"].(string); name != "" {
				a.t.Errorf("strict: second header for index %d: %#v", idx, tc)
			}
		}
		// Later fragment for a known index: any id/name it
		// carries must agree with the established header.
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

func (a *strictToolAssembler) finish() map[int]*strictToolCall {
	for idx, call := range a.calls {
		if call.id == "" || call.name == "" {
			a.t.Errorf("strict: index %d never got a valid header (id=%q name=%q)", idx, call.id, call.name)
		}
	}
	if a.finishReason != "" {
		if a.finishReason == "tool_calls" && len(a.calls) == 0 {
			a.t.Errorf("strict: finish_reason=tool_calls but no tool call was emitted")
		}
		if a.finishReason != "tool_calls" && a.finishReason != "error" && len(a.calls) > 0 {
			a.t.Errorf("strict: finish_reason=%q but %d tool call(s) were emitted", a.finishReason, len(a.calls))
		}
	}
	return a.calls
}

// strictCollectCollectorChunks feeds raw collector onTool chunks
// (map[string]any with int indexes) through the strict assembler.
func strictCollectCollectorChunks(t *testing.T, chunks []map[string]any) map[int]*strictToolCall {
	t.Helper()
	return strictCollectCollectorChunksWithFinish(t, chunks, "")
}

func strictCollectCollectorChunksWithFinish(t *testing.T, chunks []map[string]any, finishReason string) map[int]*strictToolCall {
	t.Helper()
	a := newStrictToolAssembler(t)
	a.finishReason = finishReason
	for _, ch := range chunks {
		a.add(ch)
	}
	return a.finish()
}

func assertStrictCall(t *testing.T, call *strictToolCall, wantID, wantName string, wantArgs map[string]any) {
	t.Helper()
	if call == nil {
		t.Fatalf("strict call missing, want id=%q name=%q", wantID, wantName)
	}
	if call.id != wantID || call.name != wantName {
		t.Errorf("strict call id/name = %q/%q, want %q/%q", call.id, call.name, wantID, wantName)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(call.args), &args); err != nil {
		t.Fatalf("strict call arguments %q are not one JSON object: %v", call.args, err)
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("strict call arguments = %s, want %v", call.args, wantArgs)
	}
}

// (a) A call that never gets a name reaches turn-end flush: NO
// header (and no tail) may be emitted for it, the turn completes
// cleanly (finish stop, content preserved, nothing assembled).
func TestStrictCLIToolTurnEndFlushNamelessCallDropped(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("session.step.started", map[string]any{"assistantMessageID": "a1"})
	feed("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "call-noname"}) // no name, ever
	feed("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "call-noname", "text": `{"command": "echo hi"}`})
	feed("session.text.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "done"})
	c.flushToolEmission()

	calls := strictCollectCollectorChunks(t, chunks)
	if len(chunks) != 0 || len(calls) != 0 {
		t.Fatalf("nameless call emitted chunks=%#v calls=%v, want nothing emitted", chunks, calls)
	}
	if _, _, finish := c.result(); finish != "stop" {
		t.Errorf("finish = %q, want stop (dropped call must not claim tool_calls)", finish)
	}
	if tcs := c.toolCallsResult(); len(tcs) != 0 {
		t.Errorf("toolCallsResult = %#v, want none for a nameless call", tcs)
	}
}

// (a) end-to-end through the fake event service (hybrid streaming
// turn, which flushes tool emission at turn end): a nameless call
// emits no header on the wire and the stream still completes.
func TestStrictCLIEndToEndNamelessToolFlush(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 2*time.Second)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		ev := func(typ string, data map[string]any) { f.emit(sid, typ, data) }
		ev("session.step.started", map[string]any{"assistantMessageID": "a1"})
		ev("session.text.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "checking "})
		ev("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-noname"}) // no name
		ev("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-noname", "text": `{"command": "echo hi"}`})
		ev("session.text.ended", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "text": "checking done"})
		// Upstream claims tool_calls even though the only call is
		// nameless (hence dropped): the wire finish must still be
		// stop, never tool_calls with zero tool chunks.
		ev("session.step.ended", map[string]any{"assistantMessageID": "a1", "rawFinish": "tool_calls"})
		ev("session.execution.succeeded", map[string]any{})
	}
	p := New("opencode-cli", srv.URL, "", nil)

	body, isStream, _, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "opencode/hy4-flash-free", Messages: userMessages("run echo hi"), Stream: true,
	})
	if err != nil || !isStream {
		if body != nil {
			body.Close()
		}
		t.Fatalf("stream=%v err=%v", isStream, err)
	}
	data, err := io.ReadAll(body)
	body.Close()
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	raw := string(data)
	if !strings.HasSuffix(strings.TrimSpace(raw), "data: [DONE]") {
		t.Fatalf("stream does not end with [DONE]: %q", raw)
	}
	a := newStrictToolAssembler(t)
	var content strings.Builder
	var finish any
	for _, frame := range strings.Split(raw, "\n\n") {
		frame = strings.TrimSpace(frame)
		if frame == "" || frame == "data: [DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &obj); err != nil {
			t.Fatalf("decode chunk %q: %v", frame, err)
		}
		ch := choiceOf(t, obj)
		delta, _ := ch["delta"].(map[string]any)
		if v, ok := delta["content"].(string); ok {
			content.WriteString(v)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, e := range tcs {
				tc, _ := e.(map[string]any)
				a.add(tc)
			}
		}
		if ch["finish_reason"] != nil {
			finish = ch["finish_reason"]
			if fr, ok := ch["finish_reason"].(string); ok {
				a.finishReason = fr
			}
		}
	}
	calls := a.finish()
	if len(calls) != 0 {
		t.Fatalf("strict calls = %v, want none (nameless call dropped)", calls)
	}
	if content.String() != "checking done" {
		t.Errorf("streamed content = %q, want %q", content.String(), "checking done")
	}
	if finish != "stop" {
		t.Errorf("finish = %v, want stop", finish)
	}
	assertBusDrained(t, p)
}

// (b) tc.id() fallback case: a call with a name but neither callID
// nor partID must never emit a header carrying an empty id.
func TestStrictCLIToolNoIDFallbackNotEmitted(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("session.step.started", map[string]any{"assistantMessageID": "a1"})
	feed("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "name": "shell"}) // no id fields at all
	feed("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "text": `{"command": "x"}`})
	c.flushToolEmission()

	if len(c.toolOrder) != 1 {
		t.Fatalf("toolOrder = %d states, want 1 held state", len(c.toolOrder))
	}
	if id := c.toolOrder[0].id(); id != "" {
		t.Fatalf("tc.id() = %q, want empty for the no-callID/no-partID case", id)
	}
	calls := strictCollectCollectorChunks(t, chunks)
	if len(chunks) != 0 || len(calls) != 0 {
		t.Fatalf("id-less call emitted chunks=%#v calls=%v, want nothing", chunks, calls)
	}
	if _, _, finish := c.result(); finish != "stop" {
		t.Errorf("finish = %q, want stop", finish)
	}
	if tcs := c.toolCallsResult(); len(tcs) != 0 {
		t.Errorf("toolCallsResult = %#v, want none", tcs)
	}
}

// Holding (CLI side of trigger 4): arguments arriving before the
// name is known are held, then streamed after the header once a
// later frame supplies the name — header strictly precedes tail.
func TestStrictCLIArgsBeforeNameHeldUntilHeader(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("session.step.started", map[string]any{"assistantMessageID": "a1"})
	feed("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "call-1", "text": `{"command": "echo hold"}`}) // args first, no name yet
	if len(chunks) != 0 {
		t.Fatalf("chunks emitted before header knowable: %#v, want held", chunks)
	}
	feed("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "call-1", "name": "shell"})
	c.flushToolEmission()

	calls := strictCollectCollectorChunks(t, chunks)
	if len(calls) != 1 {
		t.Fatalf("strict calls = %v, want exactly index 0", calls)
	}
	assertStrictCall(t, calls[0], "call-1", "shell", map[string]any{"command": "echo hold"})
}

// (d) Split identity: the same logical call seen first with both
// partID+callID (session path), then by callID only (session), then
// by partID (legacy part path) is ONE state: one index, one header,
// the id appearing exactly once.
func TestStrictCLISplitIdentityPartAndCall(t *testing.T) {
	t.Run("session both-ids then callID-only then part path", func(t *testing.T) {
		var chunks []map[string]any
		c := newTurnCollector(nil, nil)
		c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
		feed := func(typ string, payload map[string]any) {
			c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
		}
		feed("session.step.started", map[string]any{"assistantMessageID": "a1"})
		feed("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "call-1", "partID": "part-1", "name": "shell"})
		feed("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "call-1", "text": `{"command": "echo hi"}`})
		feed("message.part.updated", map[string]any{"part": map[string]any{
			"id": "part-1", "type": "tool", "tool": "shell", "callID": "call-1",
			"messageID": "a1", "state": map[string]any{"input": map[string]any{"command": "echo hi"}},
		}})
		c.flushToolEmission()

		if len(c.toolOrder) != 1 {
			t.Fatalf("toolOrder = %d states (%#v), want exactly 1", len(c.toolOrder), c.toolOrder)
		}
		calls := strictCollectCollectorChunks(t, chunks)
		if len(calls) != 1 {
			t.Fatalf("strict calls = %v, want exactly index 0", calls)
		}
		assertStrictCall(t, calls[0], "call-1", "shell", map[string]any{"command": "echo hi"})
		if tcs := c.toolCallsResult(); len(tcs) != 1 {
			t.Errorf("toolCallsResult = %#v, want exactly one call", tcs)
		}
	})

	t.Run("part path then session callID-only", func(t *testing.T) {
		var chunks []map[string]any
		c := newTurnCollector(nil, nil)
		c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
		feed := func(typ string, payload map[string]any) {
			c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
		}
		feed("message.updated", map[string]any{"info": map[string]any{"id": "a1", "role": "assistant"}})
		feed("message.part.updated", map[string]any{"part": map[string]any{
			"id": "part-9", "type": "tool", "tool": "shell", "callID": "call-9",
			"messageID": "a1", "state": map[string]any{"input": map[string]any{"command": "echo rev"}},
		}})
		feed("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "call-9", "text": `{"command": "echo rev"}`})
		c.flushToolEmission()

		if len(c.toolOrder) != 1 {
			t.Fatalf("toolOrder = %d states, want exactly 1", len(c.toolOrder))
		}
		calls := strictCollectCollectorChunks(t, chunks)
		if len(calls) != 1 {
			t.Fatalf("strict calls = %v, want exactly index 0", calls)
		}
		assertStrictCall(t, calls[0], "call-9", "shell", map[string]any{"command": "echo rev"})
	})
}

// Blocking regression (review of 083f521): a nameless-only call
// plus an upstream tool-family finish must yield finish stop with
// zero tool chunks and a nil assembled result — the upstream
// rawFinish alone must never claim tool_calls for dropped calls.
func TestStrictCLINamelessOnlyUpstreamToolFinishIsStop(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("session.step.started", map[string]any{"assistantMessageID": "a1"})
	feed("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "call-noname"}) // no name, ever
	feed("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "call-noname", "text": `{"command": "echo hi"}`})
	feed("session.step.ended", map[string]any{"assistantMessageID": "a1", "rawFinish": "tool_calls"})
	c.flushToolEmission()

	_, _, finish := c.result()
	calls := strictCollectCollectorChunksWithFinish(t, chunks, finish)
	if len(chunks) != 0 || len(calls) != 0 {
		t.Fatalf("nameless-only turn emitted chunks=%#v calls=%v, want nothing", chunks, calls)
	}
	if finish != "stop" {
		t.Errorf("finish = %q, want stop (upstream tool_calls with no deliverable call)", finish)
	}
	if tcs := c.toolCallsResult(); tcs != nil {
		t.Errorf("toolCallsResult = %#v, want nil", tcs)
	}
}

// Wire-id pinning: a header emitted off the partID fallback keeps
// that id in the assembled result even when a callID arrives on a
// later frame for the same call — streamed and assembled ids agree.
func TestStrictCLIWireIDPinnedAtHeader(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("message.updated", map[string]any{"info": map[string]any{"id": "a1", "role": "assistant"}})
	partWith := func(callID string) map[string]any {
		part := map[string]any{
			"id": "part-1", "type": "tool", "tool": "shell",
			"messageID": "a1", "state": map[string]any{"input": map[string]any{"command": "echo pin"}},
		}
		if callID != "" {
			part["callID"] = callID
		}
		return map[string]any{"part": part}
	}
	feed("message.part.updated", partWith(""))       // header goes out with id=part-1
	feed("message.part.updated", partWith("call-1")) // callID fills in afterwards
	c.flushToolEmission()

	if len(c.toolOrder) != 1 {
		t.Fatalf("toolOrder = %d states, want 1", len(c.toolOrder))
	}
	calls := strictCollectCollectorChunks(t, chunks)
	if len(calls) != 1 {
		t.Fatalf("strict calls = %v, want exactly index 0", calls)
	}
	assertStrictCall(t, calls[0], "part-1", "shell", map[string]any{"command": "echo pin"})
	tcs := c.toolCallsResult()
	if len(tcs) != 1 {
		t.Fatalf("toolCallsResult = %#v, want one call", tcs)
	}
	if tcs[0]["id"] != "part-1" {
		t.Errorf("assembled id = %v, want pinned wire id part-1 (streamed/assembled must agree)", tcs[0]["id"])
	}
}

// Sentinel hardening: a partID literally equal to "__tool__" is
// treated as no part identity, so the sentinel can never become a
// wire id (pre-fix it was emitted as the call id).
func TestStrictCLISentinelPartIDNeverWireID(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("message.updated", map[string]any{"info": map[string]any{"id": "a1", "role": "assistant"}})
	feed("message.part.updated", map[string]any{"part": map[string]any{
		"id": "__tool__", "type": "tool", "tool": "shell",
		"messageID": "a1", "state": map[string]any{"input": map[string]any{"command": "echo sentinel"}},
	}})
	c.flushToolEmission()

	calls := strictCollectCollectorChunks(t, chunks)
	if len(chunks) != 0 || len(calls) != 0 {
		t.Fatalf("sentinel-partID call emitted chunks=%#v calls=%v, want nothing (no wire id)", chunks, calls)
	}
	if tcs := c.toolCallsResult(); tcs != nil {
		t.Errorf("toolCallsResult = %#v, want nil (sentinel must not assemble as an id)", tcs)
	}
	if _, _, finish := c.result(); finish != "stop" {
		t.Errorf("finish = %q, want stop", finish)
	}
}

// (e) Regression: the normal two-fragment tool call (header, then
// streamed argument tails) still reassembles under the strict
// rules to exactly one well-formed call with finish tool_calls.
func TestStrictCLINormalTwoFragmentToolCall(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("session.step.started", map[string]any{"assistantMessageID": "a1"})
	feed("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "call-1", "name": "shell"})
	feed("session.tool.input.delta", map[string]any{"assistantMessageID": "a1", "id": "call-1", "delta": `{"command":`})
	feed("session.tool.input.delta", map[string]any{"assistantMessageID": "a1", "id": "call-1", "delta": `"echo e"}`})
	c.flushToolEmission()

	calls := strictCollectCollectorChunks(t, chunks)
	if len(calls) != 1 {
		t.Fatalf("strict calls = %v, want exactly index 0", calls)
	}
	assertStrictCall(t, calls[0], "call-1", "shell", map[string]any{"command": "echo e"})
	if _, _, finish := c.result(); finish != "tool_calls" {
		t.Errorf("finish = %q, want tool_calls", finish)
	}
}
