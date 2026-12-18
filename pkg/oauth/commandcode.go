package oauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Command Code browser-OAuth constants.
// Reference: Command Code CLI `cmd login` (local 127.0.0.1 callback) + Provider API.
const (
	CommandCodeStudioBase   = "https://commandcode.ai"
	CommandCodeProviderBase = "https://api.commandcode.ai/provider/v1"
	commandCodePortStart    = 5959
	commandCodePortRange    = 10
	commandCodeOAuthTimeout = 10 * time.Minute
)

// CommandCodeOAuthTimeout is the exported browser-flow timeout (for CLI callers).
const CommandCodeOAuthTimeout = commandCodeOAuthTimeout

// CommandCodeProviderHeaders returns the client-identity headers the official
// Command Code CLI sends on every API request, including the documented
// provider API path. The x-command-code-version value is the single CLI stamp
// (CommandCodeVersion, 1.100.0) from buildCommandApiHeaders in cli.mjs of
// command-code 1.100.0 — there is no separate provider surface version.
func CommandCodeProviderHeaders() map[string]string {
	return map[string]string{
		"x-command-code-version": CommandCodeVersion,
		"x-cli-environment":      "production",
		"User-Agent":             "cli",
	}
}

// CommandCodeCallback is the payload Command Code delivers to the callback.
type CommandCodeCallback struct {
	APIKey   string `json:"apiKey"`
	State    string `json:"state"`
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
	KeyName  string `json:"keyName"`
}

// CommandCodeFlow is a running browser OAuth authorization. The local callback
// server (127.0.0.1:5959-5968) receives the credential; remote browsers can
// paste the redirected URL instead (ParseCommandCodeCallback).
type CommandCodeFlow struct {
	AuthURL     string
	CallbackURL string
	Port        int
	State       string

	server    *http.Server
	resultCh  chan CommandCodeCallback
	errCh     chan error
	done      chan struct{}
	closeOnce sync.Once

	mu     sync.Mutex
	result *CommandCodeCallback
	err    error
}

var (
	commandCodeFlowsMu sync.Mutex
	commandCodeFlows   = make(map[string]*CommandCodeFlow)
)

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func commandCodeBuildAuthURL(callbackURL, state string) string {
	return fmt.Sprintf("%s/studio/auth/cli?callback=%s&state=%s",
		CommandCodeStudioBase, url.QueryEscape(callbackURL), state)
}

// StartCommandCodeOAuth starts a browser OAuth flow and its local callback
// server. The caller must eventually Wait (or the flow times out) so the
// listener is released.
func StartCommandCodeOAuth(ctx context.Context) (*CommandCodeFlow, error) {
	listener, port, err := listenCommandCodePort()
	if err != nil {
		return nil, err
	}

	raw, err := randomHex(32)
	if err != nil {
		listener.Close()
		return nil, err
	}
	state := base64.URLEncoding.EncodeToString([]byte(raw))

	flow := &CommandCodeFlow{
		State:       state,
		Port:        port,
		CallbackURL: fmt.Sprintf("http://localhost:%d/callback", port),
		resultCh:    make(chan CommandCodeCallback, 1),
		errCh:       make(chan error, 1),
		done:        make(chan struct{}),
	}
	flow.AuthURL = commandCodeBuildAuthURL(flow.CallbackURL, flow.State)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", CommandCodeStudioBase)
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "method not allowed"})
			return
		}
		var cb CommandCodeCallback
		if err := json.NewDecoder(r.Body).Decode(&cb); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "invalid JSON"})
			return
		}
		if errMsg, _ := r.URL.Query()["error"]; len(errMsg) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
			flow.finishErr(fmt.Errorf("authorization canceled: %s", errMsg[0]))
			return
		}
		if cb.APIKey == "" || cb.State == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "api_key and state are required"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		flow.Deliver(cb)
	})

	flow.server = &http.Server{Handler: mux}
	go func() { _ = flow.server.Serve(listener) }()

	commandCodeFlowsMu.Lock()
	commandCodeFlows[state] = flow
	commandCodeFlowsMu.Unlock()

	return flow, nil
}

func listenCommandCodePort() (net.Listener, int, error) {
	for port := commandCodePortStart; port < commandCodePortStart+commandCodePortRange; port++ {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return l, port, nil
		}
	}
	return nil, 0, fmt.Errorf("could not bind a Command Code callback port in %d-%d", commandCodePortStart, commandCodePortStart+commandCodePortRange)
}

// Deliver accepts a callback payload (e.g. from a pasted callback URL). It
// enforces the state check and completes the flow exactly once.
func (f *CommandCodeFlow) Deliver(cb CommandCodeCallback) {
	select {
	case <-f.done:
		return
	default:
	}
	if cb.State != f.State {
		f.finishErr(fmt.Errorf("state token mismatch (possible tampering)"))
		return
	}
	f.mu.Lock()
	f.result = &cb
	f.mu.Unlock()
	f.finish(nil)
	select {
	case f.resultCh <- cb:
	default:
	}
}

func (f *CommandCodeFlow) finishErr(err error) {
	f.mu.Lock()
	if f.err == nil {
		f.err = err
	}
	f.mu.Unlock()
	f.finish(err)
}

func (f *CommandCodeFlow) finish(err error) {
	if err != nil {
		f.mu.Lock()
		if f.err == nil {
			f.err = err
		}
		f.mu.Unlock()
	}
	f.closeOnce.Do(func() {
		close(f.done)
		if f.server != nil {
			_ = f.server.Close()
		}
		// Keep the completed flow retrievable for a short grace period so a
		// client that polls after the callback still observes "success" instead
		// of "expired" (the callback and the poll race otherwise).
		time.AfterFunc(5*time.Minute, func() {
			commandCodeFlowsMu.Lock()
			delete(commandCodeFlows, f.State)
			commandCodeFlowsMu.Unlock()
		})
	})
}

// Wait blocks until the flow succeeds, fails, or times out.
func (f *CommandCodeFlow) Wait(timeout time.Duration) (CommandCodeCallback, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case cb := <-f.resultCh:
		if cb.State != f.State {
			err := fmt.Errorf("state token mismatch (possible tampering)")
			f.finish(err)
			return CommandCodeCallback{}, err
		}
		f.finish(nil)
		return cb, nil
	case err := <-f.errCh:
		f.finish(err)
		return CommandCodeCallback{}, err
	case <-timer.C:
		err := fmt.Errorf("Command Code OAuth timed out after %s", timeout)
		f.finish(err)
		return CommandCodeCallback{}, err
	}
}

// StateName reports "pending", "success", or "failed" without blocking.
func (f *CommandCodeFlow) StateName() string {
	select {
	case <-f.done:
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.err != nil {
			return "failed"
		}
		return "success"
	default:
		return "pending"
	}
}

// Result returns the callback payload once the state is "success".
func (f *CommandCodeFlow) Result() (CommandCodeCallback, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.result == nil {
		return CommandCodeCallback{}, false
	}
	return *f.result, true
}

// Err returns the failure reason once the state is "failed".
func (f *CommandCodeFlow) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// GetCommandCodeFlow looks up a pending flow by state.
func GetCommandCodeFlow(state string) (*CommandCodeFlow, bool) {
	commandCodeFlowsMu.Lock()
	defer commandCodeFlowsMu.Unlock()
	f, ok := commandCodeFlows[state]
	return f, ok
}

// ParseCommandCodeCallback extracts the credential from a pasted callback URL
// (?apiKey=…&state=…&userId=…&userName=…&keyName=…). The URL is parsed locally
// and never fetched, so a forged link cannot trigger request forgery; the state
// check in deliver still applies.
func ParseCommandCodeCallback(rawURL string) (CommandCodeCallback, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return CommandCodeCallback{}, fmt.Errorf("callback link is required")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return CommandCodeCallback{}, fmt.Errorf("parse callback link: %w", err)
	}
	q := parsed.Query()
	if q.Get("callback") != "" && q.Get("apiKey") == "" {
		return CommandCodeCallback{}, fmt.Errorf("that is the authorization link, not the callback link: finish authorizing, then copy the address-bar link")
	}
	if errMsg := q.Get("error"); errMsg != "" {
		desc := q.Get("error_description")
		if desc == "" {
			desc = errMsg
		}
		return CommandCodeCallback{}, fmt.Errorf("authorization denied: %s", desc)
	}
	cb := CommandCodeCallback{
		APIKey:   q.Get("apiKey"),
		State:    q.Get("state"),
		UserID:   q.Get("userId"),
		UserName: q.Get("userName"),
		KeyName:  q.Get("keyName"),
	}
	if cb.APIKey == "" || cb.State == "" {
		return CommandCodeCallback{}, fmt.Errorf("the link is missing apiKey / state: copy the full link after the redirect")
	}
	return cb, nil
}
