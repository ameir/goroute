package proxy

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/ziuus/goroute/pkg/auth"
)

// SessionCookieName is the cookie the dashboard sets after a successful login.
const SessionCookieName = "goroute_session"

// CSRFHeaderName is the header the dashboard echoes back on mutating requests.
const CSRFHeaderName = "X-CSRF-Token"

// sessionTokenFile is where the CLI reads a dashboard session token from, so
// `goroute keys list` keeps working once login is enforced.
func sessionTokenFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".goroute", "dashboard.session")
}

// authExemptPath reports whether a request path bypasses session auth.
//
// Two groups are exempt:
//   - the login surface itself, so an unauthenticated browser can sign in;
//   - the inference API (/v1/*, /v1beta/*, /models, /chat/*) which is guarded
//     by virtual API keys instead, and must not require a browser session.
//
// Static dashboard assets are exempt too (see isStaticAssetPath) so the login
// page can load its CSS and JS before a session exists.
func authExemptPath(path string) bool {
	p := strings.ToLower(path)

	switch p {
	case "/api/auth/login", "/api/auth/logout", "/api/auth/status", "/api/auth/csrf",
		"/api/auth/session", "/health", "/healthz", "/livez", "/readyz", "/metrics":
		return true
	}

	// Inference lane: authenticated by virtual API key, not by browser session.
	for _, prefix := range []string{"/v1/", "/v1beta/", "/chat/", "/api/v1/", "/api/v1beta/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	switch p {
	case "/v1", "/models", "/api/models", "/chat/completions", "/messages":
		return true
	}

	// Built-in MCP server and Ollama compatibility shims.
	for _, prefix := range []string{"/mcp/", "/sse", "/message"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	if p == "/api/tags" || p == "/api/version" || p == "/api/show" || p == "/api/chat" {
		return true
	}

	return false
}

// isStaticAssetPath reports whether the path is dashboard UI rather than API.
func isStaticAssetPath(path string) bool {
	p := strings.ToLower(path)
	if strings.HasPrefix(p, "/api/") || p == "/api" {
		return false
	}
	// Everything that is not an API route is served by the embedded dashboard.
	return true
}

// isLoopbackRequest reports whether the request originated on this machine.
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return host == "127.0.0.1" || host == "::1" || host == "localhost" || host == ""
}

// presentedToken pulls a session token from the cookie, the Authorization
// header, or the X-Session-Token header, in that order.
func presentedToken(r *http.Request) (token string, fromCookie bool) {
	if c, err := r.Cookie(SessionCookieName); err == nil && c.Value != "" {
		return c.Value, true
	}
	if h := r.Header.Get("Authorization"); h != "" {
		trimmed := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		// A virtual API key is not a session token; only accept sk-goroute-
		// prefixed session tokens here and let the key lane handle the rest.
		if trimmed != "" && !strings.HasPrefix(trimmed, "sk-goroute-") {
			return trimmed, false
		}
	}
	if h := r.Header.Get("X-Session-Token"); h != "" {
		return strings.TrimSpace(h), false
	}
	return "", false
}

// authMiddleware enforces dashboard login when at least one account exists.
//
// It is a no-op until an account is created, which keeps existing local
// installs working unchanged.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		store := auth.GetStore()
		if !store.HasUsers() {
			next.ServeHTTP(w, r)
			return
		}

		if authExemptPath(r.URL.Path) || isStaticAssetPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		token, fromCookie := presentedToken(r)
		if token == "" {
			// Let the CLI on this machine through only when the operator has
			// explicitly opted in; default is strict.
			if s.loopbackBypassEnabled() && isLoopbackRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			writeAuthError(w, http.StatusUnauthorized, "authentication required")
			return
		}

		sess, err := store.ValidateSession(token)
		if err != nil {
			writeAuthError(w, http.StatusUnauthorized, "session expired or invalid")
			return
		}

		// Cookie-authenticated mutations need a matching CSRF token, since a
		// cookie is ambient authority a cross-site form post could ride on.
		if fromCookie && isMutatingMethod(r.Method) {
			presented := r.Header.Get(CSRFHeaderName)
			if !store.ValidateCSRF(sess, presented) {
				writeAuthError(w, http.StatusForbidden, "invalid or missing CSRF token")
				return
			}
		}

		r.Header.Set("X-Auth-User", sess.Username)
		next.ServeHTTP(w, r)
	})
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// validateStudioSession reports whether the inference request carries a valid
// dashboard session as an explicit X-Session-Token header. It is used to accept
// a logged-in dashboard browser on the virtual-key-guarded inference lane (see
// bounceDashboardSession). Only an explicit header is honored — never the
// ambient cookie directly — so the /v1 lane keeps the same anti-CSRF posture as
// the rest of the dashboard.
func validateStudioSession(r *http.Request) error {
	token := strings.TrimSpace(r.Header.Get("X-Session-Token"))
	if token == "" {
		return auth.ErrSessionNotFound
	}
	_, err := auth.GetStore().ValidateSession(token)
	return err
}

func writeAuthError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error":   msg,
		"code":    "unauthorized",
		"success": false,
	})
}

// loopbackBypassEnabled reads the opt-in setting for local CLI access.
func (s *Server) loopbackBypassEnabled() bool {
	if s == nil {
		return false
	}
	return s.authLoopbackBypass.Load()
}

// SetAuthLoopbackBypass lets the serve command (or tests) toggle the bypass.
func (s *Server) SetAuthLoopbackBypass(enabled bool) {
	s.authLoopbackBypass.Store(enabled)
}

// persistSessionToken writes the session token to disk for CLI use.
func persistSessionToken(token string) {
	path := sessionTokenFile()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(token), 0600)
}

// clearPersistedSessionToken removes the on-disk CLI token.
func clearPersistedSessionToken() {
	path := sessionTokenFile()
	if path == "" {
		return
	}
	_ = os.Remove(path)
}
