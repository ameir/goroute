package opencodecli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The poll path pages from the newest rows (order=desc&limit=200,
// reversed in memory). These tests pin the two failure modes of
// the old asc read on long-lived reused sessions: the new turn's
// reply fell outside the oldest-200 window entirely (empty/stale
// reply), and prior turns' rows leaked into the current turn once
// the window was saturated. The reuse size guard (poll path only)
// is pinned at its threshold boundary.

// A turn that itself grows the session far past the 200-row
// window (250 tool rows between the user row and the reply, as an
// agentic turn would) still returns exactly the new reply on a
// delta hit: the descending read keeps the newest rows visible,
// and neither the prior reply nor the tool rows leak into it.
func TestPollDescBeyondLimitReturnsNewReplyNotPrior(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	// Both event routes absent: the pure poll is the one that
	// runs (settled on turn 1), which is the path this desc-window
	// test pins. (prompt_async absent WITH /api/event present now
	// runs the hybrid event assembly instead — see
	// hybridturn_test.go.)
	fake.setPromptAsyncStatus(404)
	fake.setEventStatus(http.StatusNotFound)
	p := New("opencode-cli", srv.URL, "", nil)

	m1 := eventChatBody(t, p, cliReq(userMessages("hello")))
	if msg, _ := choiceOf(t, m1)["message"].(map[string]any); msg["content"] != "reply-1" {
		t.Fatalf("turn 1 content = %v, want reply-1", msg["content"])
	}
	if !p.pollPath() {
		t.Fatal("provider did not settle on the poll path (prompt_async absent)")
	}

	fake.setSyncPromptPad(250)
	m2 := eventChatBody(t, p, cliReq(userMessages("hello", "again")))
	msg2, _ := choiceOf(t, m2)["message"].(map[string]any)
	if msg2["content"] != "reply-2" {
		t.Fatalf("turn 2 content = %v, want exactly reply-2 (new turn beyond the 200-row window, no prior reply, no tool rows)", msg2["content"])
	}

	creates, _, syncPrompts, _ := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want 1 (delta hit; session grew past the window during the turn)", creates)
	}
	want := []string{"sess-1:hello", "sess-1:again"}
	if got := promptTexts(syncPrompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("sync prompts = %v, want %v (delta only on the hit)", got, want)
	}
	sawDesc := false
	for _, q := range fake.messageQueriesSnapshot() {
		if strings.Contains(q, "order=desc") {
			sawDesc = true
		}
		if strings.Contains(q, "order=asc") {
			t.Errorf("message query %q must not page from the oldest rows", q)
		}
	}
	if !sawDesc {
		t.Error("no order=desc message query seen, want newest-first paging")
	}
	assertBusDrained(t, p)
}

// Saturated-at-verification variant: the session already holds
// far more rows than the window when the turn starts, on a
// provider not yet settled on the poll path (so the poll-only
// size guard does not evict it). The event probe degrades to the
// poll mid-turn (prompt_async absent); that same turn must still
// return only the new reply — descending paging plus the
// watermark-translated skip, not the oldest 200 rows and not any
// of the 250 padding rows or the prior reply.
func TestPollDescSaturatedSessionDegradesSameTurn(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	m1 := eventChatBody(t, p, cliReq(userMessages("hello")))
	if msg, _ := choiceOf(t, m1)["message"].(map[string]any); msg["content"] != "reply-1" {
		t.Fatalf("turn 1 content = %v, want reply-1 via events", msg["content"])
	}
	fake.padMessages("sess-1", 250)

	// The service "loses" both event routes: this turn's event
	// probe degrades it to the pure poll with the saturated
	// session (the bus 404 settles before any prompt_async probe).
	fake.setPromptAsyncStatus(404)
	fake.setEventStatus(http.StatusNotFound)
	m2 := eventChatBody(t, p, cliReq(userMessages("hello", "again")))
	msg2, _ := choiceOf(t, m2)["message"].(map[string]any)
	if msg2["content"] != "reply-2" {
		t.Fatalf("turn 2 content = %v, want exactly reply-2 (not a stale/padding reply)", msg2["content"])
	}
	if !p.pollPath() {
		t.Fatal("provider did not settle on the poll path after the 404 probe")
	}

	creates, _, syncPrompts, _ := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want 1 (degrading turn reuses the session; desc paging carries it)", creates)
	}
	want := []string{"sess-1:again"}
	if got := promptTexts(syncPrompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("sync prompts = %v, want %v (delta on the degraded poll)", got, want)
	}
	if n := fake.promptAsyncAttempts.Load(); n != 1 {
		t.Errorf("prompt_async attempts = %d, want 1 (event turn only; the /api/event 404 settles before any probe on turn 2)", n)
	}
	assertBusDrained(t, p)
}

// Size guard: on the poll path, a stored session at exactly
// reuseSizeThreshold rows is a MISS — evicted (deleted), fresh
// session created, full history resent — with exactly one guard
// log line.
func TestReuseSizeGuardMissesAtThreshold(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(404)
	fake.setEventStatus(http.StatusNotFound)
	p := New("opencode-cli", srv.URL, "", nil)
	logs := captureDegradeLog(t)

	m1 := eventChatBody(t, p, cliReq(userMessages("hello")))
	if msg, _ := choiceOf(t, m1)["message"].(map[string]any); msg["content"] != "reply-1" {
		t.Fatalf("turn 1 content = %v, want reply-1", msg["content"])
	}
	if !p.pollPath() {
		t.Fatal("provider did not settle on the poll path (prompt_async absent)")
	}
	// Turn 1 left 2 rows (user + assistant); pad to exactly the
	// threshold, which must trip the guard (>=).
	fake.padMessages("sess-1", reuseSizeThreshold-2)

	m2 := eventChatBody(t, p, cliReq(userMessages("hello", "again")))
	msg2, _ := choiceOf(t, m2)["message"].(map[string]any)
	if msg2["content"] != "reply-2" {
		t.Fatalf("turn 2 content = %v, want reply-2 from the fresh session", msg2["content"])
	}

	creates, _, syncPrompts, _ := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (size guard misses to a fresh session)", creates)
	}
	want := []string{"sess-1:hello", "sess-2:hello\n\nagain"}
	if got := promptTexts(syncPrompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("sync prompts = %v, want %v (full history on the guard miss)", got, want)
	}
	waitFor(t, "guard-evicted session deleted", func() bool {
		_, _, _, deletes := fake.snapshot()
		return len(deletes) == 1 && deletes[0] == "sess-1"
	})
	if n := strings.Count(logs(), "session size guard"); n != 1 {
		t.Errorf("size guard logged %d times, want exactly one line (log: %q)", n, logs())
	}
	assertBusDrained(t, p)
}

// --- unit pinning of the desc normalization + baseline skip ---

func winRow(typ string, created float64, hasTime bool, text string) map[string]any {
	row := map[string]any{
		"type":    typ,
		"content": []map[string]any{{"type": "text", "text": text}},
	}
	if hasTime {
		row["time"] = map[string]any{"created": created}
	}
	return row
}

func winErrRow(created float64, msg string) map[string]any {
	return map[string]any{
		"type":  "assistant",
		"time":  map[string]any{"created": created},
		"error": map[string]any{"message": msg},
	}
}

// winDescRaw simulates the service's order=desc&limit=N response
// for an ascending history: newest window first.
func winDescRaw(t *testing.T, asc []map[string]any, limit int) json.RawMessage {
	t.Helper()
	window := asc
	if len(window) > limit {
		window = window[len(window)-limit:]
	}
	desc := make([]map[string]any, len(window))
	for i, row := range window {
		desc[len(window)-1-i] = row
	}
	raw, err := json.Marshal(map[string]any{"data": desc})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// normalizeAndSkip runs a desc payload through the same pipeline
// the poll loop uses.
func normalizeAndSkip(t *testing.T, desc json.RawMessage, after int64, before int) (json.RawMessage, int) {
	t.Helper()
	raw := reverseDescMessageList(desc)
	return raw, effectivePollSkip(raw, after, before)
}

func TestPollWindowBaselinesUnderDesc(t *testing.T) {
	t.Run("delta hit with untimestamped prior rows", func(t *testing.T) {
		asc := []map[string]any{
			winRow("assistant", 0, false, "old reply"),
			{"type": "assistant", "error": map[string]any{"message": "old error"}},
			winRow("user", 5000, true, "again"),
			winRow("assistant", 6000, true, "new reply"),
		}
		raw, skip := normalizeAndSkip(t, winDescRaw(t, asc, messagePollLimit), 5001, 3)
		if skip != 3 {
			t.Errorf("skip = %d, want 3 (exact pre-turn count in an unsaturated window)", skip)
		}
		if got := extractReplyFrom(raw, 5001, skip); got != "new reply" {
			t.Errorf("reply = %q, want only the new reply", got)
		}
		if st, _ := extractErrorAfter(raw, 5001, skip); st != 0 {
			t.Errorf("error status = %d, want none (prior error row is stale)", st)
		}
	})

	t.Run("new assistant error surfaces, prior error ignored", func(t *testing.T) {
		asc := []map[string]any{
			winRow("assistant", 0, false, "old reply"),
			winErrRow(6000, "new error"),
		}
		raw, skip := normalizeAndSkip(t, winDescRaw(t, asc, messagePollLimit), 5001, 1)
		if st, msg := extractErrorAfter(raw, 5001, skip); st != 502 || msg != "new error" {
			t.Errorf("extractErrorAfter = %d/%q, want 502/new error", st, msg)
		}
	})

	t.Run("fresh session admits everything", func(t *testing.T) {
		asc := []map[string]any{
			winRow("assistant", 1000, true, "first"),
			winRow("assistant", 2000, true, "second"),
		}
		raw, skip := normalizeAndSkip(t, winDescRaw(t, asc, messagePollLimit), 0, 0)
		if skip != 0 {
			t.Errorf("skip = %d, want 0 on a fresh session", skip)
		}
		if got := extractReplyFrom(raw, 0, skip); got != "firstsecond" {
			t.Errorf("reply = %q, want firstsecond in chronological order", got)
		}
	})

	t.Run("saturated window re-derives skip from the watermark", func(t *testing.T) {
		var asc []map[string]any
		for i := 0; i < 250; i++ {
			asc = append(asc, winRow("assistant", float64(i+1)*1000, true, fmt.Sprintf("old-%d", i)))
		}
		asc = append(asc,
			winRow("user", 251000, true, "again"),
			winRow("tool", 252000, true, "tool-result"),
			winRow("assistant", 253000, true, "new reply"),
		)
		// Verification of a 250-row session against the 200-row
		// window reports a saturated count (200) and the true
		// newest pre-turn watermark (250000).
		raw, skip := normalizeAndSkip(t, winDescRaw(t, asc, messagePollLimit), 250001, messagePollLimit)
		if skip != 197 {
			t.Errorf("skip = %d, want 197 (200-row window minus the 3 new rows)", skip)
		}
		if got := extractReplyFrom(raw, 250001, skip); got != "new reply" {
			t.Errorf("reply = %q, want only the new reply", got)
		}
	})

	t.Run("saturated window starting inside the new turn skips nothing", func(t *testing.T) {
		var asc []map[string]any
		for i := 0; i < 10; i++ {
			asc = append(asc, winRow("assistant", float64(i+1)*1000, true, "old"))
		}
		for i := 0; i < 250; i++ {
			asc = append(asc, winRow("tool", float64(11000+i*1000), true, "tool-result"))
		}
		asc = append(asc, winRow("assistant", 261000, true, "new reply"))
		raw, skip := normalizeAndSkip(t, winDescRaw(t, asc, messagePollLimit), 10001, 10)
		if skip != 0 {
			t.Errorf("skip = %d, want 0 (no pre-turn row remains in the window)", skip)
		}
		if got := extractReplyFrom(raw, 10001, skip); got != "new reply" {
			t.Errorf("reply = %q, want only the new reply", got)
		}
	})

	t.Run("saturated assistant error", func(t *testing.T) {
		var asc []map[string]any
		for i := 0; i < 250; i++ {
			asc = append(asc, winRow("assistant", float64(i+1)*1000, true, fmt.Sprintf("old-%d", i)))
		}
		// The last pre-turn row is itself an error row; the new
		// turn's error must win, not the stale one.
		asc[249] = winErrRow(250000, "old error")
		asc = append(asc, winErrRow(251000, "new error"))
		raw, skip := normalizeAndSkip(t, winDescRaw(t, asc, messagePollLimit), 250001, messagePollLimit)
		if skip != 199 {
			t.Errorf("skip = %d, want 199 (200-row window minus the 1 new row)", skip)
		}
		if st, msg := extractErrorAfter(raw, 250001, skip); st != 502 || msg != "new error" {
			t.Errorf("extractErrorAfter = %d/%q, want 502/new error", st, msg)
		}
	})
}

// reverseDescMessageList also handles the bare-array payload shape
// some servers return, preserving chronological order.
func TestReverseDescMessageListBareArray(t *testing.T) {
	raw := json.RawMessage(`[
		{"type":"assistant","time":{"created":2000},"content":[{"type":"text","text":"second"}]},
		{"type":"assistant","time":{"created":1000},"content":[{"type":"text","text":"first"}]}
	]`)
	if got := extractReplyFrom(reverseDescMessageList(raw), 0, 0); got != "firstsecond" {
		t.Errorf("reply = %q, want firstsecond after reversing the desc payload", got)
	}
}
