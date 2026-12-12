package opencodecli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// shrinkTrailing shrinks the hybrid trailing watchdog for a test.
func shrinkTrailing(t *testing.T, d time.Duration) {
	t.Helper()
	old := blockingPromptTrailingTimeout()
	setBlockingPromptTrailingTimeout(d)
	t.Cleanup(func() { setBlockingPromptTrailingTimeout(old) })
}

// toolCallsOf extracts message.tool_calls from a chat.completion body.
func toolCallsOf(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	raw, ok := msg["tool_calls"].([]any)
	if !ok {
		t.Fatalf("tool_calls = %#v, want a list", msg["tool_calls"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		em, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("tool_calls entry = %#v, want an object", e)
		}
		out = append(out, em)
	}
	return out
}

// assertToolCall pins one tool call's id, name and decodable,
// exactly-the-intended arguments (valid JSON, no duplication).
func assertToolCall(t *testing.T, tc map[string]any, wantID, wantName string, wantArgs map[string]any) {
	t.Helper()
	if tc["id"] != wantID {
		t.Errorf("tool_call id = %v, want %v", tc["id"], wantID)
	}
	if tc["type"] != "function" {
		t.Errorf("tool_call type = %v, want function", tc["type"])
	}
	fn, _ := tc["function"].(map[string]any)
	if fn["name"] != wantName {
		t.Errorf("tool_call name = %v, want %v", fn["name"], wantName)
	}
	argsStr, _ := fn["arguments"].(string)
	var gotArgs map[string]any
	if err := json.Unmarshal([]byte(argsStr), &gotArgs); err != nil {
		t.Fatalf("tool_call arguments %q are not valid JSON: %v", argsStr, err)
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Errorf("tool_call arguments = %s, want %v", argsStr, wantArgs)
	}
}

// Hybrid turn, prompt-returns-first shape (the fake's /prompt
// responds immediately while its script streams frames afterwards
// in a goroutine — the verified 2.4.6 behaviour): text assembles
// from deltas + snapshot exactly once, no prompt_async re-probe.
func TestHybridTextAssemblyPromptReturnsFirst(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 2*time.Second)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "Hel")
		time.Sleep(300 * time.Millisecond) // prompt already returned; events trail
		f.emitPartUpdated(sid, "a1", "p1", "text", "Hello")
		f.emitMessageUpdated(sid, "a1", "assistant", "stop")
		f.appendAssistant(sid, "Hello")
		f.emitIdle(sid)
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	ch := choiceOf(t, m)
	msg, _ := ch["message"].(map[string]any)
	if msg["content"] != "Hello" {
		t.Fatalf("content = %v, want Hello (events assembled despite early prompt return)", msg["content"])
	}
	if ch["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %v, want stop", ch["finish_reason"])
	}
	if _, ok := msg["tool_calls"]; ok {
		t.Fatalf("tool_calls present on a text turn: %v", msg["tool_calls"])
	}
	if n := fake.promptAsyncAttempts.Load(); n != 1 {
		t.Errorf("prompt_async attempts = %d, want 1 (discovery probe only)", n)
	}
	_, prompts, syncPrompts, _ := fake.snapshot()
	if len(prompts) != 0 || len(syncPrompts) != 1 || syncPrompts[0].text != "hello" {
		t.Errorf("prompt_async=%v sync=%v, want one blocking /prompt with hello", prompts, syncPrompts)
	}
	if n := fake.interrupts.Load(); n != 0 {
		t.Errorf("interrupts = %d, want 0 on success", n)
	}
	assertBusDrained(t, p)
}

// Blocking shape: the /prompt handler emits the whole turn
// (including the terminal frame) BEFORE responding. The collector
// sees the terminal first; the prompt goroutine is then drained
// (cancelled) instead of leaking.
func TestHybridBlockingPromptEventsBeforeReturn(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.syncPromptBlocking = true
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		f.emitAssistantTurn(sid, "a1", "early-events", "stop")
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "early-events" {
		t.Fatalf("content = %v, want early-events", msg["content"])
	}
	assertBusDrained(t, p)
}

// THE bug being fixed: one structured tool call. The tool part
// snapshot grows (partial input, then complete input — the poll
// path re-emitted arguments per read, producing "{...}{...}").
// The hybrid reply must carry exactly one tool_call, stable id,
// complete valid-JSON arguments, content intact, finish tool_calls.
func TestHybridSingleToolCallExactlyOnce(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		toolPart := func(input map[string]any) {
			f.emit(sid, "message.part.updated", map[string]any{
				"part": map[string]any{
					"id": "tp1", "type": "tool", "tool": "shell",
					"callID": "chatcmpl-tool-1", "messageID": "a1", "sessionID": sid,
					"state": map[string]any{"status": "running", "input": input},
				},
			})
		}
		toolPart(map[string]any{"command": "ec"})
		toolPart(map[string]any{"command": "echo hi"})
		toolPart(map[string]any{"command": "echo hi"}) // repeat snapshot: still one call
		f.emitPartDelta(sid, "a1", "t1", "text", "ran: ")
		f.emitPartUpdated(sid, "a1", "t1", "text", "ran: hi")
		f.emitMessageUpdated(sid, "a1", "assistant", "stop")
		f.emitIdle(sid)
	}
	p := New("opencode-cli", srv.URL, "", nil)

	body := cliMustCall(t, p, cliReq(userMessages("run echo hi")))
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode: %v (body %s)", err, body)
	}
	ch := choiceOf(t, m)
	msg, _ := ch["message"].(map[string]any)
	if msg["content"] != "ran: hi" {
		t.Fatalf("content = %v, want %q", msg["content"], "ran: hi")
	}
	if ch["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %v, want tool_calls", ch["finish_reason"])
	}
	tcs := toolCallsOf(t, m)
	if len(tcs) != 1 {
		t.Fatalf("tool_calls = %#v, want exactly one", tcs)
	}
	assertToolCall(t, tcs[0], "chatcmpl-tool-1", "shell", map[string]any{"command": "echo hi"})
	if n := strings.Count(body, "echo hi"); n != 1 {
		t.Errorf("body contains %q %d times, want exactly once (no duplicated arguments): %s", "echo hi", n, body)
	}
	assertBusDrained(t, p)
}

// Multiple tool calls interleaved with text + reasoning, in the
// real 2.4.6 session.* frame shape, terminal = execution.succeeded
// (no session.idle is ever emitted by that service).
func TestHybridMultipleToolCallsInterleavedRealShape(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		ev := func(typ string, data map[string]any) { f.emit(sid, typ, data) }
		ev("session.step.started", map[string]any{"assistantMessageID": "a1"})
		ev("session.reasoning.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "thinking "})
		ev("session.reasoning.ended", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "text": "thinking done"})
		ev("session.text.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "Let me run both. "})
		ev("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-1", "name": "shell"})
		ev("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-1", "text": `{"command":"echo one"}`})
		ev("session.tool.called", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-1", "input": map[string]any{"command": "echo one"}})
		ev("session.tool.success", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-1"})
		ev("session.text.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "and another. "})
		ev("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-2", "name": "read_file"})
		ev("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-2", "text": `{"path":"/tmp/x"}`})
		ev("session.tool.success", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-2"})
		ev("session.text.ended", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "text": "Let me run both. and another. done"})
		ev("session.step.ended", map[string]any{"assistantMessageID": "a1", "finish": "tool-calls", "rawFinish": "tool_calls"})
		ev("session.execution.succeeded", map[string]any{})
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("run both")))
	ch := choiceOf(t, m)
	msg, _ := ch["message"].(map[string]any)
	if msg["content"] != "Let me run both. and another. done" {
		t.Fatalf("content = %v, want interleaved text exactly once", msg["content"])
	}
	if msg["reasoning_content"] != "thinking done" {
		t.Fatalf("reasoning_content = %v, want %q", msg["reasoning_content"], "thinking done")
	}
	if ch["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %v, want tool_calls", ch["finish_reason"])
	}
	tcs := toolCallsOf(t, m)
	if len(tcs) != 2 {
		t.Fatalf("tool_calls = %#v, want exactly two", tcs)
	}
	assertToolCall(t, tcs[0], "chatcmpl-tool-1", "shell", map[string]any{"command": "echo one"})
	assertToolCall(t, tcs[1], "chatcmpl-tool-2", "read_file", map[string]any{"path": "/tmp/x"})
	assertBusDrained(t, p)
}

// Prompt returns, no terminal event ever arrives, and the events
// produced nothing: the trailing watchdog fires and ONE safety-net
// message read resolves the turn from the stored reply row.
func TestHybridNoTerminalSafetyNetRead(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 150*time.Millisecond)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		// No events at all; the reply exists only as a row.
		f.appendAssistant(sid, "safety-reply")
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "safety-reply" {
		t.Fatalf("content = %v, want safety-reply from the one safety-net read", msg["content"])
	}
	_, _, syncPrompts, _ := fake.snapshot()
	if len(syncPrompts) != 1 {
		t.Errorf("sync prompts = %v, want exactly 1 (no duplicate prompt from the safety net)", syncPrompts)
	}
	assertBusDrained(t, p)
}

// B2 regression: the safety-net read must not resolve a turn on a
// PARTIAL assistant row. The real service materialises the row
// mid-turn before content exists (measured on its DB: rows with
// neither finish nor time.completed and empty content), and while
// streaming the same row later carries partial text. The script
// below walks one row through empty-partial -> text-partial ->
// complete with no events at all, so only safety-net reads can
// resolve the turn; the reply must be the later COMPLETE row's
// text, not a truncated snapshot.
func TestHybridSafetyNetPartialRowDoesNotTruncate(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 150*time.Millisecond)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		// Phase 1: row exists mid-turn, empty, no finish/completed.
		f.appendPartialAssistant(sid, "")
		time.Sleep(400 * time.Millisecond) // >=2 watchdog checkpoints
		// Phase 2: same row now carries a partial prefix.
		f.setLastAssistantText(sid, "partial-")
		time.Sleep(400 * time.Millisecond) // >=2 more checkpoints
		// Phase 3: generation finishes; the row completes.
		f.completeLastAssistant(sid, "partial-complete reply")
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "partial-complete reply" {
		t.Fatalf("content = %v, want the later complete row's text (safety net must not truncate on a partial row)", msg["content"])
	}
	if n := len(fake.messageQueriesSnapshot()); n < 3 {
		t.Errorf("message-list reads = %d, want >=3 (repeated safety-net checkpoints while partial)", n)
	}
	_, _, syncPrompts, _ := fake.snapshot()
	if len(syncPrompts) != 1 {
		t.Errorf("sync prompts = %v, want exactly 1", syncPrompts)
	}
	assertBusDrained(t, p)
}

// Prompt returns, no terminal event, but the collector already has
// the reply from early deltas: the safety read finds nothing new
// and the collected text wins.
func TestHybridNoTerminalCollectorWins(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 150*time.Millisecond)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "collected-only")
		// no idle, no assistant row: watchdog -> safety (empty) -> collector
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "collected-only" {
		t.Fatalf("content = %v, want collected-only", msg["content"])
	}
	assertBusDrained(t, p)
}

// Non-2xx blocking prompt on the hybrid path: the prompt-failed
// shape surfaces unchanged, the fresh session is deleted, nothing
// is stored (the next turn mints a new session).
func TestHybridPromptNon2xxSurfaces(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.mu.Lock()
	fake.syncPromptStatus = http.StatusInternalServerError
	fake.mu.Unlock()
	p := New("opencode-cli", srv.URL, "", nil)

	_, _, status, err := p.ChatCompletion(context.Background(), cliReq(userMessages("hello")))
	if err == nil || !strings.Contains(err.Error(), "prompt failed") {
		t.Fatalf("err = %v, want prompt-failed shape", err)
	}
	if status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 passthrough", status)
	}
	waitFor(t, "abandoned fresh session deleted", func() bool {
		_, _, _, deletes := fake.snapshot()
		return len(deletes) == 1 && deletes[0] == "sess-1"
	})
	assertBusDrained(t, p)

	fake.mu.Lock()
	fake.syncPromptStatus = 0
	fake.onSyncPrompt = defaultSyncScript
	fake.mu.Unlock()
	m := eventChatBody(t, p, cliReq(userMessages("hello", "again")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "reply-1" {
		t.Fatalf("recovery turn content = %v, want reply-1 from a fresh session", msg["content"])
	}
	creates, _, _, _ := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (failed prompt stored nothing)", creates)
	}
	assertBusDrained(t, p)
}

// session.error mid-hybrid-turn: error surfaces, session
// interrupted exactly once, subscription released.
func TestHybridSessionErrorSurfaces(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		f.emit(sid, "session.step.started", map[string]any{"assistantMessageID": "a1"})
		f.emit(sid, "session.text.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "partial "})
		f.emitSessionError(sid, map[string]any{"message": "boom failed"})
	}
	p := New("opencode-cli", srv.URL, "", nil)

	body, _, status, err := p.ChatCompletion(context.Background(), cliReq(userMessages("hello")))
	if body != nil {
		body.Close()
		t.Fatal("session.error must not return a body")
	}
	if err == nil || !strings.Contains(err.Error(), "boom failed") {
		t.Fatalf("err = %v, want session error surfaced", err)
	}
	if status != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", status)
	}
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Budget expiry while the blocking prompt is parked inside the
// handler: the turn fails within budget, the prompt HTTP request
// is cancelled (handler observes the abort — no goroutine leak),
// the session is interrupted once, the subscription released, and
// a follow-up turn completes on a fresh session.
func TestHybridBudgetExpiryDrainsPrompt(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 100*time.Millisecond)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "400")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.syncPromptBlocking = true
	gate := make(chan struct{})
	var gateOnce sync.Once
	t.Cleanup(func() { gateOnce.Do(func() { close(gate) }) })
	entered := make(chan struct{})
	var enteredOnce sync.Once
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		enteredOnce.Do(func() { close(entered) })
		<-gate // prompt parked until the test releases it
	}
	p := New("opencode-cli", srv.URL, "", nil)

	start := time.Now()
	_, _, status, err := p.ChatCompletion(context.Background(), cliReq(userMessages("hello")))
	elapsed := time.Since(start)
	<-entered
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "generation timed out") {
		t.Fatalf("err = %v, want generation-timeout shape", err)
	}
	if status != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", status)
	}
	if elapsed > 3*time.Second {
		t.Errorf("budget expiry took %s, want ~400ms budget", elapsed)
	}
	// The prompt goroutine must have been cancelled+drained: its
	// HTTP request abort reaches the fake handler.
	waitFor(t, "prompt request aborted by drain", func() bool { return fake.syncAborted.Load() >= 1 })
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	waitFor(t, "fresh session deleted", func() bool {
		_, _, _, deletes := fake.snapshot()
		return len(deletes) == 1 && deletes[0] == "sess-1"
	})
	assertBusDrained(t, p)

	gateOnce.Do(func() { close(gate) })
	fake.mu.Lock()
	fake.onSyncPrompt = nil
	fake.syncPromptBlocking = false
	fake.mu.Unlock()
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	m := eventChatBody(t, p, cliReq(userMessages("hello", "again")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "reply-1" {
		t.Fatalf("follow-up content = %v, want reply-1 via safety read on the fresh session", msg["content"])
	}
	creates, _, _, _ := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2", creates)
	}
	assertBusDrained(t, p)
}

// Neither route works: prompt_async absent AND /api/event 404.
// The provider settles on the pure poll (one log line), turns run
// through /prompt + poll, and later turns subscribe to nothing.
func TestHybridEventAbsentDegradesToPurePoll(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.setEventStatus(http.StatusNotFound)
	p := New("opencode-cli", srv.URL, "", nil)
	logs := captureDegradeLog(t)

	body1 := cliMustCall(t, p, cliReq(userMessages("hello")))
	if !strings.Contains(body1, "reply-1") {
		t.Fatalf("turn 1 = %s, want reply-1 via pure poll", body1)
	}
	if !p.pollPath() || p.hybridPath() {
		t.Fatalf("poll=%v hybrid=%v, want pure poll settled", p.pollPath(), p.hybridPath())
	}
	assertBusDrained(t, p)

	body2 := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
	if !strings.Contains(body2, "reply-2") {
		t.Fatalf("turn 2 = %s, want reply-2 via pure poll", body2)
	}
	assertBusDrained(t, p)

	if n := fake.eventHits.Load(); n != 1 {
		t.Errorf("/api/event hits = %d, want exactly 1 (settled poll never re-subscribes)", n)
	}
	if n := fake.promptAsyncAttempts.Load(); n != 0 {
		t.Errorf("prompt_async attempts = %d, want 0 (bus 404 settles before any probe)", n)
	}
	if n := strings.Count(logs(), "falling back to message poll"); n != 1 {
		t.Errorf("poll fallback logged %d times, want once (log: %q)", n, logs())
	}
}

// Hybrid-settled provider whose stream then 404s: that turn
// degrades to the pure poll (bus settles it) and completes.
func TestHybridSettledThenEvent404DegradesToPoll(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = defaultSyncScript
	p := New("opencode-cli", srv.URL, "", nil)
	logs := captureDegradeLog(t)

	body1 := cliMustCall(t, p, cliReq(userMessages("hello")))
	if !strings.Contains(body1, "reply-1") || !p.hybridPath() {
		t.Fatalf("turn 1 = %s hybrid=%v, want reply-1 hybrid", body1, p.hybridPath())
	}
	assertBusDrained(t, p)

	fake.setEventStatus(http.StatusNotFound)
	fake.mu.Lock()
	fake.onSyncPrompt = nil // pure-poll default row path
	fake.mu.Unlock()

	body2 := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
	if !strings.Contains(body2, "reply-2") {
		t.Fatalf("turn 2 = %s, want reply-2 via degraded pure poll", body2)
	}
	if !p.pollPath() {
		t.Fatal("provider did not settle on pure poll after /api/event 404")
	}
	if n := strings.Count(logs(), "falling back to message poll"); n != 1 {
		t.Errorf("poll fallback logged %d times, want once (log: %q)", n, logs())
	}
	assertBusDrained(t, p)
}

// Streaming hybrid turn with a tool call: chunks reassemble (by
// index) into exactly one well-formed tool call, content intact,
// finish_reason=tool_calls.
func TestHybridStreamingToolCallReassembles(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		ev := func(typ string, data map[string]any) { f.emit(sid, typ, data) }
		ev("session.step.started", map[string]any{"assistantMessageID": "a1"})
		ev("session.text.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "checking "})
		ev("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-9", "name": "shell"})
		ev("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-9", "text": `{"command": "echo hi"}`})
		// Same arguments again as a structured input (compact
		// marshal): semantically identical, must NOT re-emit.
		ev("session.tool.called", map[string]any{"assistantMessageID": "a1", "id": "chatcmpl-tool-9", "input": map[string]any{"command": "echo hi"}})
		ev("session.text.ended", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "text": "checking done"})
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
	type agg struct {
		id, name, args string
	}
	calls := map[int]*agg{}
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
				idxF, _ := tc["index"].(float64)
				a := calls[int(idxF)]
				if a == nil {
					a = &agg{}
					calls[int(idxF)] = a
				}
				if v, ok := tc["id"].(string); ok && v != "" {
					a.id = v
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					if v, ok := fn["name"].(string); ok && v != "" {
						a.name = v
					}
					if v, ok := fn["arguments"].(string); ok {
						a.args += v
					}
				}
			}
		}
		if ch["finish_reason"] != nil {
			finish = ch["finish_reason"]
		}
	}
	if content.String() != "checking done" {
		t.Errorf("streamed content = %q, want %q", content.String(), "checking done")
	}
	if finish != "tool_calls" {
		t.Errorf("finish = %v, want tool_calls", finish)
	}
	if len(calls) != 1 {
		t.Fatalf("streamed tool call indexes = %v, want exactly index 0", calls)
	}
	a := calls[0]
	if a.id != "chatcmpl-tool-9" || a.name != "shell" {
		t.Errorf("streamed tool call id/name = %q/%q, want chatcmpl-tool-9/shell", a.id, a.name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(a.args), &args); err != nil {
		t.Fatalf("streamed arguments %q invalid JSON: %v", a.args, err)
	}
	if !reflect.DeepEqual(args, map[string]any{"command": "echo hi"}) {
		t.Errorf("streamed arguments = %s, want echo hi exactly once", a.args)
	}
	assertBusDrained(t, p)
}

// Collector-level pin for the format-churn duplication: the real
// service sends a call's arguments as input.ended text
// (`{"command": "echo hi"}`) and then as tool.called input object
// (compact `{"command":"echo hi"}`). Streaming emission must carry
// the arguments exactly once; final tool_calls likewise.
func TestTurnCollectorToolSnapshotFormatChurn(t *testing.T) {
	var chunks []map[string]any
	c := newTurnCollector(nil, nil)
	c.onTool = func(d map[string]any) { chunks = append(chunks, d) }
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("session.step.started", map[string]any{"assistantMessageID": "a1"})
	feed("session.tool.input.started", map[string]any{"assistantMessageID": "a1", "id": "call-1", "name": "shell"})
	feed("session.tool.input.ended", map[string]any{"assistantMessageID": "a1", "id": "call-1", "text": `{"command": "echo hi"}`})
	feed("session.tool.called", map[string]any{"assistantMessageID": "a1", "id": "call-1", "input": map[string]any{"command": "echo hi"}})
	c.flushToolEmission()

	var streamedArgs strings.Builder
	headers := 0
	for _, d := range chunks {
		fn, _ := d["function"].(map[string]any)
		if d["id"] != nil {
			headers++
		}
		if v, ok := fn["arguments"].(string); ok {
			streamedArgs.WriteString(v)
		}
	}
	if headers != 1 {
		t.Fatalf("tool headers emitted = %d, want exactly 1 (chunks %#v)", headers, chunks)
	}
	if got := streamedArgs.String(); got != `{"command": "echo hi"}` {
		t.Fatalf("streamed arguments = %q, want the single snapshot exactly once", got)
	}
	tcs := c.toolCallsResult()
	if len(tcs) != 1 {
		t.Fatalf("toolCallsResult = %#v, want one call", tcs)
	}
	fn, _ := tcs[0]["function"].(map[string]any)
	if fn["arguments"] != `{"command": "echo hi"}` {
		t.Fatalf("final arguments = %q, want single snapshot", fn["arguments"])
	}
	if _, _, finish := c.result(); finish != "tool_calls" {
		t.Fatalf("finish = %q, want tool_calls", finish)
	}
}
