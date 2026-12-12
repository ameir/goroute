package opencodecli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// fakeEventService is a scriptable stand-in for the v2 local service
// implementing GET /api/event (SSE, `data` framed like the real
// service), POST /api/session/{id}/prompt_async and the legacy
// synchronous /prompt + /wait + /message endpoints the poll fallback
// uses. Per-test onPrompt hooks script exactly which frames a turn
// emits; by default a turn echoes reply-N via the standard
// message.updated -> message.part.delta -> session.idle sequence.
//
// The /message handler honours order=asc&limit=N like the real
// service (first N rows), which is what makes the >200-row
// long-session test meaningful for the poll path.
type fakeEventService struct {
	mu          sync.Mutex
	nextID      int
	clock       float64
	sessions    map[string]*fakeSvcSession
	prompts     []fakePrompt // prompt_async posts
	syncPrompts []fakePrompt // legacy /prompt posts
	deletes     []string
	pollReplyN  int

	interrupts atomic.Int32

	bmu           sync.Mutex // serializes broadcasts (frame order)
	evtSeq        atomic.Int64
	streams       map[int]chan string
	streamSeq     int
	connCount     int
	firstStreamID int
	firstSent     int // frames delivered to the first stream
	droppedFirst  bool
	dropAfter     int // drop the first stream after this many broadcasts; 0 = never

	seq               int
	firstConnectedSeq int
	promptSeq         int

	eventStatus       int  // !=0: /api/event answers this status
	eventHang         bool // accept /api/event, never send anything
	readyByHeartbeat  bool // first frame is a `: heartbeat` comment
	connectedDelay    time.Duration
	promptAsyncStatus int // !=0: prompt_async answers this status, no script runs

	onPrompt func(f *fakeEventService, sessionID, text string)
}

func newFakeEventService(t *testing.T) (*httptest.Server, *fakeEventService) {
	t.Helper()
	f := &fakeEventService{
		sessions: make(map[string]*fakeSvcSession),
		streams:  make(map[int]chan string),
	}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	return srv, f
}

func (f *fakeEventService) nextSeqLocked() int {
	f.seq++
	return f.seq
}

func (f *fakeEventService) handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/api/session" && r.Method == http.MethodPost:
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("sess-%d", f.nextID)
		f.sessions[id] = &fakeSvcSession{}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	case path == "/api/event" && r.Method == http.MethodGet:
		f.handleEvent(w, r)
	case strings.HasPrefix(path, "/api/experimental/session/") && strings.HasSuffix(path, "/wait"):
		_ = json.NewEncoder(w).Encode(map[string]any{})
	case strings.HasPrefix(path, "/api/session/"):
		rest := strings.TrimPrefix(path, "/api/session/")
		parts := strings.Split(rest, "/")
		id := parts[0]
		if len(parts) == 1 {
			switch r.Method {
			case http.MethodDelete:
				f.mu.Lock()
				f.deletes = append(f.deletes, id)
				delete(f.sessions, id)
				f.mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case http.MethodGet:
				f.mu.Lock()
				_, ok := f.sessions[id]
				f.mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
			return
		}
		switch parts[1] {
		case "model":
			w.WriteHeader(http.StatusOK)
		case "prompt_async":
			f.handlePromptAsync(w, r, id)
		case "prompt":
			f.handleSyncPrompt(w, r, id)
		case "interrupt":
			f.interrupts.Add(1)
			w.WriteHeader(http.StatusOK)
		case "message":
			f.handleMessage(w, r, id)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeEventService) handleEvent(w http.ResponseWriter, r *http.Request) {
	if f.eventStatus != 0 {
		w.WriteHeader(f.eventStatus)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	if f.eventHang {
		<-r.Context().Done()
		return
	}
	ch := make(chan string, 256)
	f.mu.Lock()
	f.streamSeq++
	myID := f.streamSeq
	f.streams[myID] = ch
	f.connCount++
	if f.firstStreamID == 0 {
		f.firstStreamID = myID
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.streams, myID)
		f.mu.Unlock()
	}()

	if f.connectedDelay > 0 {
		select {
		case <-time.After(f.connectedDelay):
		case <-r.Context().Done():
			return
		}
	}
	f.mu.Lock()
	if f.firstConnectedSeq == 0 {
		f.firstConnectedSeq = f.nextSeqLocked()
	}
	f.mu.Unlock()
	if f.readyByHeartbeat {
		_, _ = fmt.Fprint(w, ": heartbeat\n\n")
	} else {
		_, _ = fmt.Fprint(w, "data: {\"id\":\"evt_conn\",\"type\":\"server.connected\",\"data\":{\"stream\":\"test-stream\"}}\n\n")
	}
	flusher.Flush()
	for {
		select {
		case frame, open := <-ch:
			if !open {
				return
			}
			_, _ = fmt.Fprint(w, frame)
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// broadcast delivers one SSE frame to every connected event stream.
func (f *fakeEventService) broadcast(frame string) {
	f.bmu.Lock()
	defer f.bmu.Unlock()
	f.mu.Lock()
	targets := make([]chan string, 0, len(f.streams))
	for id, ch := range f.streams {
		targets = append(targets, ch)
		_ = id
	}
	f.mu.Unlock()
	for _, ch := range targets {
		select {
		case ch <- frame:
		default: // >256 queued frames: never in these tests
		}
	}
	if f.dropAfter > 0 && !f.droppedFirst {
		f.mu.Lock()
		f.firstSent++
		if f.firstSent >= f.dropAfter {
			f.droppedFirst = true
			ch := f.streams[f.firstStreamID]
			delete(f.streams, f.firstStreamID)
			f.mu.Unlock()
			if ch != nil {
				close(ch)
			}
			f.mu.Lock()
			f.dropAfter = 0 // only the first stream is ever dropped
			f.mu.Unlock()
		} else {
			f.mu.Unlock()
		}
	}
}

func (f *fakeEventService) emit(sessionID, typ string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	if _, ok := data["sessionID"]; !ok {
		data["sessionID"] = sessionID
	}
	frame := map[string]any{
		"id":   fmt.Sprintf("evt_%d", f.evtSeq.Add(1)),
		"type": typ,
		"data": data,
	}
	eb, _ := json.Marshal(frame)
	f.broadcast("data: " + string(eb) + "\n\n")
}

func (f *fakeEventService) emitMessageUpdated(sessionID, msgID, role, finish string) {
	info := map[string]any{"id": msgID, "role": role, "sessionID": sessionID}
	if finish != "" {
		info["finish"] = finish
	}
	f.emit(sessionID, "message.updated", map[string]any{"info": info})
}

func (f *fakeEventService) emitPartDelta(sessionID, msgID, partID, field, delta string) {
	f.emit(sessionID, "message.part.delta", map[string]any{
		"messageID": msgID, "partID": partID, "field": field, "delta": delta,
	})
}

func (f *fakeEventService) emitPartUpdated(sessionID, msgID, partID, ptype, text string) {
	f.emit(sessionID, "message.part.updated", map[string]any{
		"part": map[string]any{"id": partID, "type": ptype, "text": text, "messageID": msgID, "sessionID": sessionID},
	})
}

func (f *fakeEventService) emitIdle(sessionID string) {
	f.emit(sessionID, "session.idle", map[string]any{})
}

func (f *fakeEventService) emitSessionError(sessionID string, errVal any) {
	f.emit(sessionID, "session.error", map[string]any{"error": errVal})
}

// appendAssistant records an assistant row on the session (message
// list realism for sessionExists / the long-session test).
func (f *fakeEventService) appendAssistant(sessionID, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock += 1000
	if s, ok := f.sessions[sessionID]; ok {
		s.messages = append(s.messages, fakeSvcMessage{msgType: "assistant", created: f.clock, text: text})
	}
}

// emitAssistantTurn scripts a complete simple turn: assistant
// message.updated, one text delta, finish update, session.idle.
func (f *fakeEventService) emitAssistantTurn(sessionID, msgID, text, finish string) {
	f.emitMessageUpdated(sessionID, msgID, "assistant", "")
	f.emitPartDelta(sessionID, msgID, "p-"+msgID, "text", text)
	if finish != "" {
		f.emitMessageUpdated(sessionID, msgID, "assistant", finish)
	}
	f.appendAssistant(sessionID, text)
	f.emitIdle(sessionID)
}

func (f *fakeEventService) handlePromptAsync(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if f.promptAsyncStatus != 0 {
		w.WriteHeader(f.promptAsyncStatus)
		_, _ = w.Write([]byte("prompt_async boom"))
		return
	}
	f.mu.Lock()
	s, ok := f.sessions[id]
	f.prompts = append(f.prompts, fakePrompt{sessionID: id, text: body.Text})
	f.promptSeq = f.nextSeqLocked()
	script := f.onPrompt
	if ok {
		f.clock += 1000
		s.messages = append(s.messages, fakeSvcMessage{msgType: "user", created: f.clock, text: body.Text})
	}
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if script != nil {
		go script(f, id, body.Text)
	} else {
		go func() {
			f.mu.Lock()
			f.pollReplyN++
			n := f.pollReplyN
			f.mu.Unlock()
			f.emitAssistantTurn(id, fmt.Sprintf("a-%d", n), fmt.Sprintf("reply-%d", n), "stop")
		}()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeEventService) handleSyncPrompt(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.syncPrompts = append(f.syncPrompts, fakePrompt{sessionID: id, text: body.Text})
	f.clock += 1000
	s.messages = append(s.messages, fakeSvcMessage{msgType: "user", created: f.clock, text: body.Text})
	f.pollReplyN++
	f.clock += 1000
	s.messages = append(s.messages, fakeSvcMessage{msgType: "assistant", created: f.clock, text: fmt.Sprintf("reply-%d", f.pollReplyN)})
	w.WriteHeader(http.StatusOK)
}

func (f *fakeEventService) handleMessage(w http.ResponseWriter, r *http.Request, id string) {
	f.mu.Lock()
	s, ok := f.sessions[id]
	var msgs []fakeSvcMessage
	if ok {
		msgs = append(msgs, s.messages...)
	}
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if lim := r.URL.Query().Get("limit"); lim != "" {
		if n, err := strconv.Atoi(lim); err == nil && n >= 0 && n < len(msgs) {
			msgs = msgs[:n]
		}
	}
	data := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		data = append(data, map[string]any{
			"type":    m.msgType,
			"time":    map[string]any{"created": m.created},
			"content": []map[string]any{{"type": "text", "text": m.text}},
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (f *fakeEventService) snapshot() (creates int, prompts []fakePrompt, syncPrompts []fakePrompt, deletes []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nextID, append([]fakePrompt(nil), f.prompts...), append([]fakePrompt(nil), f.syncPrompts...), append([]string(nil), f.deletes...)
}

func (f *fakeEventService) seqs() (connected, prompt int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.firstConnectedSeq, f.promptSeq
}

func (f *fakeEventService) connCountLocked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connCount
}

// padMessages appends n filler rows to a session (long-session test).
func (f *fakeEventService) padMessages(sessionID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessions[sessionID]
	for i := 0; i < n; i++ {
		f.clock += 1000
		s.messages = append(s.messages, fakeSvcMessage{msgType: "assistant", created: f.clock, text: "padding"})
	}
}

func shrinkEventSeams(t *testing.T) {
	t.Helper()
	oldReady := eventReadyTimeout()
	oldBackoff := eventBackoffFn.Load()
	setEventReadyTimeout(250 * time.Millisecond)
	eventBackoffFn.Store(func(int) time.Duration { return 10 * time.Millisecond })
	t.Cleanup(func() {
		setEventReadyTimeout(oldReady)
		eventBackoffFn.Store(oldBackoff)
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func assertBusDrained(t *testing.T, p *Provider) {
	t.Helper()
	bus := p.events()
	waitFor(t, "event bus to drain (no subscribers, loop stopped)", func() bool {
		return bus.subscriberCount() == 0 && !bus.running()
	})
}

func eventChatBody(t *testing.T, p *Provider, req *providers.ChatRequest) map[string]any {
	t.Helper()
	body := cliMustCall(t, p, req)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode chat.completion: %v (body %s)", err, body)
	}
	return m
}

func choiceOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	choices, ok := m["choices"].([]any)
	if !ok || len(choices) != 1 {
		t.Fatalf("choices = %v, want exactly one choice", m["choices"])
	}
	ch, _ := choices[0].(map[string]any)
	return ch
}

// Normal event turn (non-streaming): subscribe-before-prompt,
// deltas + a part snapshot aggregated exactly once, reasoning kept,
// user-prompt echo excluded, idle terminates with finish=stop.
func TestEventTurnNonStreamingAggregates(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		// Echoed user prompt frames must never leak into the reply.
		f.emitMessageUpdated(sid, "u1", "user", "")
		f.emitPartUpdated(sid, "u1", "up1", "text", "user prompt echo")
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "Hel")
		f.emitPartDelta(sid, "u1", "up1", "text", "leak")
		f.emitPartDelta(sid, "a1", "r1", "reasoning", "think")
		// Snapshot growth forwards only the unseen tail.
		f.emitPartUpdated(sid, "a1", "p1", "text", "Hello")
		f.emitMessageUpdated(sid, "a1", "assistant", "stop")
		f.appendAssistant(sid, "Hello")
		f.emitIdle(sid)
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	if m["object"] != "chat.completion" {
		t.Fatalf("object = %v, want chat.completion", m["object"])
	}
	ch := choiceOf(t, m)
	msg, _ := ch["message"].(map[string]any)
	if msg["content"] != "Hello" {
		t.Fatalf("content = %v, want %q (deltas + snapshot suffix, no user echo/leak)", msg["content"], "Hello")
	}
	if msg["reasoning_content"] != "think" {
		t.Fatalf("reasoning_content = %v, want think", msg["reasoning_content"])
	}
	if ch["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %v, want stop", ch["finish_reason"])
	}
	_, prompts, syncPrompts, _ := fake.snapshot()
	if len(prompts) != 1 || prompts[0].text != "hello" || len(syncPrompts) != 0 {
		t.Fatalf("prompts=%v syncPrompts=%v, want one prompt_async post only", prompts, syncPrompts)
	}
	if n := fake.interrupts.Load(); n != 0 {
		t.Errorf("successful turn must not interrupt, got %d", n)
	}
	assertBusDrained(t, p)
}

// Streaming event turn: deltas reach the caller incrementally
// (first chunk readable before session.idle is emitted), chunk
// sequence is role/content/reasoning/finish+[DONE].
func TestEventTurnStreamingForwardsIncrementally(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "10000")
	srv, fake := newFakeEventService(t)
	gate := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "Hel")
		once.Do(func() { close(entered) })
		<-gate // hold the turn open: idle not yet emitted
		f.emitPartDelta(sid, "a1", "p1", "text", "lo ")
		f.emitPartUpdated(sid, "a1", "p1", "text", "Hello world")
		f.emitPartDelta(sid, "a1", "r1", "reasoning", "think")
		f.emitMessageUpdated(sid, "a1", "assistant", "stop")
		f.appendAssistant(sid, "Hello world")
		f.emitIdle(sid)
	}
	p := New("opencode-cli", srv.URL, "", nil)

	type callResult struct {
		body     io.ReadCloser
		isStream bool
		err      error
	}
	resCh := make(chan callResult, 1)
	go func() {
		body, isStream, _, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
			Model: "opencode/hy4-flash-free", Messages: userMessages("hello"), Stream: true,
		})
		resCh <- callResult{body, isStream, err}
	}()
	var res callResult
	select {
	case res = <-resCh:
	case <-time.After(3 * time.Second):
		t.Fatal("streaming ChatCompletion did not return promptly (must not block until idle)")
	}
	if res.err != nil || !res.isStream {
		t.Fatalf("ChatCompletion stream=%v err=%v", res.isStream, res.err)
	}
	<-entered
	br := bufio.NewReader(res.body)

	readFrame := func() string {
		frameCh := make(chan string, 1)
		go func() {
			var sb strings.Builder
			for {
				line, err := br.ReadString('\n')
				sb.WriteString(line)
				if err != nil || line == "\n" {
					break
				}
			}
			frameCh <- sb.String()
		}()
		select {
		case fr := <-frameCh:
			return fr
		case <-time.After(3 * time.Second):
			t.Fatal("timed out reading SSE frame")
			return ""
		}
	}

	// First chunk must arrive while the turn is still gated (no idle).
	first := readFrame()
	if !strings.Contains(first, `"content":"Hel"`) || !strings.Contains(first, `"role":"assistant"`) {
		t.Fatalf("first frame = %q, want role+Hel chunk before idle", first)
	}
	close(gate)
	rest, err := io.ReadAll(res.body)
	res.body.Close()
	if err != nil {
		t.Fatalf("read rest of stream: %v", err)
	}
	all := first + string(rest)
	var content, reasoning strings.Builder
	var finish any
	sawDone := false
	for _, frame := range strings.Split(all, "\n\n") {
		frame = strings.TrimSpace(frame)
		if frame == "" {
			continue
		}
		if frame == "data: [DONE]" {
			sawDone = true
			continue
		}
		if !strings.HasPrefix(frame, "data: ") {
			t.Fatalf("bad SSE frame %q", frame)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &obj); err != nil {
			t.Fatalf("decode chunk %q: %v", frame, err)
		}
		if obj["object"] != "chat.completion.chunk" {
			t.Fatalf("chunk object = %v, want chat.completion.chunk (frame %s)", obj["object"], frame)
		}
		ch := choiceOf(t, obj)
		delta, _ := ch["delta"].(map[string]any)
		if v, ok := delta["content"].(string); ok {
			content.WriteString(v)
		}
		if v, ok := delta["reasoning_content"].(string); ok {
			reasoning.WriteString(v)
		}
		if ch["finish_reason"] != nil {
			finish = ch["finish_reason"]
		}
	}
	if content.String() != "Hello world" {
		t.Fatalf("concatenated content = %q, want %q", content.String(), "Hello world")
	}
	if reasoning.String() != "think" {
		t.Fatalf("concatenated reasoning = %q, want think", reasoning.String())
	}
	if finish != "stop" {
		t.Fatalf("final finish_reason = %v, want stop", finish)
	}
	if !sawDone {
		t.Fatal("stream did not end with [DONE]")
	}
	assertBusDrained(t, p)
}

// Ready gating: prompt_async must not be posted before the event
// stream signals live (server.connected after a delay).
func TestEventReadyGatesPrompt(t *testing.T) {
	shrinkEventSeams(t)
	setEventReadyTimeout(2 * time.Second) // the delayed connected frame must win the race
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.connectedDelay = 250 * time.Millisecond
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "reply-1" {
		t.Fatalf("content = %v, want reply-1", msg["content"])
	}
	connectedSeq, promptSeq := fake.seqs()
	if connectedSeq == 0 || promptSeq == 0 || promptSeq < connectedSeq {
		t.Fatalf("prompt_seq=%d connected_seq=%d: prompt posted before stream live", promptSeq, connectedSeq)
	}
	assertBusDrained(t, p)
}

// Ready via first heartbeat comment (no server.connected frame).
func TestEventReadyByHeartbeat(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.readyByHeartbeat = true
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "reply-1" {
		t.Fatalf("content = %v, want reply-1 via heartbeat-ready stream", msg["content"])
	}
	assertBusDrained(t, p)
}

// The point of the change: a long-lived reused session with >200
// message rows (the poll's limit=200 window would miss the new
// reply entirely) still returns the correct new reply via events,
// and delta reuse still posts only the delta.
func TestEventLongSessionBeyondPollWindow(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	eventChatBody(t, p, cliReq(userMessages("hello")))
	fake.padMessages("sess-1", 250)

	m := eventChatBody(t, p, cliReq(userMessages("hello", "again")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "reply-2" {
		t.Fatalf("content = %v, want reply-2 (new turn beyond the 200-row poll window)", msg["content"])
	}
	creates, prompts, _, _ := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want 1 (delta hit on the long session)", creates)
	}
	want := []string{"sess-1:hello", "sess-1:again"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v (delta only on the hit)", got, want)
	}
	assertBusDrained(t, p)
}

// session.error mid-turn: error surfaces (no partial success), the
// session is interrupted exactly once, subscription released.
func TestEventSessionErrorSurfaces(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "partial ")
		f.emitSessionError(sid, map[string]any{"message": "boom failed"})
	}
	p := New("opencode-cli", srv.URL, "", nil)

	body, _, status, err := p.ChatCompletion(context.Background(), cliReq(userMessages("hello")))
	if body != nil {
		body.Close()
		t.Fatal("session.error must not return a (partial success) body")
	}
	if err == nil || !strings.Contains(err.Error(), "boom failed") {
		t.Fatalf("err = %v, want the session.error surfaced", err)
	}
	if status != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", status)
	}
	waitFor(t, "exactly one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Stream drops mid-turn: bus reconnects (bounded backoff) and the
// restarted stream still delivers the rest of the turn to idle.
func TestEventStreamDropReconnects(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "10000")
	srv, fake := newFakeEventService(t)
	// Drop the first stream after the 2nd broadcast (message.updated
	// + first delta), i.e. genuinely mid-turn.
	fake.dropAfter = 2
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "Hello ")
		// Wait until the bus has reconnected before emitting more,
		// so nothing is broadcast into the void.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if f.connCountLocked() >= 2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		f.emitPartDelta(sid, "a1", "p1", "text", "world")
		f.emitMessageUpdated(sid, "a1", "assistant", "stop")
		f.appendAssistant(sid, "Hello world")
		f.emitIdle(sid)
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "Hello world" {
		t.Fatalf("content = %v, want %q across the reconnect", msg["content"], "Hello world")
	}
	if n := fake.connCountLocked(); n < 2 {
		t.Errorf("event connections = %d, want >=2 (reconnect after drop)", n)
	}
	assertBusDrained(t, p)
}

// Ready never fires: the turn fails fast (ready timeout, well
// within budget), interrupts, unsubscribes, never posts the prompt,
// and the abandoned fresh session is deleted.
func TestEventReadyNeverFiresFails(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")
	srv, fake := newFakeEventService(t)
	fake.eventHang = true
	p := New("opencode-cli", srv.URL, "", nil)

	start := time.Now()
	_, _, status, err := p.ChatCompletion(context.Background(), cliReq(userMessages("hello")))
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "event stream not ready") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want event-stream-not-ready wrapping DeadlineExceeded", err)
	}
	if status != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", status)
	}
	if elapsed > 3*time.Second {
		t.Errorf("ready-never-fires took %s, want ready timeout (~250ms)", elapsed)
	}
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	_, prompts, _, deletes := fake.snapshot()
	if len(prompts) != 0 {
		t.Errorf("prompt_async posts = %v, want none (prompt gated on ready)", prompts)
	}
	if len(deletes) != 1 || deletes[0] != "sess-1" {
		t.Errorf("deletes = %v, want [sess-1] abandoned fresh session deleted", deletes)
	}
	assertBusDrained(t, p)
}

// No session.idle: deltas arrive but the turn never terminates, so
// the generation budget watchdog fires, interrupts, unsubscribes.
func TestEventNoIdleFailsWithinBudget(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "400")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "never ends")
	}
	p := New("opencode-cli", srv.URL, "", nil)

	start := time.Now()
	_, _, status, err := p.ChatCompletion(context.Background(), cliReq(userMessages("hello")))
	elapsed := time.Since(start)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "generation timed out") {
		t.Fatalf("err = %v, want generation-timeout shape", err)
	}
	if status != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", status)
	}
	if elapsed > 3*time.Second {
		t.Errorf("no-idle turn took %s, want ~400ms budget", elapsed)
	}
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Caller cancellation mid-turn: interrupt + unsubscribe, and the
// 502/context.Canceled shape (router stops the cascade).
func TestEventCancelInterruptsAndUnsubscribes(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "60000")
	srv, fake := newFakeEventService(t)
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitMessageUpdated(sid, "a1", "assistant", "")
		f.emitPartDelta(sid, "a1", "p1", "text", "stuck")
		<-gate
	}
	p := New("opencode-cli", srv.URL, "", nil)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	_, _, status, err := p.ChatCompletion(ctx, cliReq(userMessages("hello")))
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want wrapping context.Canceled", err)
	}
	if status != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 for parent cancellation", status)
	}
	waitFor(t, "one interrupt", func() bool { return fake.interrupts.Load() == 1 })
	assertBusDrained(t, p)
}

// Two concurrent turns on different sessions share one event stream
// and fan out correctly (no cross-talk).
func TestEventConcurrentSessionsFanOut(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "10000")
	srv, fake := newFakeEventService(t)
	arrived := make(chan string, 4)
	release := make(chan struct{})
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		arrived <- text
		<-release // both prompts in flight before either turn emits
		f.emitAssistantTurn(sid, "a-"+sid, "echo:"+text, "stop")
	}
	p := New("opencode-cli", srv.URL, "", nil)

	type result struct {
		text string
		err  error
	}
	turn := func(conv, text string) result {
		req := cliReq(userMessages(text))
		req.SessionID = conv
		body, status, err := cliCall(p, req)
		if err != nil {
			return result{"", fmt.Errorf("status %d: %w", status, err)}
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			return result{"", err}
		}
		msg, _ := choiceOf(t, m)["message"].(map[string]any)
		s, _ := msg["content"].(string)
		return result{s, nil}
	}
	resA := make(chan result, 1)
	resB := make(chan result, 1)
	go func() { resA <- turn("conv-a", "alpha") }()
	go func() { resB <- turn("conv-b", "beta") }()
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case txt := <-arrived:
			seen[txt] = true
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent prompts never both arrived")
		}
	}
	if !seen["alpha"] || !seen["beta"] {
		t.Fatalf("arrived prompts = %v, want alpha+beta", seen)
	}
	if n := fake.connCountLocked(); n != 1 {
		t.Errorf("event connections while both turns in flight = %d, want exactly 1 shared stream", n)
	}
	close(release)
	ra, rb := <-resA, <-resB
	if ra.err != nil || ra.text != "echo:alpha" {
		t.Fatalf("conv-a = %q err=%v, want echo:alpha", ra.text, ra.err)
	}
	if rb.err != nil || rb.text != "echo:beta" {
		t.Fatalf("conv-b = %q err=%v, want echo:beta", rb.text, rb.err)
	}
	creates, _, _, _ := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (one session per conversation)", creates)
	}
	assertBusDrained(t, p)
}

// Per-conversation serialization still holds on the event path: a
// second turn of the same conversation waits, then becomes a delta
// hit collecting only the new turn's events.
func TestEventSameConversationSerialized(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "10000")
	srv, fake := newFakeEventService(t)
	entered := make(chan struct{})
	gate := make(chan struct{})
	var promptN atomic.Int32
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		n := promptN.Add(1)
		if n == 1 {
			reply := "reply-1"
			f.emitMessageUpdated(sid, "a1", "assistant", "")
			f.emitPartDelta(sid, "a1", "p1", "text", reply)
			close(entered)
			<-gate // turn 1 held open before idle
			f.appendAssistant(sid, reply)
			f.emitIdle(sid)
			return
		}
		f.emitAssistantTurn(sid, "a2", "reply-2", "stop")
	}
	p := New("opencode-cli", srv.URL, "", nil)

	type result struct {
		body string
		err  error
	}
	turn := func(texts ...string) result {
		body, _, err := cliCall(p, cliReq(userMessages(texts...)))
		return result{body, err}
	}
	res1 := make(chan result, 1)
	go func() { res1 <- turn("hello") }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 never reached the fake service")
	}
	res2 := make(chan result, 1)
	go func() { res2 <- turn("hello", "again") }()
	time.Sleep(300 * time.Millisecond)
	_, prompts, _, _ := fake.snapshot()
	if len(prompts) != 1 {
		t.Fatalf("while turn 1 in flight: prompts=%v, want exactly 1 (turn 2 waiting on the conversation lock)", prompts)
	}
	close(gate)
	r1, r2 := <-res1, <-res2
	if r1.err != nil || !strings.Contains(r1.body, "reply-1") {
		t.Fatalf("turn 1 = %q err=%v, want reply-1", r1.body, r1.err)
	}
	if r2.err != nil || !strings.Contains(r2.body, "reply-2") || strings.Contains(r2.body, "reply-1") {
		t.Fatalf("turn 2 = %q err=%v, want only reply-2 (delta hit, new events only)", r2.body, r2.err)
	}
	creates, prompts, _, _ := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want 1", creates)
	}
	want := []string{"sess-1:hello", "sess-1:again"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v", got, want)
	}
	assertBusDrained(t, p)
}

// finish=length in the final assistant update maps to
// finish_reason=length (non-streaming shape preserved).
func TestEventFinishReasonLength(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.onPrompt = func(f *fakeEventService, sid, text string) {
		f.emitAssistantTurn(sid, "a1", "truncated", "length")
	}
	p := New("opencode-cli", srv.URL, "", nil)

	m := eventChatBody(t, p, cliReq(userMessages("hello")))
	ch := choiceOf(t, m)
	if ch["finish_reason"] != "length" {
		t.Fatalf("finish_reason = %v, want length", ch["finish_reason"])
	}
	assertBusDrained(t, p)
}

// /api/event 404 (service too old): both turns fall back to the
// legacy prompt+/wait+poll path, with exactly one log line total.
func TestEventUnavailableFallsBackToPoll(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.eventStatus = http.StatusNotFound
	p := New("opencode-cli", srv.URL, "", nil)

	var logBuf strings.Builder
	var logMu sync.Mutex
	oldLog := log.Writer()
	log.SetOutput(&lockedWriter{&logMu, &logBuf})
	defer log.SetOutput(oldLog)

	body1 := cliMustCall(t, p, cliReq(userMessages("hello")))
	if !strings.Contains(body1, "reply-1") {
		t.Fatalf("fallback turn 1 body = %s, want reply-1 via poll", body1)
	}
	assertBusDrained(t, p)
	body2 := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
	if !strings.Contains(body2, "reply-2") || strings.Contains(body2, "reply-1") {
		t.Fatalf("fallback turn 2 body = %s, want only reply-2 via poll baselines", body2)
	}
	assertBusDrained(t, p)

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if n := strings.Count(logs, "falling back to message poll"); n != 1 {
		t.Fatalf("fallback logged %d times, want exactly once (log: %q)", n, logs)
	}
	_, prompts, syncPrompts, _ := fake.snapshot()
	if len(prompts) != 0 || len(syncPrompts) != 2 {
		t.Fatalf("prompt_async=%v sync /prompt=%v, want fallback to use /prompt twice", prompts, syncPrompts)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// Frame normalization: v1 `properties` and v2 `data` shapes both
// resolve type + session id.
func TestParseEventFrameShapes(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		typ     string
		session string
	}{
		{"v2 data", `{"id":"evt_1","type":"session.idle","data":{"sessionID":"s1"}}`, "session.idle", "s1"},
		{"v1 properties", `{"type":"message.part.delta","properties":{"sessionID":"s2","delta":"x"}}`, "message.part.delta", "s2"},
		{"v2 nested part", `{"type":"message.part.updated","data":{"part":{"id":"p1","sessionID":"s3","messageID":"m1"}}}`, "message.part.updated", "s3"},
		{"v2 nested info", `{"type":"message.updated","data":{"info":{"id":"m1","role":"assistant","sessionID":"s4"}}}`, "message.updated", "s4"},
		{"connected", `{"id":"evt_9","type":"server.connected","data":{"stream":"u"}}`, "server.connected", ""},
		{"sessionId camel", `{"type":"session.error","data":{"sessionId":"s5","error":{"message":"x"}}}`, "session.error", "s5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &m); err != nil {
				t.Fatal(err)
			}
			fr := parseEventFrame(m)
			if fr.Type != tc.typ || fr.SessionID != tc.session {
				t.Errorf("parse = (%q,%q), want (%q,%q)", fr.Type, fr.SessionID, tc.typ, tc.session)
			}
		})
	}
}

// Collector gating in isolation: user parts never contribute, an
// assistant delta arriving before its message.updated still counts
// (when no assistant is known yet and the message is not a known
// user message), and snapshot text wins over the delta transcript.
func TestTurnCollectorGating(t *testing.T) {
	var textDeltas []string
	c := newTurnCollector(func(s string) { textDeltas = append(textDeltas, s) }, nil)
	feed := func(typ string, payload map[string]any) {
		c.handle(eventFrame{Type: typ, Payload: payload, SessionID: "s"})
	}
	feed("message.updated", map[string]any{"info": map[string]any{"id": "u1", "role": "user"}})
	feed("message.part.updated", map[string]any{"part": map[string]any{"id": "up", "type": "text", "text": "prompt echo", "messageID": "u1"}})
	feed("message.part.delta", map[string]any{"messageID": "a1", "partID": "p1", "field": "text", "delta": "early-"})
	feed("message.updated", map[string]any{"info": map[string]any{"id": "a1", "role": "assistant", "finish": "stop"}})
	feed("message.part.delta", map[string]any{"messageID": "u1", "partID": "up", "field": "text", "delta": "leak"})
	feed("message.part.updated", map[string]any{"part": map[string]any{"id": "p1", "type": "text", "text": "early-final", "messageID": "a1"}})
	text, _, finish := c.result()
	if text != "early-final" {
		t.Fatalf("text = %q, want snapshot %q (user echo excluded, no dup)", text, "early-final")
	}
	if finish != "stop" {
		t.Fatalf("finish = %q, want stop", finish)
	}
	joined := strings.Join(textDeltas, "")
	if joined != "early-final" {
		t.Fatalf("forwarded deltas = %q, want %q exactly once", joined, "early-final")
	}
}

// prompt_async rejected (e.g. the session 404s between the exists
// check and the prompt): today's prompt-failed error shape, the
// abandoned fresh session deleted, nothing stored for reuse.
func TestEventPromptAsyncFailure(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.promptAsyncStatus = http.StatusInternalServerError
	p := New("opencode-cli", srv.URL, "", nil)

	_, _, status, err := p.ChatCompletion(context.Background(), cliReq(userMessages("hello")))
	if err == nil || !strings.Contains(err.Error(), "prompt failed") {
		t.Fatalf("err = %v, want prompt-failed shape", err)
	}
	if status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 (prompt status passthrough)", status)
	}
	waitFor(t, "abandoned session deleted", func() bool {
		_, _, _, deletes := fake.snapshot()
		return len(deletes) == 1 && deletes[0] == "sess-1"
	})
	assertBusDrained(t, p)

	// Nothing was recorded: the next turn mints a fresh session.
	fake.mu.Lock()
	fake.promptAsyncStatus = 0
	fake.mu.Unlock()
	m := eventChatBody(t, p, cliReq(userMessages("hello", "again")))
	msg, _ := choiceOf(t, m)["message"].(map[string]any)
	if msg["content"] != "reply-1" {
		t.Fatalf("content = %v, want reply-1 from the fresh session", msg["content"])
	}
	creates, _, _, _ := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (failed prompt left nothing stored)", creates)
	}
	assertBusDrained(t, p)
}
