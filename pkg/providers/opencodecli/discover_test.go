package opencodecli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// setupDiscovery installs fake seams rooted at a temp HOME and returns paths.
func setupDiscovery(t *testing.T) (home string, regPath, cfgPath string, env map[string]string) {
	t.Helper()
	home = t.TempDir()
	env = map[string]string{"HOME": home}

	oldLook, oldRun, oldProbe := ocLookPath, ocRunStart, ocProbe
	oldHome, oldGetenv, oldNow := ocHomeDir, ocGetenv, ocNow
	oldLast, oldWait := ocLastStartAttempt, ocStartReadyWait

	ocHomeDir = func() (string, error) { return home, nil }
	ocGetenv = func(k string) string { return env[k] }
	ocLookPath = func(string) (string, error) { return "/usr/bin/opencode", nil }
	ocRunStart = func(ctx context.Context) (string, error) { return "http://127.0.0.1:49517", nil }
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { return true }
	ocLastStartAttempt = time.Time{}
	ocStartReadyWait = 300 * time.Millisecond

	t.Cleanup(func() {
		ocLookPath, ocRunStart, ocProbe = oldLook, oldRun, oldProbe
		ocHomeDir, ocGetenv, ocNow = oldHome, oldGetenv, oldNow
		ocLastStartAttempt, ocStartReadyWait = oldLast, oldWait
	})
	regPath = filepath.Join(home, ".local", "state", "opencode", "service.json")
	cfgPath = filepath.Join(home, ".config", "opencode", "service.json")
	return home, regPath, cfgPath, env
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeRegistration(t *testing.T, regPath, url, password string, pid int) {
	t.Helper()
	writeJSONFile(t, regPath, map[string]any{
		"id": "test-id", "version": "2.4.6", "url": url, "pid": pid, "password": password,
	})
}

func TestAutoUsesRunningRegistration(t *testing.T) {
	_, regPath, _, env := setupDiscovery(t)
	writeRegistration(t, regPath, "http://127.0.0.1:49517", "regpw", 4242)
	env["OPENCODE_PASSWORD"] = "envpw" // registration must win over env

	starts := 0
	ocRunStart = func(ctx context.Context) (string, error) { starts++; return "", fmt.Errorf("must not start") }
	probes := 0
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool {
		probes++
		return url == "http://127.0.0.1:49517" && pw == "regpw" && pid == 4242
	}

	p := New("opencode-cli", "", "", nil)
	if !p.IsHealthy() {
		t.Fatal("expected healthy with CLI present and service registered")
	}
	url, pw, err := p.endpoint(context.Background())
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if url != "http://127.0.0.1:49517" || pw != "regpw" {
		t.Fatalf("got %q/%q, want registration url/pw", url, pw)
	}
	if starts != 0 {
		t.Fatalf("service start called %d times, want 0", starts)
	}
	if probes == 0 {
		t.Fatal("expected registration to be probed")
	}
}

func TestAutoStartsServiceWhenStopped(t *testing.T) {
	_, regPath, _, _ := setupDiscovery(t)

	starts := 0
	ocRunStart = func(ctx context.Context) (string, error) {
		starts++
		writeRegistration(t, regPath, "http://127.0.0.1:49517", "mintedpw", 777)
		return "http://127.0.0.1:49517", nil
	}
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool {
		_, err := os.Stat(regPath)
		return err == nil
	}

	p := New("opencode-cli", "", "", nil)
	url, pw, err := p.endpoint(context.Background())
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if url != "http://127.0.0.1:49517" || pw != "mintedpw" {
		t.Fatalf("got %q/%q after start", url, pw)
	}
	if starts != 1 {
		t.Fatalf("starts=%d, want 1", starts)
	}

	// Second resolution reuses the running service without starting again.
	if _, _, err := p.endpoint(context.Background()); err != nil {
		t.Fatalf("second endpoint: %v", err)
	}
	if starts != 1 {
		t.Fatalf("starts=%d after reuse, want 1", starts)
	}
}

func TestAutoRespectsDisabledConfig(t *testing.T) {
	_, _, cfgPath, _ := setupDiscovery(t)
	writeJSONFile(t, cfgPath, map[string]any{"disabled": true})

	starts := 0
	ocRunStart = func(ctx context.Context) (string, error) { starts++; return "", nil }
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { return false }

	p := New("opencode-cli", "", "", nil)
	if p.IsHealthy() {
		t.Fatal("disabled service with no registration must be unhealthy")
	}
	_, _, err := p.endpoint(context.Background())
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("want disabled error, got %v", err)
	}
	if starts != 0 {
		t.Fatalf("disabled config must never start, got %d starts", starts)
	}
}

func TestAutoNoCLIAndNoService(t *testing.T) {
	setupDiscovery(t)
	ocLookPath = func(string) (string, error) { return "", fmt.Errorf("not in PATH") }
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { return false }

	p := New("opencode-cli", "", "", nil)
	if p.IsHealthy() {
		t.Fatal("no CLI and no service must be unhealthy")
	}
	_, _, err := p.endpoint(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not found in PATH") {
		t.Fatalf("want CLI-not-found error, got %v", err)
	}
}

func TestAutoRegistrationWorksWithoutCLI(t *testing.T) {
	_, regPath, _, _ := setupDiscovery(t)
	writeRegistration(t, regPath, "http://127.0.0.1:49374", "pw", 99)
	ocLookPath = func(string) (string, error) { return "", fmt.Errorf("not in PATH") }
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { return true }

	p := New("opencode-cli", "", "", nil)
	if !p.IsHealthy() {
		t.Fatal("running registered service should be healthy even without CLI in PATH")
	}
	url, pw, err := p.endpoint(context.Background())
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if url != "http://127.0.0.1:49374" || pw != "pw" {
		t.Fatalf("got %q/%q", url, pw)
	}
}

func TestLegacySentinelURLIsAuto(t *testing.T) {
	_, regPath, _, _ := setupDiscovery(t)
	ocRunStart = func(ctx context.Context) (string, error) {
		writeRegistration(t, regPath, "http://127.0.0.1:49517", "minted", 5)
		return "http://127.0.0.1:49517", nil
	}
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool {
		_, err := os.Stat(regPath)
		return err == nil
	}

	p := New("opencode-cli", LegacyDefaultURL, "", nil)
	if p.explicitURL != "" {
		t.Fatalf("sentinel URL must normalize to auto, got explicit %q", p.explicitURL)
	}
	url, _, err := p.endpoint(context.Background())
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if url == LegacyDefaultURL {
		t.Fatal("sentinel URL must not be used as the real endpoint")
	}
}

func TestExplicitURLAndKeyPreserved(t *testing.T) {
	setupDiscovery(t)
	probes, starts := 0, 0
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { probes++; return true }
	ocRunStart = func(ctx context.Context) (string, error) { starts++; return "", nil }

	p := New("opencode-cli", "http://127.0.0.1:9999", "secret", nil)
	if !p.IsHealthy() {
		t.Fatal("explicit provider must be healthy")
	}
	url, pw, err := p.endpoint(context.Background())
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if url != "http://127.0.0.1:9999" || pw != "secret" {
		t.Fatalf("got %q/%q", url, pw)
	}
	if probes != 0 || starts != 0 {
		t.Fatalf("explicit mode must not probe/start (probes=%d starts=%d)", probes, starts)
	}
}

func TestExplicitURLPasswordFallbacks(t *testing.T) {
	_, regPath, cfgPath, env := setupDiscovery(t)
	writeRegistration(t, regPath, "http://127.0.0.1:9999", "regpw", 12)
	writeJSONFile(t, cfgPath, map[string]any{"password": "cfgpw"})
	env["OPENCODE_PASSWORD"] = "envpw"

	// Matching registration beats env/config.
	p := New("opencode-cli", "http://127.0.0.1:9999", "", nil)
	if _, pw, _ := p.endpoint(context.Background()); pw != "regpw" {
		t.Fatalf("matching registration pw: got %q, want regpw", pw)
	}
	// Non-matching URL falls back to env.
	p2 := New("opencode-cli", "http://127.0.0.1:8888", "", nil)
	if _, pw, _ := p2.endpoint(context.Background()); pw != "envpw" {
		t.Fatalf("env pw: got %q, want envpw", pw)
	}
}

func TestStaleRegistrationTriggersStart(t *testing.T) {
	_, regPath, _, _ := setupDiscovery(t)
	writeRegistration(t, regPath, "http://127.0.0.1:1111", "oldpw", 1)

	starts := 0
	ocRunStart = func(ctx context.Context) (string, error) {
		starts++
		writeRegistration(t, regPath, "http://127.0.0.1:49517", "newpw", 2)
		return "http://127.0.0.1:49517", nil
	}
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool {
		return url == "http://127.0.0.1:49517" && pid == 2
	}

	p := New("opencode-cli", "", "", nil)
	url, pw, err := p.endpoint(context.Background())
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if url != "http://127.0.0.1:49517" || pw != "newpw" || starts != 1 {
		t.Fatalf("got %q/%q starts=%d", url, pw, starts)
	}
}

func TestStartThrottlePreventsRespawnLoop(t *testing.T) {
	setupDiscovery(t)
	starts := 0
	ocRunStart = func(ctx context.Context) (string, error) { starts++; return "http://127.0.0.1:49517", nil }
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { return false }

	p := New("opencode-cli", "", "", nil)
	if _, _, err := p.endpoint(context.Background()); err == nil {
		t.Fatal("expected not-ready error")
	}
	if _, _, err := p.endpoint(context.Background()); err == nil || !strings.Contains(err.Error(), "recently") {
		t.Fatalf("second call: want throttle error, got %v", err)
	}
	if starts != 1 {
		t.Fatalf("starts=%d, want 1 (throttled)", starts)
	}
}

func TestNonLoopbackRegistrationIgnored(t *testing.T) {
	_, regPath, _, _ := setupDiscovery(t)
	writeRegistration(t, regPath, "http://169.254.169.254/latest", "x", 1)

	ocRunStart = func(ctx context.Context) (string, error) {
		writeRegistration(t, regPath, "http://127.0.0.1:49517", "goodpw", 3)
		return "http://127.0.0.1:49517", nil
	}
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool {
		return url == "http://127.0.0.1:49517"
	}

	p := New("opencode-cli", "", "", nil)
	url, pw, err := p.endpoint(context.Background())
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if url != "http://127.0.0.1:49517" || pw != "goodpw" {
		t.Fatalf("got %q/%q", url, pw)
	}
}

// Cleanup deletes must never START a service: with no registration
// at all, deleteSession resolves only an already-running endpoint,
// finds none, and returns silently -- no `service start`, no probe
// traffic, no waiting on the 120s start timeout or the ready-wait.
func TestCleanupDeleteWithoutServiceDoesNotStart(t *testing.T) {
	setupDiscovery(t) // temp HOME, deliberately NO registration file

	starts, probes := 0, 0
	ocRunStart = func(ctx context.Context) (string, error) {
		starts++
		return "http://127.0.0.1:49517", nil
	}
	// Even a permissive probe must stay unused: there is no
	// registration to probe.
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { probes++; return true }

	p := New("opencode-cli", "", "", nil)
	start := time.Now()
	p.deleteSession("sess-gone")
	elapsed := time.Since(start)

	if starts != 0 {
		t.Fatalf("deleteSession started the service %d times, want 0", starts)
	}
	if probes != 0 {
		t.Errorf("deleteSession probed %d times with no registration, want 0 (no network touch)", probes)
	}
	if elapsed > 2*time.Second {
		t.Errorf("deleteSession with no service took %s, want a prompt silent return", elapsed)
	}
}

// The interrupt path is cleanup too: abortSession on a provider with
// no running service must skip silently instead of starting one just
// to interrupt a session on it.
func TestCleanupAbortWithoutServiceDoesNotStart(t *testing.T) {
	setupDiscovery(t) // temp HOME, deliberately NO registration file

	starts, probes := 0, 0
	ocRunStart = func(ctx context.Context) (string, error) {
		starts++
		return "http://127.0.0.1:49517", nil
	}
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { probes++; return true }

	p := New("opencode-cli", "", "", nil)
	start := time.Now()
	p.abortSession("sess-gone")
	elapsed := time.Since(start)

	if starts != 0 {
		t.Fatalf("abortSession started the service %d times, want 0", starts)
	}
	if probes != 0 {
		t.Errorf("abortSession probed %d times with no registration, want 0 (no network touch)", probes)
	}
	if elapsed > 2*time.Second {
		t.Errorf("abortSession with no service took %s, want a prompt silent return", elapsed)
	}
}

// The gate must not neuter real cleanup: against an ALREADY-RUNNING
// (registered, probe-healthy) service, delete and interrupt still
// fire exactly once, with the registration password, and still
// never start anything.
func TestCleanupAgainstRunningServiceStillRuns(t *testing.T) {
	_, regPath, _, _ := setupDiscovery(t)

	var deletes, interrupts atomic.Int32
	var sawDeleteAuth, sawInterruptAuth atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/session/sess-1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		deletes.Add(1)
		if _, pass, ok := r.BasicAuth(); ok && pass == "regpw" {
			sawDeleteAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/interrupt", func(w http.ResponseWriter, r *http.Request) {
		interrupts.Add(1)
		if _, pass, ok := r.BasicAuth(); ok && pass == "regpw" {
			sawInterruptAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	writeRegistration(t, regPath, srv.URL, "regpw", 7)

	starts := 0
	ocRunStart = func(ctx context.Context) (string, error) { starts++; return "", fmt.Errorf("must not start") }
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { return true }

	p := New("opencode-cli", "", "", nil)
	p.deleteSession("sess-1")
	p.abortSession("sess-1")

	if starts != 0 {
		t.Errorf("cleanup against a running service started it %d times, want 0", starts)
	}
	if deletes.Load() != 1 || !sawDeleteAuth.Load() {
		t.Errorf("deletes=%d regpwAuth=%v, want exactly one authenticated DELETE", deletes.Load(), sawDeleteAuth.Load())
	}
	if interrupts.Load() != 1 || !sawInterruptAuth.Load() {
		t.Errorf("interrupts=%d regpwAuth=%v, want exactly one authenticated interrupt", interrupts.Load(), sawInterruptAuth.Load())
	}
}

// Contrast pin for the cleanup gate: the NORMAL request path still
// auto-starts a service when none is running (here p.do resolving
// its endpoint), and the request then lands on the started service.
func TestRequestPathStillAutoStartsService(t *testing.T) {
	_, regPath, _, _ := setupDiscovery(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer srv.Close()

	starts := 0
	ocRunStart = func(ctx context.Context) (string, error) {
		starts++
		writeRegistration(t, regPath, srv.URL, "mintedpw", 3)
		return srv.URL, nil
	}
	ocProbe = func(ctx context.Context, url, pw string, pid int) bool { return true }

	p := New("opencode-cli", "", "", nil)
	var out struct {
		Data []any `json:"data"`
	}
	code, err := p.do(context.Background(), http.MethodGet, "/api/model", nil, &out)
	if err != nil || code != http.StatusOK {
		t.Fatalf("do: code=%d err=%v, want 200 from the auto-started service", code, err)
	}
	if starts != 1 {
		t.Errorf("normal request path starts=%d, want 1 (auto-start preserved)", starts)
	}
	if hits.Load() != 1 {
		t.Errorf("started service hits=%d, want exactly the one request", hits.Load())
	}
}

func TestValidServiceURL(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:49374":       true,
		"http://[::1]:49374":           true,
		"http://localhost:49374":       true,
		"https://127.0.0.1:49374":      true,
		"http://0.0.0.0:49374":         false,
		"http://example.com:8080":      false,
		"http://169.254.169.254":       false,
		"http://user:pass@127.0.0.1:1": false,
		"ftp://127.0.0.1:21":           false,
		"not-a-url":                    false,
		"":                             false,
	}
	for raw, want := range cases {
		if got := validServiceURL(raw); got != want {
			t.Errorf("validServiceURL(%q)=%v want %v", raw, got, want)
		}
	}
}

func TestModelsExplicitServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/model" {
			http.NotFound(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "pw" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"providerID": "opencode", "modelID": "big-pickle"}},
		})
	}))
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "pw", nil)
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 1 || models[0].ID != "opencode/big-pickle" {
		t.Fatalf("models=%+v", models)
	}
}

func TestChatCompletionExplicitServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-1"})
	})
	mux.HandleFunc("/api/session/sess-1/model", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/session/sess-1/prompt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/experimental/session/sess-1/wait", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})
	mux.HandleFunc("/api/session/sess-1/message", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{
				"type":    "assistant",
				"time":    map[string]any{"created": 1.0},
				"content": []map[string]any{{"type": "text", "text": "hello from local"}},
			}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode/big-pickle",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v (status %d)", err, status)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if !strings.Contains(string(data), "hello from local") {
		t.Fatalf("unexpected body: %s", data)
	}
}

// TestExtractErrorShapes pins error extraction for the shapes the local
// service actually returns: assistant free-limit errors (with status) and
// idle/failed no-route errors (without status).
func TestExtractErrorShapes(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		code int
		msg  string
	}{
		{
			"assistant free-limit with status",
			`{"data":[{"id":"m1","type":"assistant","content":[],"finish":"error","error":{"type":"provider.free-limit","message":"Free usage limit reached. Connect a provider or subscribe","status":429}}]}`,
			429, "Free usage limit reached",
		},
		{
			"idle failed free-limit without status",
			`{"data":[{"id":"m2","type":"idle","outcome":"failed","error":{"type":"provider.free-limit","message":"Free usage limit reached."}}]}`,
			429, "Free usage limit reached",
		},
		{
			"idle failed no-route",
			`{"data":[{"id":"m3","type":"idle","outcome":"failed","error":{"type":"provider.no-route","message":"Model unavailable: opencode-cli/opencode/hy4-flash-free"}}]}`,
			404, "Model unavailable",
		},
		{
			"no error",
			`{"data":[{"id":"m4","type":"assistant","content":[{"type":"text","text":"ok"}]}]}`,
			0, "",
		},
	}
	for _, tc := range cases {
		code, msg := extractError(json.RawMessage(tc.raw))
		if code != tc.code {
			t.Errorf("%s: code=%d want %d (msg=%q)", tc.name, code, tc.code, msg)
			continue
		}
		if tc.msg != "" && !strings.Contains(msg, tc.msg) {
			t.Errorf("%s: msg=%q want containing %q", tc.name, msg, tc.msg)
		}
	}
}

// TestChatCompletionPrefixedModelStripsSelfPrefix: the router passes the
// full client spec ("opencode-cli/opencode/<id>") through for this provider
// type; the session model selection must strip the self prefix so the
// service receives providerID "opencode" and the bare model id.
func TestChatCompletionPrefixedModelStripsSelfPrefix(t *testing.T) {
	var modelBody map[string]interface{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-1"})
	})
	mux.HandleFunc("/api/session/sess-1/model", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&modelBody)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/session/sess-1/prompt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/api/experimental/session/sess-1/wait", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})
	mux.HandleFunc("/api/session/sess-1/message", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{
				"type":    "assistant",
				"time":    map[string]any{"created": 1.0},
				"content": []map[string]any{{"type": "text", "text": "ok"}},
			}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := New("opencode-cli", srv.URL, "", nil)
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "opencode-cli/opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v (status %d)", err, status)
	}
	respData, _ := io.ReadAll(body)
	body.Close()
	var respBody map[string]interface{}
	if err := json.Unmarshal(respData, &respBody); err != nil {
		t.Fatalf("decode synthesized response: %v (%s)", err, respData)
	}
	if respBody["model"] != "hy4-flash-free" {
		t.Fatalf("synthesized response model=%v, want bare model id hy4-flash-free (direct-provider parity)", respBody["model"])
	}
	m, _ := modelBody["model"].(map[string]interface{})
	if m["providerID"] != "opencode" || m["id"] != "hy4-flash-free" {
		t.Fatalf("model selection=%v, want providerID=opencode id=hy4-flash-free", m)
	}
}
