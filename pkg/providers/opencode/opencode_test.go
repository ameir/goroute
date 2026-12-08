package opencode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

var (
	traceparentRe = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)
	b3Re          = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-1$`)
)

func TestChatCompletionSendsCLIHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":"chatcmpl-123","choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
	}))
	defer server.Close()

	prov := NewProvider("opencode", server.URL, "test-secret", nil)
	req := &providers.ChatRequest{
		Model:    "claude-sonnet-4",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()
	if statusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", statusCode)
	}
	if isStream {
		t.Errorf("expected isStream false")
	}

	if got.Get("Authorization") != "Bearer test-secret" {
		t.Errorf("Authorization = %q", got.Get("Authorization"))
	}
	if got.Get("User-Agent") != UserAgent {
		t.Errorf("User-Agent = %q, want %q", got.Get("User-Agent"), UserAgent)
	}
	if got.Get("x-opencode-client") != "cli" {
		t.Errorf("x-opencode-client = %q", got.Get("x-opencode-client"))
	}
	sessionID := got.Get("x-opencode-session-id")
	if !strings.HasPrefix(sessionID, "ses_") {
		t.Errorf("x-opencode-session-id = %q, want ses_ prefix", sessionID)
	}
	// Captured behavior: the full session id is echoed in every session header
	// (the CLI only strips the prefix for ^ses_[0-9a-f]{64}$ ids).
	for _, h := range []string{"x-session-affinity", "x-session-id", "x-opencode-session"} {
		if got.Get(h) != sessionID {
			t.Errorf("%s = %q, want full session id %q", h, got.Get(h), sessionID)
		}
	}
	if tp := got.Get("traceparent"); !traceparentRe.MatchString(tp) {
		t.Errorf("traceparent = %q, want 00-<32 hex>-<16 hex>-01", tp)
	}
	if b3 := got.Get("b3"); !b3Re.MatchString(b3) {
		t.Errorf("b3 = %q, want <32 hex>-<16 hex>-1", b3)
	}
	// The project id is a 40-char SHA-1 hex digest (or "global"), matching the CLI.
	if pid := got.Get("x-opencode-project"); len(pid) != 40 {
		t.Errorf("x-opencode-project = %q, want a 40-char sha1 hex id", pid)
	}
}

func TestFreeTierSendsPublicBearer(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	// Isolate from any local OpenCode CLI credential DB so the no-key path
	// exercises the anonymous free-tier placeholder.
	t.Setenv("HOME", t.TempDir())

	prov := NewProvider("opencode", server.URL, "", nil)
	req := &providers.ChatRequest{Model: "m", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}}}
	body, _, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()

	if got.Get("Authorization") != "Bearer public" {
		t.Errorf("Authorization = %q, want the CLI's free-tier placeholder", got.Get("Authorization"))
	}
}

func TestSessionRotatesPerRequest(t *testing.T) {
	var sessions []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[]}`))
			return
		}
		sessions = append(sessions, r.Header.Get("x-opencode-session-id"))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	prov := NewProvider("opencode", server.URL, "k", nil)
	for i := 0; i < 2; i++ {
		req := &providers.ChatRequest{Model: "m", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}}}
		body, _, _, err := prov.ChatCompletion(context.Background(), req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		io.Copy(io.Discard, body)
		body.Close()
	}
	if len(sessions) != 2 || sessions[0] == sessions[1] {
		t.Errorf("expected a fresh session per request, got %v", sessions)
	}
}

func TestChatCompletionCallerCanOverrideHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	prov := NewProvider("opencode", server.URL, "", map[string]string{"user-agent": "custom/1.0"})
	req := &providers.ChatRequest{Model: "m", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}}}
	body, _, _, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	io.Copy(io.Discard, body)
	body.Close()

	if got.Get("User-Agent") != "custom/1.0" {
		t.Errorf("User-Agent = %q, want caller override", got.Get("User-Agent"))
	}
	if got.Get("x-opencode-client") != "cli" {
		t.Errorf("x-opencode-client = %q, want default", got.Get("x-opencode-client"))
	}
}

func TestSessionIDShape(t *testing.T) {
	id := newSessionID()
	if !strings.HasPrefix(id, "ses_") {
		t.Fatalf("id = %q", id)
	}
	rest := strings.TrimPrefix(id, "ses_")
	if len(rest) != 26 {
		t.Errorf("expected 26 chars after ses_, got %d (%q)", len(rest), rest)
	}
	for _, c := range rest[:12] {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Errorf("expected hex prefix, got %q", rest[:12])
			break
		}
	}
}

func TestProjectIDDirectoryHash(t *testing.T) {
	// Verified against a real OpenCode install: sha1("directory:/home/ameir").
	const dir = "/home/ameir"
	const want = "9bc0a702784853a77b3b7499f0515e36b80cbe28"
	if _, err := exec.LookPath("git"); err == nil {
		if out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output(); err == nil {
			t.Skipf("fixture %s is now inside git repo %s", dir, strings.TrimSpace(string(out)))
		}
	}
	if got := ProjectID(dir); got != want {
		t.Errorf("ProjectID(%q) = %q, want %q", dir, got, want)
	}
}

func TestProjectIDGitRemoteHash(t *testing.T) {
	// Verified against a real OpenCode install: sha1 of the normalized remote.
	const want = "7a9b3320804e5b87c94b946c759256000239acfb"
	if got := sha1Hex("git-remote:github.com/ameir/goroute"); got != want {
		t.Errorf("remote hash = %q, want %q", got, want)
	}
}

func TestNormalizeRemote(t *testing.T) {
	cases := map[string]string{
		"https://github.com/ameir/goroute.git": "github.com/ameir/goroute",
		"git@github.com:ameir/goroute.git":     "github.com/ameir/goroute",
		"ssh://git@GitHub.com/ameir/goroute":   "github.com/ameir/goroute",
		"https://github.com/ameir/goroute/":    "github.com/ameir/goroute",
		"file:///home/ameir/Projects/goroute":  "",
		"/home/ameir/Projects/goroute":         "",
	}
	for in, want := range cases {
		if got := normalizeRemote(in); got != want {
			t.Errorf("normalizeRemote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProjectIDMarkerFileWins(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	marker := filepath.Join(dir, "opencode")
	if err := os.WriteFile(marker, []byte("my-custom-project-id"), 0600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if got := ProjectID(dir); got != "my-custom-project-id" {
		t.Errorf("ProjectID with marker = %q, want marker value", got)
	}
}
