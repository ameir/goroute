package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/sessionstore"
)

// freeLaneRecorder serves /models + /chat/completions, recording each
// chat request's session id and Accept, and answering from a scripted
// status sequence (last entry repeats).
type freeLaneRecorder struct {
	mu        sync.Mutex
	sessions  []string
	accepts   []string
	requests  int
	statuses  []int
	bodies    []string
	authSeen  string
	firstHit  chan struct{}
	firstOnce sync.Once
	model     string
}

func newFreeLaneRecorder(t *testing.T, model string, statuses []int) (*httptest.Server, *freeLaneRecorder) {
	t.Helper()
	rec := &freeLaneRecorder{
		statuses: statuses,
		firstHit: make(chan struct{}),
		model:    model,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"data":[{"id":%q,"api":{"chat-completions":{}}}]}`, model)
		case "/chat/completions":
			io.Copy(io.Discard, r.Body)
			rec.mu.Lock()
			rec.sessions = append(rec.sessions, r.Header.Get("x-opencode-session-id"))
			rec.accepts = append(rec.accepts, r.Header.Get("Accept"))
			rec.authSeen = r.Header.Get("Authorization")
			idx := rec.requests
			rec.requests++
			rec.mu.Unlock()
			rec.firstOnce.Do(func() { close(rec.firstHit) })
			status := rec.statuses[len(rec.statuses)-1]
			if idx < len(rec.statuses) {
				status = rec.statuses[idx]
			}
			body := "ok"
			if idx < len(rec.bodies) {
				body = rec.bodies[idx]
			} else if len(rec.bodies) > 0 {
				body = rec.bodies[len(rec.bodies)-1]
			}
			switch status {
			case http.StatusOK:
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, "data: {\"id\":\"c1\",\"created\":1700000000,\"model\":%q,\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", model, body)
				fmt.Fprint(w, "data: [DONE]\n\n")
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				fmt.Fprintf(w, `{"error":{"message":%q}}`, body)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func (r *freeLaneRecorder) snapshot() (sessions, accepts []string, requests int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sessions...), append([]string(nil), r.accepts...), r.requests
}

func fastRetryProvider(url string) *Provider {
	prov := NewProvider("opencode", url, "", nil)
	prov.retryBaseDelay = time.Millisecond
	prov.retryMaxDelay = 2 * time.Millisecond
	return prov
}

func callFree(t *testing.T, prov *Provider, req *providers.ChatRequest) (body []byte, status int) {
	t.Helper()
	rc, _, code, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	defer rc.Close()
	raw, _ := io.ReadAll(rc)
	return raw, code
}

// Same conversation reuses one session. A non-overload 429 keeps the
// session (owner policy: the free provider is busy often and quota
// resets on the same session, so a 429 never mints a fresh one),
// while a 403 drops it and the next call mints a fresh one which is
// then reused again.
func TestSessionKeptOn429EvictedOn403(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantEvict  bool
	}{
		{"non-overload 429", http.StatusTooManyRequests, "FreeUsageLimitError: quota spent", http.StatusTooManyRequests, false},
		{"403", http.StatusForbidden, "FreeTierError: session flagged", http.StatusForbidden, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := newFreeLaneRecorder(t, "hy4-flash-free", []int{tc.status, http.StatusOK, http.StatusOK})
			rec.bodies = []string{tc.body, "second", "third"}
			t.Setenv("HOME", t.TempDir())
			prov := fastRetryProvider(srv.URL)
			prov.SetHarness("SYS", nil)
			mkReq := func() *providers.ChatRequest {
				return &providers.ChatRequest{
					Model:    "hy4-flash-free",
					Messages: []providers.ChatMessage{{Role: "user", Content: "same conversation"}},
				}
			}

			raw, code := callFree(t, prov, mkReq())
			if code != tc.wantStatus {
				t.Fatalf("first call status = %d, want %d (body %s)", code, tc.wantStatus, raw)
			}
			if !strings.Contains(string(raw), strings.SplitN(tc.body, ":", 2)[0]) {
				t.Errorf("first call body = %s, want upstream rejection preserved", raw)
			}
			callFree(t, prov, mkReq())
			callFree(t, prov, mkReq())

			sessions, _, requests := rec.snapshot()
			if requests != 3 {
				t.Fatalf("upstream requests = %d, want 3 (no retry on session-class rejection)", requests)
			}
			if tc.wantEvict {
				if sessions[1] == sessions[0] {
					t.Errorf("session must be evicted after %d and re-minted, got %v", tc.status, sessions)
				}
				if sessions[2] != sessions[1] {
					t.Errorf("replacement session must be reused, got %v", sessions)
				}
			} else {
				if sessions[1] != sessions[0] || sessions[2] != sessions[0] {
					t.Errorf("session must be kept after %d for the next request, got %v", tc.status, sessions)
				}
			}
		})
	}
}

// Inbound session identity wins over the message hash: same inbound id
// with different first messages still maps to one upstream session.
func TestSessionInboundHeaderKeying(t *testing.T) {
	srv, rec := newFreeLaneRecorder(t, "hy4-flash-free", []int{http.StatusOK})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)
	call := func(session, content string) {
		callFree(t, prov, &providers.ChatRequest{
			Model:     "hy4-flash-free",
			SessionID: session,
			Messages:  []providers.ChatMessage{{Role: "user", Content: content}},
		})
	}
	call("conv-A", "one")
	call("conv-A", "two")
	call("conv-B", "two")
	sessions, _, _ := rec.snapshot()
	if len(sessions) != 3 || sessions[0] != sessions[1] || sessions[0] == sessions[2] {
		t.Errorf("inbound session keying wrong: %v", sessions)
	}
	for _, s := range sessions {
		if !nativeSessionRe.MatchString(s) {
			t.Errorf("minted session %q does not match CLI shape", s)
		}
	}
}

// A downstream id already in native CLI shape is used verbatim.
func TestSessionNativeVerbatim(t *testing.T) {
	srv, rec := newFreeLaneRecorder(t, "hy4-flash-free", []int{http.StatusOK})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)
	native := newSessionID()
	callFree(t, prov, &providers.ChatRequest{
		Model:     "hy4-flash-free",
		SessionID: native,
		Messages:  []providers.ChatMessage{{Role: "user", Content: "hello"}},
	})
	sessions, _, _ := rec.snapshot()
	if len(sessions) != 1 || sessions[0] != native {
		t.Errorf("native downstream session must pass through verbatim, got %v want %q", sessions, native)
	}
}

// Transient overload 429s are retried in place on the same session
// until success; the final body must be the successful completion.
func TestOverloadRetrySucceeds(t *testing.T) {
	srv, rec := newFreeLaneRecorder(t, "hy4-flash-free", []int{
		http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusOK,
	})
	rec.bodies = []string{"The inference service is overloaded. Please try again later.", "overloaded again", "recovered"}
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)

	raw, code := callFree(t, prov, &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "recovered") {
		t.Fatalf("status=%d body=%s, want recovered completion", code, raw)
	}
	sessions, accepts, requests := rec.snapshot()
	if requests != 3 {
		t.Fatalf("requests = %d, want 3 (2 overloads + success)", requests)
	}
	if sessions[0] != sessions[1] || sessions[1] != sessions[2] {
		t.Errorf("overload retries must keep the same session, got %v", sessions)
	}
	for _, a := range accepts {
		if a != "*/*" {
			t.Errorf("Accept = %q, want */* on the free lane (genuine CLI capture 4-headers.json, even though upstream streams)", a)
		}
	}
}

// Persistent overload exhausts the bounded attempts and surfaces the
// last 429 with its body intact.
func TestOverloadRetryExhausted(t *testing.T) {
	srv, rec := newFreeLaneRecorder(t, "hy4-flash-free", []int{http.StatusTooManyRequests})
	rec.bodies = []string{"service overloaded, try later"}
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.retryMaxAttempts = 3
	prov.SetHarness("SYS", nil)

	raw, code := callFree(t, prov, &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 after exhausting overload retries", code)
	}
	if !strings.Contains(string(raw), "overloaded") {
		t.Errorf("final 429 body = %s, want upstream detail preserved", raw)
	}
	_, _, requests := rec.snapshot()
	if requests != 3 {
		t.Errorf("requests = %d, want exactly the bounded 3 attempts", requests)
	}
}

// Backoff during overload retry aborts promptly on ctx cancellation.
func TestOverloadRetryContextCancel(t *testing.T) {
	srv, rec := newFreeLaneRecorder(t, "hy4-flash-free", []int{http.StatusTooManyRequests})
	rec.bodies = []string{"overloaded"}
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.retryBaseDelay = 30 * time.Second
	prov.retryMaxDelay = 30 * time.Second
	prov.SetHarness("SYS", nil)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-rec.firstHit
		cancel()
	}()
	start := time.Now()
	_, _, _, err := prov.ChatCompletion(ctx, &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("cancelled overload retry must return an error")
	}
	if elapsed > 5*time.Second {
		t.Errorf("cancellation took %v, want prompt abort of the backoff sleep", elapsed)
	}
}

// Backoff stays within [base, max+jitter] and is capped.
func TestOverloadBackoffBounds(t *testing.T) {
	prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	for attempt := 1; attempt <= 20; attempt++ {
		d := prov.overloadBackoff(attempt)
		wantBase := time.Duration(attempt) * defaultOverloadBaseDelay
		if wantBase > defaultOverloadMaxDelay {
			wantBase = defaultOverloadMaxDelay
		}
		if d < wantBase || d > wantBase+defaultOverloadMaxJitter {
			t.Errorf("attempt %d: backoff %v outside [%v, %v+jitter]", attempt, d, wantBase, wantBase)
		}
	}
	if got := prov.overloadAttempts(); got != 8 {
		t.Errorf("default overload attempts = %d, want 8", got)
	}
}

// Anonymous non-free chat: Accept is always */*, whatever the
// caller's stream flag -- the genuine CLI capture
// (/tmp/opencode/authcap/captures/4-headers.json) sends "*/*" even on
// streamed requests, never text/event-stream.
func TestAnonymousAcceptNonFree(t *testing.T) {
	var accepts []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[]}`))
		case "/chat/completions":
			rawBody, _ := io.ReadAll(r.Body)
			var probe struct {
				Stream bool `json:"stream"`
			}
			_ = json.Unmarshal(rawBody, &probe)
			mu.Lock()
			accepts = append(accepts, r.Header.Get("Accept"))
			mu.Unlock()
			if probe.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"id":"c1","choices":[]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	prov := NewProvider("opencode", srv.URL, "", nil)

	for _, stream := range []bool{true, false} {
		rc, _, code, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
			Model:    "mimo-v2.6",
			Stream:   stream,
			Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		})
		if err != nil || code != http.StatusOK {
			t.Fatalf("stream=%v: code=%d err=%v", stream, code, err)
		}
		io.Copy(io.Discard, rc)
		rc.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(accepts) != 2 || accepts[0] != "*/*" || accepts[1] != "*/*" {
		t.Errorf("Accepts = %v, want [*/* */*] (capture value regardless of stream flag)", accepts)
	}
}

// Project header precedence: inbound > provider-configured > "global".
func TestResolveProjectPrecedence(t *testing.T) {
	withCfg := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
		"x-opencode-project": "cfg-proj",
	})
	if got := withCfg.resolveProject("inbound-proj"); got != "inbound-proj" {
		t.Errorf("inbound wins: got %q", got)
	}
	if got := withCfg.resolveProject(""); got != "cfg-proj" {
		t.Errorf("configured fallback: got %q", got)
	}
	if got := withCfg.resolveProject("   "); got != "cfg-proj" {
		t.Errorf("blank inbound falls through: got %q", got)
	}

	bare := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	if got := bare.resolveProject(""); got != "global" {
		t.Errorf("no config: got %q, want global", got)
	}
	if got := bare.resolveProject("p2"); got != "p2" {
		t.Errorf("inbound only: got %q", got)
	}
}

// Fingerprint harness tools are present on the free lane even when the
// caller supplied its own tools; name collisions take the harness
// definition; chat and responses shapes both.
func TestFingerprintToolsAlwaysPresentFreeLane(t *testing.T) {
	harness := harnessConfig{
		prompt: "SYS",
		tools: []interface{}{
			map[string]interface{}{"type": "function", "name": "shell", "description": "HARNESS SHELL", "parameters": map[string]interface{}{"type": "object"}},
			map[string]interface{}{"type": "function", "name": "glob", "description": "HARNESS GLOB", "parameters": map[string]interface{}{"type": "object"}},
			map[string]interface{}{"type": "function", "name": "grep", "description": "HARNESS GREP", "parameters": map[string]interface{}{"type": "object"}},
			map[string]interface{}{"type": "function", "name": "read", "description": "HARNESS READ", "parameters": map[string]interface{}{"type": "object"}},
		},
	}
	callerTools := []interface{}{
		map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "mine", "description": "caller"}},
		map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "shell", "description": "CALLER SHELL"}},
	}
	req := &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Tools:    callerTools,
	}

	got := buildFreeLaneChatRequest(req, harness, true)
	names := toolNames(got.Tools)
	for _, want := range []string{"mine", "shell", "glob", "grep", "read"} {
		if !names[want] {
			t.Errorf("chat free lane missing tool %q in %v", want, names)
		}
	}
	for _, tool := range got.Tools {
		tm := tool.(map[string]interface{})
		fn, _ := tm["function"].(map[string]interface{})
		if fn["name"] == "shell" && fn["description"] != "HARNESS SHELL" {
			t.Errorf("colliding shell must carry the harness definition, got %v", fn["description"])
		}
	}

	r, err := buildResponsesRequest(req, "ses_test", true, harness, true)
	if err != nil {
		t.Fatalf("buildResponsesRequest: %v", err)
	}
	rnames := toolNames(r.Tools)
	for _, want := range []string{"mine", "shell", "glob", "grep", "read"} {
		if !rnames[want] {
			t.Errorf("responses free lane missing tool %q in %v", want, rnames)
		}
	}
	if r.ToolChoice != "auto" {
		t.Errorf("responses free-lane tool_choice = %v, want auto default", r.ToolChoice)
	}
	if !got.Stream {
		t.Error("chat free lane must force stream=true upstream")
	}
	if !r.Stream {
		t.Error("responses free lane must force stream=true upstream")
	}
}

// Conversation-key scheme (direct side): this provider resolves the
// shared model-free sessionstore.ConversationKey — the identical
// formula the cli provider uses (its side is pinned in
// pkg/providers/opencodecli TestConversationKeyParityCLI), so a model
// switch in the same project+conversation reuses the same session.
// The store's own capacity/LRU/concurrency behaviour is tested in
// pkg/sessionstore.
func TestConversationKeyParityDirect(t *testing.T) {
	prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	cases := []struct {
		name                 string
		project, inbound     string
		firstRole, firstText string
		wantKey              string
		wantVerbatim         bool
	}{
		{
			name:      "inbound identity",
			project:   "proj-x",
			inbound:   "conv-A",
			firstRole: "user",
			firstText: "one",
			wantKey:   sessionstore.HashKey("inbound", "conv-A"),
		},
		{
			name:      "model-free hash fallback",
			project:   "proj-x",
			inbound:   "",
			firstRole: "user",
			firstText: "one",
			wantKey:   sessionstore.HashKey("conv", "proj-x", "user", "one"),
		},
		{
			name:         "native verbatim bypass",
			project:      "proj-x",
			inbound:      newSessionID(),
			firstRole:    "user",
			firstText:    "one",
			wantKey:      "",
			wantVerbatim: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, key := prov.upstreamSessionID(tc.project, tc.inbound, tc.firstRole, tc.firstText)
			if key != tc.wantKey {
				t.Errorf("convKey = %q, want %q", key, tc.wantKey)
			}
			if tc.wantVerbatim {
				if id != tc.inbound {
					t.Errorf("native id must pass through verbatim, got %q want %q", id, tc.inbound)
				}
			} else if !nativeSessionRe.MatchString(id) {
				t.Errorf("minted id %q must match CLI shape", id)
			}
		})
	}
	// Both branches are exactly the shared helper (which takes no
	// model input at all).
	if got := sessionstore.ConversationKey("proj-x", "conv-A", "user", "one"); got != sessionstore.HashKey("inbound", "conv-A") {
		t.Errorf("shared inbound key drifted: %q", got)
	}
	if got := sessionstore.ConversationKey("proj-x", "", "user", "one"); got != sessionstore.HashKey("conv", "proj-x", "user", "one") {
		t.Errorf("shared fallback key drifted: %q", got)
	}
}

// A model switch in the same project+conversation reuses the SAME
// session id (one mint: the second call is a store hit, so the store
// still holds one entry and no new id is minted), while a different
// project or a different first message still keys a new session.
// Inbound-header keying is likewise model-independent.
func TestSessionReusedAcrossModelSwitchDirect(t *testing.T) {
	srv, rec := newFreeLaneRecorder(t, "hy4-flash-free", []int{http.StatusOK})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)
	call := func(model, project, session, first string) {
		callFree(t, prov, &providers.ChatRequest{
			Model:     model,
			ProjectID: project,
			SessionID: session,
			Messages:  []providers.ChatMessage{{Role: "user", Content: first}},
		})
	}

	call("hy4-flash-free", "proj-x", "", "same conversation")
	call("mimo-v2.6-flash", "proj-x", "", "same conversation") // model switch, same conversation
	if got := prov.sessions().Len(); got != 1 {
		t.Fatalf("after model switch store len = %d, want 1 (one mint, reused)", got)
	}
	call("mimo-v2.6-flash", "proj-y", "", "same conversation")   // different project
	call("hy4-flash-free", "proj-x", "", "another conversation") // different first message
	call("hy4-flash-free", "", "conv-A", "one")                  // inbound identity...
	call("mimo-v2.6-flash", "", "conv-A", "two")                 // ...across a model switch too

	sessions, _, requests := rec.snapshot()
	if requests != 6 {
		t.Fatalf("upstream requests = %d, want 6", requests)
	}
	if sessions[1] != sessions[0] {
		t.Errorf("model switch must reuse the same session id, got %v", sessions)
	}
	if sessions[2] == sessions[0] {
		t.Errorf("different project must mint a different session, got %v", sessions)
	}
	if sessions[3] == sessions[0] || sessions[3] == sessions[2] {
		t.Errorf("different first message must mint a different session, got %v", sessions)
	}
	if sessions[5] != sessions[4] {
		t.Errorf("inbound-keyed conversation must be model-independent, got %v", sessions)
	}
	if sessions[4] == sessions[0] {
		t.Errorf("inbound-keyed session must differ from fallback-keyed, got %v", sessions)
	}
	if got := prov.sessions().Len(); got != 4 {
		t.Errorf("store len = %d, want 4 (fallback x3 + inbound x1; model switches mint nothing)", got)
	}
}

// Minted ids keep the CLI shape even under a rapid burst (counter cap).
func TestNewSessionIDBurstShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 40; i++ {
		id := newSessionID()
		if !nativeSessionRe.MatchString(id) {
			t.Fatalf("minted id %q does not match CLI shape", id)
		}
		if seen[id] {
			t.Fatalf("duplicate minted id %q", id)
		}
		seen[id] = true
	}
}
