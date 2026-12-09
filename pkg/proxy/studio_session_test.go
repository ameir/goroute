package proxy

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/auth"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// newStudioTestServer builds a server locked down with require_api_key and one
// registered virtual key, so RequiresKey() is true.
func newStudioTestServer(t *testing.T) *Server {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.DefaultConfig()
	cfg.Server.RequireAPIKey = true
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, "")
	km := srv.keyManager()
	if km == nil {
		t.Fatal("key manager nil")
	}
	if _, err := km.CreateKey("studio-test", nil, 0); err != nil {
		t.Fatalf("create key: %v", err)
	}
	return srv
}

// TestStudioSessionAcceptedOnInferenceLane verifies that a logged-in dashboard
// session, promoted to X-Session-Token by bounceDashboardSession, satisfies the
// virtual-key gate on /v1/chat/completions from a non-loopback address — no
// virtual key required.
func TestStudioSessionAcceptedOnInferenceLane(t *testing.T) {
	srv := newStudioTestServer(t)

	store := auth.GetStore()
	for _, name := range store.ListUsernames() {
		_ = store.DeleteUser(name)
	}
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	sess, err := store.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	h := srv.Handler()
	body := `{"model":"dummy/model","messages":[{"role":"user","content":"hi"}]}`

	// Without a session cookie: the virtual-key gate must reject with the same
	// "missing API key" message a remote curl sees.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:54321" // non-loopback
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no session: status = %d, want 401; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "missing API key") {
		t.Fatalf("no session: body missing 'missing API key': %s", w.Body.String())
	}

	// With the session cookie (non-loopback): the bounce promotes it to
	// X-Session-Token and the gate accepts. No provider is registered, so the
	// request must fail downstream (not 401), proving auth passed.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	req2.RemoteAddr = "203.0.113.7:54321"
	req2.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sess.Token})
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code == http.StatusUnauthorized {
		t.Fatalf("with session: got 401, want auth to pass; body=%s", w2.Body.String())
	}
	if strings.Contains(w2.Body.String(), "missing API key") {
		t.Fatalf("with session: still missing-key error: %s", w2.Body.String())
	}
}

// TestStudioSessionRejectsBadCookie proves the fallback only accepts a real
// session, not any cookie value.
func TestStudioSessionRejectsBadCookie(t *testing.T) {
	srv := newStudioTestServer(t)
	h := srv.Handler()
	body := `{"model":"dummy/model","messages":[{"role":"user","content":"hi"}]}`

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:54321"
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "not-a-real-session"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("bad cookie: status = %d, want 401; body=%s", w.Code, w.Body.String())
	}
}

// TestBounceDoesNotShadowExplicitAuthKey ensures a request presenting a real
// virtual key is not overwritten by an ambient session cookie.
func TestBounceDoesNotShadowExplicitAuthKey(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer sk-goroute-real")
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "session"})
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if got := req.Header.Get("X-Session-Token"); got != "" {
			t.Errorf("explicit sk-goroute key was shadowed: X-Session-Token=%q", got)
		}
	})
	bounceDashboardSession(next).ServeHTTP(httptest.NewRecorder(), r)
}
