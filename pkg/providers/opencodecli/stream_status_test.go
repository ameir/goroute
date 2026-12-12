package opencodecli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/router"
)

// Streaming status deferral (see streamGate): a streaming turn must
// not commit to HTTP 200 before it is known to produce content. A
// terminal failure before the first content/tool frame returns the
// real non-2xx status with a JSON error body (isStream=false) so
// the router can fail over; a failure after content began surfaces
// as exactly one in-band SSE error frame followed by [DONE].

type streamingCallResult struct {
	body     io.ReadCloser
	isStream bool
	status   int
	err      error
}

// callStreaming runs a streaming ChatCompletion with a watchdog so a
// deferral regression (blocking forever instead of deciding) fails
// the test promptly instead of hanging the suite.
func callStreaming(t *testing.T, p *Provider, req *providers.ChatRequest) streamingCallResult {
	t.Helper()
	resCh := make(chan streamingCallResult, 1)
	go func() {
		body, isStream, status, err := p.ChatCompletion(context.Background(), req)
		resCh <- streamingCallResult{body, isStream, status, err}
	}()
	select {
	case res := <-resCh:
		return res
	case <-time.After(8 * time.Second):
		t.Fatal("streaming ChatCompletion did not return within 8s (status never decided)")
		return streamingCallResult{}
	}
}

func streamingReq() *providers.ChatRequest {
	return &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: userMessages("hello"),
		Stream:   true,
	}
}

// assertJSONErrorBody pins the pre-content failure contract: the
// body is a plain JSON error object (no SSE framing, no chunks, no
// [DONE] — nothing was written before the status was decided),
// isStream is false, the status is the real upstream code, and err
// is nil (the HTTP-passthrough convention: body + status carry the
// failure, as in the hosted providers returning upstream error
// responses verbatim).
func assertJSONErrorBody(t *testing.T, res streamingCallResult, wantStatus int, wantSubstr string) {
	t.Helper()
	if res.err != nil {
		res.body.Close()
		t.Fatalf("err = %v, want nil with JSON error body passthrough", res.err)
	}
	if res.isStream {
		res.body.Close()
		t.Fatalf("isStream = true, want false for a pre-content failure")
	}
	if res.status != wantStatus {
		res.body.Close()
		t.Fatalf("status = %d, want %d", res.status, wantStatus)
	}
	data, err := io.ReadAll(res.body)
	res.body.Close()
	if err != nil {
		t.Fatalf("read error body: %v", err)
	}
	raw := string(data)
	if strings.Contains(raw, "data:") || strings.Contains(raw, "[DONE]") || strings.Contains(raw, "chat.completion.chunk") {
		t.Fatalf("error body = %q, want a bare JSON object with no SSE frames", raw)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("error body %q is not JSON: %v", raw, err)
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("error body = %q, want top-level error object", raw)
	}
	if errObj["code"] != float64(wantStatus) {
		t.Errorf("error.code = %v, want %d (body %s)", errObj["code"], wantStatus, raw)
	}
	if errObj["type"] != "upstream_error" {
		t.Errorf("error.type = %v, want upstream_error", errObj["type"])
	}
	if msg, _ := errObj["message"].(string); !strings.Contains(msg, wantSubstr) {
		t.Errorf("error.message = %q, want it to contain %q", msg, wantSubstr)
	}
}

// assertStreamEndsErrorThenDone pins the post-commit failure
// contract on a raw SSE stream: the content frames, exactly one
// error frame carrying wantCode, and [DONE] as the final frame.
func assertStreamEndsErrorThenDone(t *testing.T, raw string, wantCode int, wantContent string) {
	t.Helper()
	frames := filterNonEmpty(strings.Split(raw, "\n\n"))
	if len(frames) == 0 {
		t.Fatalf("stream = %q, want chunks + error frame + [DONE]", raw)
	}
	if frames[len(frames)-1] != "data: [DONE]" {
		t.Fatalf("last frame = %q, want data: [DONE] (stream %q)", frames[len(frames)-1], raw)
	}
	if n := strings.Count(raw, "data: [DONE]"); n != 1 {
		t.Errorf("[DONE] count = %d, want exactly 1 (stream %q)", n, raw)
	}
	errFrames := 0
	var content strings.Builder
	for i, frame := range frames {
		if frame == "data: [DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &obj); err != nil {
			t.Fatalf("frame %d %q is not JSON: %v", i, frame, err)
		}
		if _, isErr := obj["error"]; isErr {
			errFrames++
			if obj["error"].(map[string]any)["code"] != float64(wantCode) {
				t.Errorf("error frame code = %v, want %d (frame %s)", obj["error"], wantCode, frame)
			}
			continue
		}
		ch := choiceOf(t, obj)
		delta, _ := ch["delta"].(map[string]any)
		if v, ok := delta["content"].(string); ok {
			content.WriteString(v)
		}
	}
	if errFrames != 1 {
		t.Errorf("error frames = %d, want exactly 1 (stream %q)", errFrames, raw)
	}
	if content.String() != wantContent {
		t.Errorf("streamed content = %q, want %q", content.String(), wantContent)
	}
}

func filterNonEmpty(in []string) []string {
	out := in[:0]
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func readWholeStream(t *testing.T, body io.ReadCloser) string {
	t.Helper()
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	return string(data)
}

func freeLimitErrorValue() map[string]any {
	return map[string]any{
		"name": "FreeUsageLimitError",
		"data": map[string]any{"message": "Free usage limit reached for this period"},
	}
}

// Event path, streaming, upstream quota-exhausted before any
// content: the provider must return 429 (not a 200 stream) with a
// JSON error body and no SSE frames — the router then fails over.
func TestStreamingPreContentFreeLimitReturns429JSON(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitSessionError(sid, freeLimitErrorValue())
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	assertJSONErrorBody(t, res, http.StatusTooManyRequests, "Free usage limit")
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Event path, streaming, failure AFTER content began: 200 commits,
// the partial delta flows, then exactly one error frame and [DONE].
func TestStreamingErrorAfterContentEmitsErrorFrameAndDone(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "partial ")
		f.emitSessionError(sid, freeLimitErrorValue())
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	if res.err != nil || !res.isStream || res.status != http.StatusOK {
		if res.body != nil {
			res.body.Close()
		}
		t.Fatalf("stream=%v status=%d err=%v, want committed 200 stream", res.isStream, res.status, res.err)
	}
	raw := readWholeStream(t, res.body)
	assertStreamEndsErrorThenDone(t, raw, http.StatusTooManyRequests, "partial ")
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Event path, streaming success with NO content at all: the
// terminal success commits the 200 (finish chunk + [DONE]).
func TestStreamingSuccessWithNoContentStillStreams(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitMessageUpdated(sid, "a1", "assistant", "stop")
		f.appendAssistant(sid, "")
		f.emitIdle(sid)
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	if res.err != nil || !res.isStream || res.status != http.StatusOK {
		if res.body != nil {
			res.body.Close()
		}
		t.Fatalf("stream=%v status=%d err=%v, want committed 200 stream", res.isStream, res.status, res.err)
	}
	raw := readWholeStream(t, res.body)
	if !strings.HasSuffix(strings.TrimSpace(raw), "data: [DONE]") {
		t.Fatalf("stream does not end with [DONE]: %q", raw)
	}
	if !strings.Contains(raw, `"finish_reason":"stop"`) {
		t.Fatalf("stream missing finish chunk: %q", raw)
	}
	if strings.Contains(raw, `"error"`) {
		t.Fatalf("successful empty stream contains an error frame: %q", raw)
	}
	assertBusDrained(t, p)
}

// Event path, budget expiry before any content (no idle, no
// delta): real 504 with a JSON body, no stream committed.
func TestStreamingBudgetExpiryBeforeContentReturns504JSON(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "400")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		// No delta, no idle: only the budget can end the turn.
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	assertJSONErrorBody(t, res, http.StatusGatewayTimeout, "timed out")
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Event path, budget expiry after a content delta: committed 200,
// then one 504 error frame and [DONE].
func TestStreamingBudgetExpiryAfterContentErrorFrameAndDone(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "600")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "partial")
		// No idle: budget expiry ends the turn.
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	if res.err != nil || !res.isStream || res.status != http.StatusOK {
		if res.body != nil {
			res.body.Close()
		}
		t.Fatalf("stream=%v status=%d err=%v, want committed 200 stream", res.isStream, res.status, res.err)
	}
	raw := readWholeStream(t, res.body)
	assertStreamEndsErrorThenDone(t, raw, http.StatusGatewayTimeout, "partial")
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Event path, prompt_async itself rejected (streaming caller): no
// stream was ever committed, so the prompt's real status comes back
// with a JSON body instead of a 200 SSE error frame.
func TestStreamingPromptAsyncFailureReturnsJSONStatus(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.promptAsyncStatus = http.StatusInternalServerError
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	assertJSONErrorBody(t, res, http.StatusInternalServerError, "prompt failed")
	assertBusDrained(t, p)
}

// Hybrid path, streaming, quota error before any content: real 429
// JSON body (the local 2.4.6-class service shape).
func TestHybridStreamingPreContentFreeLimitReturns429JSON(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 2*time.Second)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		f.emit(sid, "session.step.started", map[string]any{"assistantMessageID": "a1"})
		f.emitSessionError(sid, freeLimitErrorValue())
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	assertJSONErrorBody(t, res, http.StatusTooManyRequests, "Free usage limit")
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Hybrid path, streaming, blocking prompt non-2xx before content:
// real status (500 passthrough) with a JSON body.
func TestHybridStreamingPromptFailureReturns500JSON(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.mu.Lock()
	fake.syncPromptStatus = http.StatusInternalServerError
	fake.mu.Unlock()
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	assertJSONErrorBody(t, res, http.StatusInternalServerError, "prompt failed")
	waitFor(t, "abandoned fresh session deleted", func() bool {
		_, _, _, deletes := fake.snapshot()
		return len(deletes) == 1 && deletes[0] == "sess-1"
	})
	assertBusDrained(t, p)
}

// Hybrid path, streaming, session error after a content delta:
// committed 200, partial content, one error frame, [DONE].
func TestHybridStreamingErrorAfterContentErrorFrameAndDone(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 2*time.Second)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		f.emit(sid, "session.step.started", map[string]any{"assistantMessageID": "a1"})
		f.emit(sid, "session.text.delta", map[string]any{"assistantMessageID": "a1", "ordinal": float64(0), "delta": "partial "})
		f.emitSessionError(sid, freeLimitErrorValue())
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	if res.err != nil || !res.isStream || res.status != http.StatusOK {
		if res.body != nil {
			res.body.Close()
		}
		t.Fatalf("stream=%v status=%d err=%v, want committed 200 stream", res.isStream, res.status, res.err)
	}
	raw := readWholeStream(t, res.body)
	assertStreamEndsErrorThenDone(t, raw, http.StatusTooManyRequests, "partial ")
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Hybrid path, budget expiry while the blocking prompt is parked
// and no content arrived: real 504 JSON body, prompt drained, fresh
// session deleted.
func TestHybridStreamingBudgetExpiryBeforeContentReturns504JSON(t *testing.T) {
	shrinkEventSeams(t)
	shrinkTrailing(t, 100*time.Millisecond)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "400")
	srv, fake := newFakeEventService(t)
	fake.setPromptAsyncStatus(http.StatusNotFound)
	fake.syncPromptBlocking = true
	gate := make(chan struct{})
	var gateOnce sync.Once
	t.Cleanup(func() { gateOnce.Do(func() { close(gate) }) })
	fake.onSyncPrompt = func(f *fakeEventService, sid, text string) {
		<-gate // prompt parked until the test releases it
	}
	p := New("opencode-cli", srv.URL, "", nil)

	res := callStreaming(t, p, streamingReq())
	assertJSONErrorBody(t, res, http.StatusGatewayTimeout, "timed out")
	waitFor(t, "prompt request aborted by drain", func() bool { return fake.syncAborted.Load() >= 1 })
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	waitFor(t, "fresh session deleted", func() bool {
		_, _, _, deletes := fake.snapshot()
		return len(deletes) == 1 && deletes[0] == "sess-1"
	})
	assertBusDrained(t, p)
	gateOnce.Do(func() { close(gate) })
}

// Router integration: a combo whose first target fails streaming
// BEFORE content (real 429 now, not a 200 SSE error frame) must
// cascade to the second target, which serves the stream. Both
// targets are real opencodecli providers against fake services.
func TestRouterComboFailsOverOnStreamingPreContent429(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "8000")

	srvA, fakeA := newFakeEventService(t)
	fakeA.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitSessionError(sid, freeLimitErrorValue())
	}
	srvB, fakeB := newFakeEventService(t)

	pA := New("opencode-cli-streamfail-a", srvA.URL, "", nil)
	pB := New("opencode-cli-streamfail-b", srvB.URL, "", nil)

	r := router.NewRouter()
	r.RegisterProvider(pA)
	r.RegisterProvider(pB)
	r.RegisterCombo("stream-defer-failover-combo", "failover", []router.Target{
		{ProviderID: pA.ID(), Model: "opencode/hy4-flash-free"},
		{ProviderID: pB.ID(), Model: "opencode/hy4-flash-free"},
	})

	body, isStream, status, err := r.Execute(context.Background(), &providers.ChatRequest{
		Model:    "stream-defer-failover-combo",
		Messages: userMessages("hello"),
		Stream:   true,
	})
	if err != nil {
		if body != nil {
			body.Close()
		}
		t.Fatalf("Execute err = %v (status %d), want failover to second target", err, status)
	}
	if status != http.StatusOK || !isStream {
		body.Close()
		t.Fatalf("Execute status=%d isStream=%v, want 200 stream from second target", status, isStream)
	}
	raw := readWholeStream(t, body)
	if !strings.Contains(raw, "reply-1") {
		t.Fatalf("stream = %q, want reply-1 from the second target", raw)
	}
	if !strings.HasSuffix(strings.TrimSpace(raw), "data: [DONE]") {
		t.Fatalf("stream does not end with [DONE]: %q", raw)
	}
	if strings.Contains(raw, `"error"`) {
		t.Fatalf("failover stream contains an error frame: %q", raw)
	}
	if _, promptsA, _, _ := fakeA.snapshot(); len(promptsA) == 0 {
		t.Error("first target received no prompt; combo never tried it")
	}
	if _, promptsB, _, _ := fakeB.snapshot(); len(promptsB) != 1 {
		t.Errorf("second target prompts = %v, want exactly 1 (failover reached it)", promptsB)
	}
	assertBusDrained(t, pA)
	assertBusDrained(t, pB)
}
