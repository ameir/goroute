package opencodecli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/sessionstore"
)

// fakeOpenCodeService is a scriptable in-memory stand-in for the local
// OpenCode service's session API. Sessions accumulate user/assistant
// messages with strictly increasing created times (ms, +1000 per
// message), so watermark-based reply extraction on reused sessions is
// exercised for real: a second turn's poll list contains the first
// turn's reply, which must be ignored.
type fakePrompt struct {
	sessionID string
	text      string
}

type fakeSvcMessage struct {
	msgType string
	created float64
	text    string
	// finish and completed mark a completed assistant row, as the
	// real service writes them when a row finishes. Both zero on a
	// partial (mid-turn) row. The hybrid safety net resolves a
	// turn only on a complete row.
	finish    string
	completed float64
}

type fakeSvcSession struct {
	messages []fakeSvcMessage
	model    string
}

type fakeOpenCodeService struct {
	mu        sync.Mutex
	nextID    int
	replies   int
	clock     float64
	sessions  map[string]*fakeSvcSession
	creates   int
	deletes   []string
	prompts   []fakePrompt
	inFlight  int
	maxFlight int

	// failNextPrompt makes the next prompt POST fail 500 before
	// anything is recorded (an unaccepted prompt).
	failNextPrompt bool

	// modelCalls records every model-selection POST as
	// "sessionID=providerID/id", in order. failModelSpec (e.g.
	// "opencode/model-b") makes the first matching selection fail 500
	// without changing the session's model (later ones succeed, so a
	// fallback fresh session can still select the same model).
	// failAllModelSpec instead makes EVERY matching selection fail
	// 500, including a fallback fresh session's selection.
	modelCalls       []string
	failModelSpec    string
	failAllModelSpec string
	modelFailUsed    bool

	// Prompt blocking hook for the concurrency test: when armed, each
	// prompt announces itself on entered and parks until release is
	// closed.
	blockArmed bool
	entered    chan string
	release    chan struct{}
}

func newFakeOpenCodeService(t *testing.T) (*httptest.Server, *fakeOpenCodeService) {
	t.Helper()
	f := &fakeOpenCodeService{
		sessions: make(map[string]*fakeSvcSession),
		entered:  make(chan string, 16),
		release:  make(chan struct{}),
	}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	return srv, f
}

func (f *fakeOpenCodeService) handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/api/session" && r.Method == http.MethodPost:
		f.mu.Lock()
		f.nextID++
		f.creates++
		id := fmt.Sprintf("sess-%d", f.nextID)
		f.sessions[id] = &fakeSvcSession{}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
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
			var body struct {
				Model struct {
					ProviderID string `json:"providerID"`
					ID         string `json:"id"`
				} `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			spec := body.Model.ProviderID + "/" + body.Model.ID
			f.mu.Lock()
			f.modelCalls = append(f.modelCalls, id+"="+spec)
			failOnce := f.failModelSpec != "" && spec == f.failModelSpec && !f.modelFailUsed
			if failOnce {
				f.modelFailUsed = true
			}
			fail := failOnce || (f.failAllModelSpec != "" && spec == f.failAllModelSpec)
			if !fail {
				if s, ok := f.sessions[id]; ok {
					s.model = spec
				}
			}
			f.mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("model boom"))
				return
			}
			w.WriteHeader(http.StatusOK)
		case "prompt":
			f.handlePrompt(w, r, id)
		case "interrupt":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"interrupted": true})
		case "message":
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
			// Honour order/limit like the real service: sort
			// first (desc = newest first), then take the
			// first N. An asc&limit=200 read of a long
			// session therefore truncates its newest rows,
			// exactly as in production pre-fix.
			if r.URL.Query().Get("order") == "desc" {
				for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
					msgs[i], msgs[j] = msgs[j], msgs[i]
				}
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
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeOpenCodeService) handlePrompt(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	f.mu.Lock()
	if f.failNextPrompt {
		f.failNextPrompt = false
		f.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("prompt boom"))
		return
	}
	f.inFlight++
	if f.inFlight > f.maxFlight {
		f.maxFlight = f.inFlight
	}
	f.prompts = append(f.prompts, fakePrompt{sessionID: id, text: body.Text})
	armed := f.blockArmed
	f.mu.Unlock()

	if armed {
		select {
		case f.entered <- body.Text:
		default:
		}
		select {
		case <-f.release:
		case <-r.Context().Done():
			f.mu.Lock()
			f.inFlight--
			f.mu.Unlock()
			return
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
	s, ok := f.sessions[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.clock += 1000
	s.messages = append(s.messages, fakeSvcMessage{msgType: "user", created: f.clock, text: body.Text})
	f.replies++
	f.clock += 1000
	s.messages = append(s.messages, fakeSvcMessage{
		msgType: "assistant",
		created: f.clock,
		text:    fmt.Sprintf("reply-%d", f.replies),
	})
	w.WriteHeader(http.StatusOK)
}

func (f *fakeOpenCodeService) snapshot() (creates int, deletes []string, prompts []fakePrompt) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, append([]string(nil), f.deletes...), append([]fakePrompt(nil), f.prompts...)
}

func (f *fakeOpenCodeService) maxConcurrent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxFlight
}

// expireSession simulates the service losing a session (e.g. restart):
// its message list starts returning 404 while our store still holds it.
func (f *fakeOpenCodeService) expireSession(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sessions, id)
}

func (f *fakeOpenCodeService) modelCallLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.modelCalls...)
}

func (f *fakeOpenCodeService) sessionModel(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[id]; ok {
		return s.model
	}
	return ""
}

func cliCall(p *Provider, req *providers.ChatRequest) (string, int, error) {
	body, _, status, err := p.ChatCompletion(context.Background(), req)
	if err != nil {
		return "", status, err
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	return string(data), status, nil
}

func cliMustCall(t *testing.T, p *Provider, req *providers.ChatRequest) string {
	t.Helper()
	body, status, err := cliCall(p, req)
	if err != nil {
		t.Fatalf("ChatCompletion: %v (status %d)", err, status)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	return body
}

func userMessages(texts ...string) []providers.ChatMessage {
	msgs := make([]providers.ChatMessage, len(texts))
	for i, txt := range texts {
		msgs[i] = providers.ChatMessage{Role: "user", Content: txt}
	}
	return msgs
}

func cliReq(msgs []providers.ChatMessage) *providers.ChatRequest {
	return &providers.ChatRequest{Model: "opencode/hy4-flash-free", Messages: msgs}
}

// waitDeletes polls until the fake service records exactly want
// deletes (eviction deletes are launched asynchronously by design).
func waitDeletes(t *testing.T, fake *fakeOpenCodeService, want []string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, deletes, _ := fake.snapshot()
		if fmt.Sprint(deletes) == fmt.Sprint(want) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("deletes = %v, want %v", deletes, want)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func promptTexts(prompts []fakePrompt) []string {
	out := make([]string, len(prompts))
	for i, p := range prompts {
		out[i] = p.sessionID + ":" + p.text
	}
	return out
}

// A second turn of the same conversation reuses the service session:
// ONE create, and the second prompt carries only the appended delta.
// The second reply must be the new assistant message only, not the
// first turn's reply concatenated in front of it.
func TestReuseHitSendsDeltaOneCreate(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	body1 := cliMustCall(t, p, cliReq(userMessages("hello")))
	if !strings.Contains(body1, "reply-1") {
		t.Fatalf("turn 1 body = %s, want reply-1", body1)
	}
	body2 := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
	if !strings.Contains(body2, "reply-2") {
		t.Fatalf("turn 2 body = %s, want reply-2", body2)
	}
	if strings.Contains(body2, "reply-1") {
		t.Fatalf("turn 2 body = %s, must not contain turn 1's reply", body2)
	}
	// Third turn: the stored prefix advances on every accepted prompt,
	// so the delta is again just the new message.
	body3 := cliMustCall(t, p, cliReq(userMessages("hello", "again", "third")))
	if !strings.Contains(body3, "reply-3") {
		t.Fatalf("turn 3 body = %s, want reply-3", body3)
	}

	creates, deletes, prompts := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want exactly 1 service session for the conversation", creates)
	}
	want := []string{"sess-1:hello", "sess-1:again", "sess-1:third"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v", got, want)
	}
	if len(deletes) != 0 {
		t.Errorf("reused session must never be deleted between turns, deletes = %v", deletes)
	}
}

// Diverged history (edited first message under the same inbound
// session identity) is a MISS by design: the old session is evicted
// (deleted best-effort) and a fresh session receives the full history.
func TestReuseMissOnChangedHistory(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	mk := func(texts ...string) *providers.ChatRequest {
		req := cliReq(userMessages(texts...))
		req.SessionID = "conv-1"
		return req
	}
	cliMustCall(t, p, mk("hello"))
	cliMustCall(t, p, mk("goodbye", "again"))

	creates, _, prompts := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (changed history creates a fresh session)", creates)
	}
	want := []string{"sess-1:hello", "sess-2:goodbye\n\nagain"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v (full history resent on the miss)", got, want)
	}
	waitDeletes(t, fake, []string{"sess-1"})
}

// An unchanged replay extends nothing: it is a miss (fresh session,
// full history) rather than an empty delta re-prompting a session that
// already contains this exact prompt.
func TestReuseMissOnIdenticalReplay(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	cliMustCall(t, p, cliReq(userMessages("hello")))
	cliMustCall(t, p, cliReq(userMessages("hello")))

	creates, _, prompts := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (identical replay is a miss)", creates)
	}
	want := []string{"sess-1:hello", "sess-2:hello"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v", got, want)
	}
	waitDeletes(t, fake, []string{"sess-1"})
}

// A stored session the service has lost (message-list 404) is dropped
// and recreated; the new session receives the full history.
func TestReuseMissOnDeadSession404(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	cliMustCall(t, p, cliReq(userMessages("hello")))
	fake.expireSession("sess-1")
	body := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
	if !strings.Contains(body, "reply-2") {
		t.Fatalf("body = %s, want reply-2 from the recreated session", body)
	}

	creates, _, prompts := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (dead session recreated)", creates)
	}
	want := []string{"sess-1:hello", "sess-2:hello\n\nagain"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v (full history resent after 404)", got, want)
	}
	// Eviction delete attempt (the 404 there counts as success).
	waitDeletes(t, fake, []string{"sess-1"})
}

// Same conversation, different model: switching models must NOT mint
// a new session. The reused session gets the new model re-issued via
// POST /api/session/{id}/model and the FULL flattened history (the
// chosen cross-model rule: delta continuity is not assumed across
// models) — one create total. A following same-model turn is a normal
// delta hit again, proving the stored modelSpec was updated.
func TestReuseAcrossModelChange(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	mk := func(model string, texts ...string) *providers.ChatRequest {
		req := cliReq(userMessages(texts...))
		req.Model = model
		req.SessionID = "conv-1"
		return req
	}
	cliMustCall(t, p, mk("opencode/model-a", "hello"))
	body := cliMustCall(t, p, mk("opencode/model-b", "hello", "again"))
	if !strings.Contains(body, "reply-2") || !strings.Contains(body, `"model":"model-b"`) {
		t.Fatalf("body = %s, want reply-2 synthesized with model-b", body)
	}
	body3 := cliMustCall(t, p, mk("opencode/model-b", "hello", "again", "third"))
	if !strings.Contains(body3, "reply-3") {
		t.Fatalf("turn 3 body = %s, want reply-3", body3)
	}

	creates, deletes, prompts := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want exactly 1 (model switch mints no session)", creates)
	}
	want := []string{"sess-1:hello", "sess-1:hello\n\nagain", "sess-1:third"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v (full history on the switch, delta after)", got, want)
	}
	if len(deletes) != 0 {
		t.Errorf("deletes = %v, want none (session kept across the switch)", deletes)
	}
	wantModels := []string{"sess-1=opencode/model-a", "sess-1=opencode/model-b", "sess-1=opencode/model-b"}
	if got := fake.modelCallLog(); fmt.Sprint(got) != fmt.Sprint(wantModels) {
		t.Errorf("model calls = %v, want %v (re-issued for model-b on the reused session)", got, wantModels)
	}
	if got := fake.sessionModel("sess-1"); got != "opencode/model-b" {
		t.Errorf("sess-1 model = %q, want opencode/model-b", got)
	}
}

// Bare variant (no inbound session identity): the model is not part
// of the key for cli either, so a model switch keys the same
// conversation and reuses the same service session exactly like the
// inbound-keyed case (full history on the switch, delta after).
func TestReuseAcrossModelChangeBare(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	p := New("opencode-cli", srv.URL, "", nil)

	mk := func(model string, texts ...string) *providers.ChatRequest {
		req := cliReq(userMessages(texts...))
		req.Model = model
		return req
	}
	cliMustCall(t, p, mk("opencode/model-a", "hello"))
	body := cliMustCall(t, p, mk("opencode/model-b", "hello", "again"))
	if !strings.Contains(body, "reply-2") || !strings.Contains(body, `"model":"model-b"`) {
		t.Fatalf("body = %s, want reply-2 synthesized with model-b", body)
	}
	cliMustCall(t, p, mk("opencode/model-b", "hello", "again", "third"))

	creates, deletes, prompts := fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want exactly 1 (bare model switch mints no session)", creates)
	}
	want := []string{"sess-1:hello", "sess-1:hello\n\nagain", "sess-1:third"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v", got, want)
	}
	if len(deletes) != 0 {
		t.Errorf("deletes = %v, want none", deletes)
	}
	wantModels := []string{"sess-1=opencode/model-a", "sess-1=opencode/model-b", "sess-1=opencode/model-b"}
	if got := fake.modelCallLog(); fmt.Sprint(got) != fmt.Sprint(wantModels) {
		t.Errorf("model calls = %v, want %v", got, wantModels)
	}
}

// If re-issuing the new model on the reused session is rejected by
// the service, fall back to the old behaviour: log once, evict the
// old session, create a fresh one, select the model there, and send
// the full history.
func TestModelReissueFailureFallsBackFresh(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	fake.mu.Lock()
	fake.failModelSpec = "opencode/model-b"
	fake.mu.Unlock()
	p := New("opencode-cli", srv.URL, "", nil)

	var logBuf bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)

	mk := func(model string, texts ...string) *providers.ChatRequest {
		req := cliReq(userMessages(texts...))
		req.Model = model
		req.SessionID = "conv-1"
		return req
	}
	cliMustCall(t, p, mk("opencode/model-a", "hello"))
	body := cliMustCall(t, p, mk("opencode/model-b", "hello", "again"))
	if !strings.Contains(body, "reply-2") || !strings.Contains(body, `"model":"model-b"`) {
		t.Fatalf("body = %s, want reply-2 from the fresh session synthesized with model-b", body)
	}
	// The fallback session becomes the conversation's session: the
	// next same-model turn is a delta hit on it.
	cliMustCall(t, p, mk("opencode/model-b", "hello", "again", "third"))

	creates, _, prompts := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (re-issue failure replaces the session)", creates)
	}
	want := []string{"sess-1:hello", "sess-2:hello\n\nagain", "sess-2:third"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v (full history on the fresh session, delta after)", got, want)
	}
	waitDeletes(t, fake, []string{"sess-1"})
	wantModels := []string{
		"sess-1=opencode/model-a",
		"sess-1=opencode/model-b", // rejected re-issue
		"sess-2=opencode/model-b", // fresh session selection
		"sess-2=opencode/model-b", // turn 3 (same-model hit re-issue)
	}
	if got := fake.modelCallLog(); fmt.Sprint(got) != fmt.Sprint(wantModels) {
		t.Errorf("model calls = %v, want %v", got, wantModels)
	}
	if got := fake.sessionModel("sess-2"); got != "opencode/model-b" {
		t.Errorf("sess-2 model = %q, want opencode/model-b", got)
	}
	if n := strings.Count(logBuf.String(), "model re-issue on reused session failed"); n != 1 {
		t.Errorf("re-issue failure logged %d times, want exactly once (log: %q)", n, logBuf.String())
	}
}

// Two concurrent turns of one conversation serialize: the second
// waits for the first (bounded by its generation budget) and then
// becomes a delta hit on the same session. One service session, never
// two prompts in flight at once.
func TestReuseConcurrentTurnsSerialized(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "10000")
	srv, fake := newFakeOpenCodeService(t)
	fake.mu.Lock()
	fake.blockArmed = true
	fake.mu.Unlock()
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
	case txt := <-fake.entered:
		if txt != "hello" {
			t.Fatalf("first prompt entered = %q, want hello", txt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 prompt never reached the fake service")
	}

	res2 := make(chan result, 1)
	go func() { res2 <- turn("hello", "again") }()
	// While turn 1's prompt is parked in the service, turn 2 must not
	// reach the service at all (it is waiting on the conversation lock).
	time.Sleep(250 * time.Millisecond)
	creates, deletes, prompts := fake.snapshot()
	if creates != 1 || len(prompts) != 1 {
		t.Fatalf("while turn 1 is in flight: creates=%d prompts=%v, want 1/1 (turn 2 waiting)", creates, prompts)
	}
	if got := fake.maxConcurrent(); got != 1 {
		t.Fatalf("max concurrent prompts = %d, want 1", got)
	}

	close(fake.release)
	r1, r2 := <-res1, <-res2
	if r1.err != nil || !strings.Contains(r1.body, "reply-1") {
		t.Fatalf("turn 1 = %q err=%v, want reply-1", r1.body, r1.err)
	}
	if r2.err != nil || !strings.Contains(r2.body, "reply-2") {
		t.Fatalf("turn 2 = %q err=%v, want reply-2 (delta hit after waiting)", r2.body, r2.err)
	}

	creates, deletes, prompts = fake.snapshot()
	if creates != 1 {
		t.Errorf("creates = %d, want 1 (waiting turn reuses the session)", creates)
	}
	want := []string{"sess-1:hello", "sess-1:again"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("prompts = %v, want %v", got, want)
	}
	if len(deletes) != 0 {
		t.Errorf("deletes = %v, want none", deletes)
	}
	if got := fake.maxConcurrent(); got != 1 {
		t.Errorf("max concurrent prompts = %d, want 1 (serialized)", got)
	}
}

// A MISS-created session whose prompt is rejected is abandoned and
// deleted, and is not left in the store: the next turn of the same
// conversation creates a fresh session and succeeds with full history.
func TestAbandonedMissNotStored(t *testing.T) {
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeOpenCodeService(t)
	fake.mu.Lock()
	fake.failNextPrompt = true
	fake.mu.Unlock()
	p := New("opencode-cli", srv.URL, "", nil)

	_, status, err := cliCall(p, cliReq(userMessages("hello")))
	if err == nil || !strings.Contains(err.Error(), "prompt failed") || status != http.StatusInternalServerError {
		t.Fatalf("turn 1 err=%v status=%d, want prompt failure 500", err, status)
	}
	body := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
	if !strings.Contains(body, "reply-1") {
		t.Fatalf("turn 2 body = %s, want reply-1 from the fresh session", body)
	}

	creates, deletes, prompts := fake.snapshot()
	if creates != 2 {
		t.Errorf("creates = %d, want 2 (abandoned session not reused)", creates)
	}
	want := []string{"sess-2:hello\n\nagain"}
	if got := promptTexts(prompts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("accepted prompts = %v, want %v", got, want)
	}
	if len(deletes) != 1 || deletes[0] != "sess-1" {
		t.Errorf("deletes = %v, want [sess-1] abandoned-created session deleted", deletes)
	}
}

// On a reused session the poll must ignore earlier turns' rows even
// when they carry no timestamp: the position baseline (message count
// at verification time) filters them, and only the new turn's reply is
// extracted and only its errors surface.
func TestStaleTurnRowsIgnoredByBaselines(t *testing.T) {
	raw := json.RawMessage(`{"data":[
		{"type":"assistant","content":[{"type":"text","text":"old reply"}]},
		{"type":"assistant","error":{"message":"old error"}},
		{"type":"user","time":{"created":5000},"content":[{"type":"text","text":"again"}]},
		{"type":"assistant","time":{"created":6000},"content":[{"type":"text","text":"new reply"}]}
	]}`)
	// Baselines from a verification list ending at the user message:
	// skip=3 positions, after=5001. The untimestamped old reply/error
	// are before the position baseline; the new reply is past both.
	if got := extractReplyFrom(raw, 5001, 3); got != "new reply" {
		t.Errorf("extractReplyFrom = %q, want only the new reply", got)
	}
	if st, msg := extractErrorAfter(raw, 5001, 3); st != 0 {
		t.Errorf("extractErrorAfter = %d/%q, want no error (old error row is stale)", st, msg)
	}
	// A new-turn error past both baselines still surfaces.
	rawErr := json.RawMessage(`{"data":[
		{"type":"assistant","content":[{"type":"text","text":"old reply"}]},
		{"type":"assistant","time":{"created":6000},"error":{"message":"new error"}}
	]}`)
	if st, msg := extractErrorAfter(rawErr, 5001, 1); st != 502 || msg != "new error" {
		t.Errorf("extractErrorAfter(new) = %d/%q, want 502/new error", st, msg)
	}
	// Fresh-session behaviour (0/0) is unchanged.
	if got := extractReply(raw, 0); got != "old replynew reply" {
		t.Errorf("extractReply(after=0) = %q, want all assistant text as before", got)
	}
}

// Conversation-key parity (cli side): this provider resolves exactly
// sessionstore.ConversationKey — the identical model-free formula the
// direct provider uses (pinned in pkg/providers/opencode
// TestConversationKeyParityDirect), inbound branch included, so a
// model switch keeps the same key for bare and inbound-keyed
// conversations alike. A native-shaped inbound id keys the store
// here (the service assigns ids; verbatim pass-through is a
// direct-provider-only notion).
func TestConversationKeyParityCLI(t *testing.T) {
	p := New("opencode-cli", "http://127.0.0.1:9", "", nil)
	native := "ses_" + "0123456789ab" + "Ab3dEf7HiJkLmN" // 12 hex + 14 base62
	cases := []struct {
		name    string
		session string
		project string
		texts   []string
	}{
		{"inbound identity", "conv-A", "proj-x", []string{"one"}},
		{"hash fallback", "", "proj-x", []string{"one"}},
		{"native inbound keys the store", native, "proj-x", []string{"one"}},
		{"no project falls back to global", "", "", []string{"one"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &providers.ChatRequest{
				Model:     "hy4-flash-free",
				Messages:  userMessages(tc.texts...),
				SessionID: tc.session,
				ProjectID: tc.project,
			}
			project := tc.project
			if project == "" {
				project = "global"
			}
			want := sessionstore.ConversationKey(project, tc.session, "user", "one")
			if got := p.conversationKey(req); got != want {
				t.Errorf("conversationKey = %q, want shared-helper key %q", got, want)
			}
		})
	}
	if got := p.resolveProject(""); got != "global" {
		t.Errorf("resolveProject(\"\") = %q, want global (same fallback as direct)", got)
	}
	withCfg := New("opencode-cli", "http://127.0.0.1:9", "", map[string]string{"x-opencode-project": "cfg-proj"})
	if got := withCfg.resolveProject("inbound"); got != "inbound" {
		t.Errorf("inbound project must win, got %q", got)
	}
	if got := withCfg.resolveProject(""); got != "cfg-proj" {
		t.Errorf("configured project fallback = %q, want cfg-proj", got)
	}
}
