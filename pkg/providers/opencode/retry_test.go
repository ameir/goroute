package opencode

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// retryScriptEntry is one scripted /chat/completions response for the
// retry recorder: a status, the raw body to write verbatim for
// non-200s (or the SSE completion text for 200s), and an optional
// Retry-After header value.
type retryScriptEntry struct {
	status     int
	body       string
	retryAfter string
}

// retryRecorder serves /models + /chat/completions from a script and
// records the x-opencode-session header (and its x-opencode-session-id
// alias) the fake upstream actually receives on every chat request.
type retryRecorder struct {
	mu        sync.Mutex
	sessions  []string
	sessionID []string
	requests  int
	script    []retryScriptEntry
	model     string
}

func newRetryRecorder(t *testing.T, model string, script []retryScriptEntry) (*httptest.Server, *retryRecorder) {
	t.Helper()
	rec := &retryRecorder{script: script, model: model}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"data":[{"id":%q,"api":{"chat-completions":{}}}]}`, model)
		case "/chat/completions":
			io.Copy(io.Discard, r.Body)
			rec.mu.Lock()
			rec.sessions = append(rec.sessions, r.Header.Get("x-opencode-session"))
			rec.sessionID = append(rec.sessionID, r.Header.Get("x-opencode-session-id"))
			idx := rec.requests
			rec.requests++
			rec.mu.Unlock()

			entry := rec.script[len(rec.script)-1]
			if idx < len(rec.script) {
				entry = rec.script[idx]
			}
			if entry.retryAfter != "" {
				w.Header().Set("Retry-After", entry.retryAfter)
			}
			if entry.status == http.StatusOK {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, "data: {\"id\":\"c1\",\"created\":1700000000,\"model\":%q,\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", model, entry.body)
				fmt.Fprint(w, "data: [DONE]\n\n")
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(entry.status)
				fmt.Fprint(w, entry.body)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func (r *retryRecorder) snapshot() (sessions, sessionIDs []string, requests int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sessions...), append([]string(nil), r.sessionID...), r.requests
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, time.January, 2, 15, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name string
		raw  string
		want time.Duration
		ok   bool
	}{
		{"delta-seconds", "120", 120 * time.Second, true},
		{"delta-seconds quota reset", "86214", 86214 * time.Second, true},
		{"delta-seconds whitespace", " 42 ", 42 * time.Second, true},
		{"http-date future", now.Add(90 * time.Minute).UTC().Format(http.TimeFormat), 90 * time.Minute, true},
		{"http-date past", now.Add(-time.Hour).UTC().Format(http.TimeFormat), 0, false},
		{"absent", "", 0, false},
		{"garbage", "soon-ish", 0, false},
		{"fractional garbage", "12.5", 0, false},
		{"negative", "-30", 0, false},
		{"delta-seconds overflow saturates", "9999999999", time.Duration(1<<63 - 1), true},
		{"zero", "0", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tc.raw, now)
			if ok != tc.ok || got != tc.want {
				t.Errorf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.raw, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// A free-lane 429 carrying Retry-After: 120 logs the parsed duration
// (one [opencode] line with the kept-session classification) and
// stores it for the router's optional RetryAfter() interface.
func TestNonOverload429LogsAndStoresRetryAfter(t *testing.T) {
	srv, _ := newRetryRecorder(t, "hy4-flash-free", []retryScriptEntry{
		{status: http.StatusTooManyRequests, body: nonOverload429Body, retryAfter: "120"},
	})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	_, code := callFree(t, prov, retryChatReq(false))
	if code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", code)
	}
	if got := prov.RetryAfter(); got != 2*time.Minute {
		t.Errorf("RetryAfter() = %v, want 2m0s from Retry-After: 120", got)
	}
	want := `provider=opencode status=429 class=kept-session retry-after=2m0s raw="120"`
	if !strings.Contains(buf.String(), want) {
		t.Errorf("log output missing %q;\nlog:\n%s", want, buf.String())
	}
}

// A free-lane 429 with no Retry-After header logs retry-after=absent
// plainly and stores nothing.
func TestNonOverload429WithoutRetryAfterLogsAbsent(t *testing.T) {
	srv, _ := newRetryRecorder(t, "hy4-flash-free", []retryScriptEntry{
		{status: http.StatusTooManyRequests, body: nonOverload429Body},
	})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	_, code := callFree(t, prov, retryChatReq(false))
	if code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", code)
	}
	if got := prov.RetryAfter(); got != 0 {
		t.Errorf("RetryAfter() = %v, want 0 when the header is absent", got)
	}
	want := "status=429 class=kept-session retry-after=absent"
	if !strings.Contains(buf.String(), want) {
		t.Errorf("log output missing %q;\nlog:\n%s", want, buf.String())
	}
}

const nonOverload429Body = `{"error":{"message":"Free usage limit reached. Please retry after the reset."}}`
const overload429Body = `{"error":{"message":"The inference service is overloaded. Please try again later."}}`

func retryChatReq(stream bool) *providers.ChatRequest {
	return &providers.ChatRequest{
		Model:    "hy4-flash-free",
		Stream:   stream,
		Messages: []providers.ChatMessage{{Role: "user", Content: "same conversation"}},
	}
}

// Owner policy "keep on 429, drop only on 403": a non-overload 429
// leaves the session store length unchanged, is not retried, is
// surfaced intact (status and body), and the next call for the same
// conversation sends the SAME x-opencode-session id upstream.
func TestNonOverload429KeepsSession(t *testing.T) {
	srv, rec := newRetryRecorder(t, "hy4-flash-free", []retryScriptEntry{
		{status: http.StatusTooManyRequests, body: nonOverload429Body, retryAfter: "42"},
		{status: http.StatusOK, body: "second"},
		{status: http.StatusOK, body: "third"},
	})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)

	raw, code := callFree(t, prov, retryChatReq(false))
	if code != http.StatusTooManyRequests {
		t.Fatalf("first call status = %d, want 429 (body %s)", code, raw)
	}
	if string(raw) != nonOverload429Body {
		t.Fatalf("first call body = %s, want upstream 429 body surfaced verbatim", raw)
	}
	if got := prov.sessions().Len(); got != 1 {
		t.Fatalf("store len after non-overload 429 = %d, want 1 (session kept, unchanged)", got)
	}

	raw, code = callFree(t, prov, retryChatReq(false))
	if code != http.StatusOK || !strings.Contains(string(raw), "second") {
		t.Fatalf("second call status=%d body=%s, want the recovered completion", code, raw)
	}
	callFree(t, prov, retryChatReq(false))

	sessions, sessionIDs, requests := rec.snapshot()
	if requests != 3 {
		t.Fatalf("upstream requests = %d, want 3 (a non-overload 429 is not retried)", requests)
	}
	for i, s := range sessions {
		if s == "" {
			t.Fatalf("request %d: upstream received no x-opencode-session header", i)
		}
		if sessionIDs[i] != s {
			t.Errorf("request %d: x-opencode-session-id %q != x-opencode-session %q", i, sessionIDs[i], s)
		}
	}
	if sessions[1] != sessions[0] || sessions[2] != sessions[0] {
		t.Errorf("non-overload 429 must keep the session, upstream x-opencode-session ids = %v", sessions)
	}
	if got := prov.sessions().Len(); got != 1 {
		t.Errorf("store len = %d, want 1 (no fresh session minted on 429)", got)
	}
}

// A 403 still evicts: it is surfaced intact, and the next call for the
// same conversation sends a DIFFERENT x-opencode-session id upstream
// (the fresh session is then reused).
func TestForbiddenEvictsSession(t *testing.T) {
	const forbiddenBody = `{"error":{"message":"FreeTierError: session flagged"}}`
	srv, rec := newRetryRecorder(t, "hy4-flash-free", []retryScriptEntry{
		{status: http.StatusForbidden, body: forbiddenBody},
		{status: http.StatusOK, body: "second"},
		{status: http.StatusOK, body: "third"},
	})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)

	raw, code := callFree(t, prov, retryChatReq(false))
	if code != http.StatusForbidden {
		t.Fatalf("first call status = %d, want 403 (body %s)", code, raw)
	}
	if string(raw) != forbiddenBody {
		t.Fatalf("first call body = %s, want upstream 403 body surfaced verbatim", raw)
	}
	callFree(t, prov, retryChatReq(false))
	callFree(t, prov, retryChatReq(false))

	sessions, _, requests := rec.snapshot()
	if requests != 3 {
		t.Fatalf("upstream requests = %d, want 3 (a 403 is not retried)", requests)
	}
	if sessions[1] == sessions[0] {
		t.Errorf("403 must evict the session, upstream x-opencode-session ids = %v", sessions)
	}
	if sessions[2] != sessions[1] {
		t.Errorf("replacement session must be reused, upstream x-opencode-session ids = %v", sessions)
	}
}

// An overload 429 still retries in place and keeps the session: every
// attempt (including the successful retry) carries the same
// x-opencode-session id.
func TestOverload429RetriesAndKeepsSession(t *testing.T) {
	srv, rec := newRetryRecorder(t, "hy4-flash-free", []retryScriptEntry{
		{status: http.StatusTooManyRequests, body: overload429Body},
		{status: http.StatusTooManyRequests, body: overload429Body},
		{status: http.StatusOK, body: "recovered"},
	})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)
	prov.SetHarness("SYS", nil)

	raw, code := callFree(t, prov, retryChatReq(false))
	if code != http.StatusOK || !strings.Contains(string(raw), "recovered") {
		t.Fatalf("status=%d body=%s, want recovered completion after overload retries", code, raw)
	}
	sessions, _, requests := rec.snapshot()
	if requests != 3 {
		t.Fatalf("upstream requests = %d, want 3 (2 overloads + success)", requests)
	}
	if sessions[0] != sessions[1] || sessions[1] != sessions[2] || sessions[0] == "" {
		t.Errorf("overload retries must keep the same x-opencode-session, got %v", sessions)
	}
}

// The non-overload 429 response is surfaced unchanged to both
// non-streaming and streaming chat callers: status 429, exact body,
// and not reported as a stream.
func TestNonOverload429SurfacedStreamAndNonStream(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-streaming"
		if stream {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			srv, rec := newRetryRecorder(t, "hy4-flash-free", []retryScriptEntry{
				{status: http.StatusTooManyRequests, body: nonOverload429Body, retryAfter: "42"},
			})
			t.Setenv("HOME", t.TempDir())
			prov := fastRetryProvider(srv.URL)
			prov.SetHarness("SYS", nil)

			rc, isStream, code, err := prov.ChatCompletion(context.Background(), retryChatReq(stream))
			if err != nil {
				t.Fatalf("ChatCompletion: %v", err)
			}
			defer rc.Close()
			raw, _ := io.ReadAll(rc)
			if code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429 surfaced to the %s caller", code, name)
			}
			if isStream {
				t.Errorf("a 429 error body must not be reported as a stream")
			}
			if string(raw) != nonOverload429Body {
				t.Fatalf("body = %s, want upstream 429 body unchanged for the %s caller", raw, name)
			}
			if _, _, requests := rec.snapshot(); requests != 1 {
				t.Errorf("upstream requests = %d, want 1 (non-overload 429 is not retried)", requests)
			}
		})
	}
}

// At the sendInference layer the non-overload 429 response itself is
// returned untouched: status, Retry-After header, and body all
// preserved for the caller, with the session kept in the store.
func TestSendInferenceNonOverload429PreservesResponse(t *testing.T) {
	srv, rec := newRetryRecorder(t, "hy4-flash-free", []retryScriptEntry{
		{status: http.StatusTooManyRequests, body: nonOverload429Body, retryAfter: "42"},
		{status: http.StatusOK, body: "second"},
	})
	t.Setenv("HOME", t.TempDir())
	prov := fastRetryProvider(srv.URL)

	send := func(sessionID, convKey string) *http.Response {
		t.Helper()
		resp, err := prov.sendInference(context.Background(), true, false, convKey, func() (*http.Request, error) {
			httpReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/chat/completions", bytes.NewReader([]byte(`{}`)))
			if err != nil {
				return nil, err
			}
			httpReq.Header.Set("x-opencode-session", sessionID)
			httpReq.Header.Set("x-opencode-session-id", sessionID)
			return httpReq, nil
		})
		if err != nil {
			t.Fatalf("sendInference: %v", err)
		}
		return resp
	}

	sessionID, convKey := prov.upstreamSessionID("global", "", "user", "same conversation")
	resp := send(sessionID, convKey)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 returned untouched", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "42" {
		t.Errorf("Retry-After = %q, want %q preserved on the surfaced response", got, "42")
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(raw) != nonOverload429Body {
		t.Fatalf("body = %s, want upstream body restored verbatim", raw)
	}
	if got := prov.sessions().Len(); got != 1 {
		t.Fatalf("store len after non-overload 429 = %d, want 1 (session kept)", got)
	}

	// The next request for the same conversation resolves under the
	// same key and must send the same session id upstream.
	sessionID2, convKey2 := prov.upstreamSessionID("global", "", "user", "same conversation")
	if sessionID2 != sessionID || convKey2 != convKey {
		t.Fatalf("second resolution = (%q, %q), want same session as (%q, %q)", sessionID2, convKey2, sessionID, convKey)
	}
	resp2 := send(sessionID2, convKey2)
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d, want 200", resp2.StatusCode)
	}

	sessions, _, requests := rec.snapshot()
	if requests != 2 {
		t.Fatalf("upstream requests = %d, want 2 (no retry on a non-overload 429)", requests)
	}
	if len(sessions) != 2 || sessions[0] != sessionID || sessions[1] != sessionID {
		t.Errorf("upstream x-opencode-session ids = %v, want both %q", sessions, sessionID)
	}
}
