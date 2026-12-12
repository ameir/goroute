package opencode

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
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

// Same conversation reuses one session, a 429/403 rejection evicts it,
// and the next call mints a fresh one which is then reused again.
func TestSessionEvictedOn429And403(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
	}{
		{"non-overload 429", http.StatusTooManyRequests, "FreeUsageLimitError: quota spent", http.StatusTooManyRequests},
		{"403", http.StatusForbidden, "FreeTierError: session flagged", http.StatusForbidden},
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
			if sessions[1] == sessions[0] {
				t.Errorf("session must be evicted after %d and re-minted, got %v", tc.status, sessions)
			}
			if sessions[2] != sessions[1] {
				t.Errorf("replacement session must be reused, got %v", sessions)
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
		if a != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream on streamed free lane", a)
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

// Anonymous non-free chat: Accept follows the caller's stream flag.
func TestAnonymousAcceptNonFree(t *testing.T) {
	var accepts []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[]}`))
		case "/chat/completions":
			io.Copy(io.Discard, r.Body)
			mu.Lock()
			accepts = append(accepts, r.Header.Get("Accept"))
			mu.Unlock()
			if strings.Contains(r.Header.Get("Accept"), "event-stream") {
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
	if len(accepts) != 2 || accepts[0] != "text/event-stream" || accepts[1] != "*/*" {
		t.Errorf("Accepts = %v, want [text/event-stream */*]", accepts)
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

// Store TTL/LRU bounds and concurrency safety (exercised under -race).
func TestSessionStoreTTLAndLRU(t *testing.T) {
	s := newSessionStore()
	s.maxEntries = 3
	s.ttl = time.Hour
	cur := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return cur }

	a1 := s.getOrCreate("a")
	cur = cur.Add(30 * time.Minute)
	if got := s.getOrCreate("a"); got != a1 {
		t.Error("idle-within-TTL access must reuse the session (and refresh last-used)")
	}
	cur = cur.Add(2 * time.Hour)
	if got := s.getOrCreate("a"); got == a1 {
		t.Error("session idle past TTL must be re-minted")
	}

	// LRU bound: a accessed most-recently survives; b is the LRU victim.
	s2 := newSessionStore()
	s2.maxEntries = 3
	s2.ttl = 0
	s2.now = func() time.Time { return cur }
	bOld := s2.getOrCreate("b")
	s2.getOrCreate("c")
	aOld := s2.getOrCreate("a")
	s2.getOrCreate("a") // touch a -> most recent
	s2.getOrCreate("d") // exceeds bound -> evicts b (LRU)
	if s2.len() > 3 {
		t.Errorf("store len = %d, want <= maxEntries 3", s2.len())
	}
	if got := s2.getOrCreate("a"); got != aOld {
		t.Error("recently-used session must survive LRU eviction")
	}
	if got := s2.getOrCreate("b"); got == bOld {
		t.Error("LRU-evicted session must be re-minted on next use")
	}
}

func TestSessionStoreConcurrentSameKey(t *testing.T) {
	s := newSessionStore()
	var wg sync.WaitGroup
	results := make([]string, 32)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = s.getOrCreate("same-conversation")
		}(i)
	}
	wg.Wait()
	for i, id := range results {
		if id != results[0] {
			t.Errorf("goroutine %d got %q, want the one stable %q", i, id, results[0])
		}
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
