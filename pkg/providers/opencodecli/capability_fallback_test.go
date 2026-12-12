package opencodecli

import (
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

// captureDegradeLog redirects the std logger into a mutex-guarded
// buffer for the duration of the test (mirrors
// TestEventUnavailableFallsBackToPoll).
func captureDegradeLog(t *testing.T) (logs func() string) {
	t.Helper()
	var logBuf strings.Builder
	var logMu sync.Mutex
	oldLog := log.Writer()
	log.SetOutput(&lockedWriter{&logMu, &logBuf})
	t.Cleanup(func() { log.SetOutput(oldLog) })
	return func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return logBuf.String()
	}
}

// The live-service regression: service 2.4.6 serves /api/event but
// has no prompt_async route (404), so the event turn used to fail
// every request with "prompt_async: status 404". Now the first
// 404/405 settles the provider on the poll path (which is correct
// even though /api/event exists: /prompt is blocking, so polling
// the message list beats collecting already-arrived events), the
// SAME turn completes via /prompt, exactly one degradation line
// is logged, and a second turn neither re-probes prompt_async nor
// re-subscribes to /api/event.
func TestPromptAsyncAbsentFallsBackToPollOnce(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			shrinkEventSeams(t)
			t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
			srv, fake := newFakeEventService(t)
			// /api/event is served normally (the live 2.4.6 shape);
			// only prompt_async is absent.
			fake.promptAsyncStatus = status
			p := New("opencode-cli", srv.URL, "", nil)
			logs := captureDegradeLog(t)

			body1 := cliMustCall(t, p, cliReq(userMessages("hello")))
			if !strings.Contains(body1, "reply-1") {
				t.Fatalf("turn 1 body = %s, want reply-1 via poll fallback (not a prompt_async 404 failure)", body1)
			}
			if !p.pollPath() {
				t.Fatal("provider did not settle on the poll path after prompt_async absence")
			}
			assertBusDrained(t, p)

			body2 := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
			if !strings.Contains(body2, "reply-2") || strings.Contains(body2, "reply-1") {
				t.Fatalf("turn 2 body = %s, want only reply-2 via poll baselines", body2)
			}
			assertBusDrained(t, p)

			if n := fake.promptAsyncAttempts.Load(); n != 1 {
				t.Errorf("prompt_async attempts = %d, want exactly 1 (settled capability, no re-probe on turn 2)", n)
			}
			_, prompts, syncPrompts, _ := fake.snapshot()
			if len(prompts) != 0 || len(syncPrompts) != 2 {
				t.Errorf("prompt_async accepted=%v sync /prompt=%v, want 0 accepted and 2 poll posts", prompts, syncPrompts)
			}
			if n := fake.connCountLocked(); n != 1 {
				t.Errorf("/api/event connections = %d, want 1 (turn 2 must not re-subscribe once settled on poll)", n)
			}

			got := logs()
			if n := strings.Count(got, "falling back to message poll"); n != 1 {
				t.Errorf("degradation logged %d times, want exactly once (log: %q)", n, got)
			}
			if !strings.Contains(got, "prompt_async") {
				t.Errorf("degradation line must name the missing route (log: %q)", got)
			}
		})
	}
}

// Streaming callers on a prompt_async-less service still get a
// complete SSE stream: the fallback is decided before any pipe is
// handed out, so the poll path's buffered stream shape is used.
func TestPromptAsyncAbsentStreamingFallsBackToPoll(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	fake.promptAsyncStatus = http.StatusNotFound
	p := New("opencode-cli", srv.URL, "", nil)

	body, isStream, _, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "opencode/hy4-flash-free", Messages: userMessages("hello"), Stream: true,
	})
	if err != nil || !isStream {
		body.Close()
		t.Fatalf("streaming fallback: stream=%v err=%v, want poll stream", isStream, err)
	}
	content, finish := streamContentAndFinish(t, body)
	if content != "reply-1" {
		t.Errorf("streamed content = %q, want reply-1", content)
	}
	if finish != "stop" {
		t.Errorf("finish_reason = %v, want stop", finish)
	}
	if n := fake.promptAsyncAttempts.Load(); n != 1 {
		t.Errorf("prompt_async attempts = %d, want 1", n)
	}
	_, _, syncPrompts, _ := fake.snapshot()
	if len(syncPrompts) != 1 {
		t.Errorf("sync /prompt posts = %v, want 1 (poll fallback)", syncPrompts)
	}
	assertBusDrained(t, p)
}

// Capability kept: a service serving BOTH prompt_async and
// /api/event keeps using the event path on every turn — no poll
// posts, no degradation, no log spam.
func TestEventPathKeptWhenBothAvailable(t *testing.T) {
	shrinkEventSeams(t)
	t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", "5000")
	srv, fake := newFakeEventService(t)
	p := New("opencode-cli", srv.URL, "", nil)
	logs := captureDegradeLog(t)

	body1 := cliMustCall(t, p, cliReq(userMessages("hello")))
	if !strings.Contains(body1, "reply-1") {
		t.Fatalf("turn 1 body = %s, want reply-1 via events", body1)
	}
	body2 := cliMustCall(t, p, cliReq(userMessages("hello", "again")))
	if !strings.Contains(body2, "reply-2") || strings.Contains(body2, "reply-1") {
		t.Fatalf("turn 2 body = %s, want only reply-2 via events", body2)
	}
	assertBusDrained(t, p)

	if p.pollPath() {
		t.Error("provider degraded to poll on a service that has both prompt_async and /api/event")
	}
	if n := fake.promptAsyncAttempts.Load(); n != 2 {
		t.Errorf("prompt_async attempts = %d, want 2 (one per turn)", n)
	}
	creates, prompts, syncPrompts, _ := fake.snapshot()
	if len(syncPrompts) != 0 {
		t.Errorf("sync /prompt posts = %v, want none on the event path", syncPrompts)
	}
	if creates != 1 || len(prompts) != 2 {
		t.Errorf("creates=%d prompts=%v, want 1 session with 2 prompt_async posts (delta hit)", creates, prompts)
	}
	if n := strings.Count(logs(), "falling back to message poll"); n != 0 {
		t.Errorf("degradation logged %d times on a fully capable service (log: %q)", n, logs())
	}
}
