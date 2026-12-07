package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ziuus/goroute/pkg/auth"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// newAuthTestServer builds a server over the package test database and returns
// it with a fresh auth store so each test starts from a known state.
func newAuthTestServer(t *testing.T) (*Server, *auth.Store) {
	t.Helper()
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	store := auth.GetStore()
	// Clear any accounts left by a previous test in this package.
	for _, name := range store.ListUsernames() {
		_ = store.DeleteUser(name)
	}
	return srv, store
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		blob, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(blob)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestAuthDisabledWhenNoAccounts(t *testing.T) {
	srv, store := newAuthTestServer(t)
	if store.HasUsers() {
		t.Fatal("test precondition: expected no accounts")
	}
	h := srv.Handler()

	// Management API is open when no account exists.
	if w := doJSON(t, h, http.MethodGet, "/api/settings", nil); w.Code != http.StatusOK {
		t.Fatalf("GET /api/settings without accounts = %d, want 200: %s", w.Code, w.Body.String())
	}

	// Session endpoint reports that login is not required.
	w := doJSON(t, h, http.MethodGet, "/api/auth/session", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/auth/session = %d, want 200", w.Code)
	}
	var sess map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if sess["loginRequired"] != false {
		t.Fatalf("loginRequired = %v, want false", sess["loginRequired"])
	}
	if sess["authenticated"] != true {
		t.Fatalf("authenticated = %v, want true when login is disabled", sess["authenticated"])
	}
}

func TestManagementAPIRequiresLoginOnceAccountExists(t *testing.T) {
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	h := srv.Handler()

	w := doJSON(t, h, http.MethodGet, "/api/settings", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/settings = %d, want 401", w.Code)
	}

	var errBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if errBody["code"] != "unauthorized" {
		t.Fatalf("error code = %v, want unauthorized", errBody["code"])
	}
}

func TestLoginFlowGrantsAccess(t *testing.T) {
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	h := srv.Handler()

	// Wrong password is rejected.
	w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "nope",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("bad login = %d, want 401", w.Code)
	}

	// Correct password returns a session cookie and CSRF token.
	w = doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("login = %d, want 200: %s", w.Code, w.Body.String())
	}

	var login struct {
		Success   bool   `json:"success"`
		Username  string `json:"username"`
		Token     string `json:"token"`
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	if !login.Success || login.Username != "admin" || login.Token == "" || login.CSRFToken == "" {
		t.Fatalf("incomplete login response: %+v", login)
	}

	var sessionCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("login did not set the session cookie")
	}
	if !sessionCookie.HttpOnly {
		t.Fatal("session cookie must be HttpOnly")
	}

	// The cookie now unlocks the management API.
	if w := doJSON(t, h, http.MethodGet, "/api/settings", nil, sessionCookie); w.Code != http.StatusOK {
		t.Fatalf("authenticated GET /api/settings = %d, want 200: %s", w.Code, w.Body.String())
	}

	// The bearer token works too, for programmatic clients.
	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	req.Header.Set("Authorization", "Bearer "+login.Token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer-token GET /api/settings = %d, want 200", rec.Code)
	}
}

func TestCookieMutationsRequireCSRFToken(t *testing.T) {
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	h := srv.Handler()

	w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	})
	var login struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &login)

	var sessionCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("missing session cookie")
	}

	// Cookie-authenticated mutation without the CSRF header is refused.
	if w := doJSON(t, h, http.MethodPatch, "/api/settings", map[string]any{"debugMode": true}, sessionCookie); w.Code != http.StatusForbidden {
		t.Fatalf("PATCH without CSRF = %d, want 403: %s", w.Code, w.Body.String())
	}

	// With the header it goes through.
	blob, _ := json.Marshal(map[string]any{"debugMode": false})
	req := httptest.NewRequest(http.MethodPatch, "/api/settings", bytes.NewReader(blob))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(CSRFHeaderName, login.CSRFToken)
	req.AddCookie(sessionCookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH with CSRF = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

func TestInferenceEndpointsBypassSessionAuth(t *testing.T) {
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	h := srv.Handler()

	// /v1/models is guarded by virtual API keys, not by the dashboard session.
	w := doJSON(t, h, http.MethodGet, "/v1/models", nil)
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("/v1/models must not require a dashboard session, got 401: %s", w.Body.String())
	}
	if w.Code != http.StatusOK {
		t.Fatalf("/v1/models = %d, want 200", w.Code)
	}

	// Health checks stay open for load balancers and the CLI.
	if w := doJSON(t, h, http.MethodGet, "/health", nil); w.Code != http.StatusOK {
		t.Fatalf("/health = %d, want 200", w.Code)
	}
}

func TestLogoutRevokesSession(t *testing.T) {
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	h := srv.Handler()

	w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	})
	var login struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &login)

	var sessionCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName {
			sessionCookie = c
		}
	}

	if w := doJSON(t, h, http.MethodPost, "/api/auth/logout", nil, sessionCookie); w.Code != http.StatusOK {
		t.Fatalf("logout = %d, want 200", w.Code)
	}

	// The old token no longer works.
	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	req.Header.Set("Authorization", "Bearer "+login.Token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("post-logout token = %d, want 401", rec.Code)
	}
}

func TestSetPasswordEndpointBootstrapsFromLoopback(t *testing.T) {
	srv, store := newAuthTestServer(t)
	h := srv.Handler()

	// httptest.NewRequest defaults RemoteAddr to 192.0.2.1:1234, so this
	// exercises the non-loopback rejection path.
	w := doJSON(t, h, http.MethodPost, "/api/auth/password", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("remote bootstrap = %d, want 403", w.Code)
	}
	if store.HasUsers() {
		t.Fatal("rejected bootstrap must not create an account")
	}

	// From loopback it succeeds.
	blob, _ := json.Marshal(map[string]string{"username": "admin", "password": "correct-horse-battery"})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/password", bytes.NewReader(blob))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback bootstrap = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !store.HasUsers() {
		t.Fatal("loopback bootstrap did not create the account")
	}
}

func TestWeakPasswordRejectedByEndpoint(t *testing.T) {
	srv, _ := newAuthTestServer(t)
	h := srv.Handler()

	blob, _ := json.Marshal(map[string]string{"username": "admin", "password": "tiny"})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/password", bytes.NewReader(blob))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("weak password = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}
