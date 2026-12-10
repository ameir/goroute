package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// seedPasswordUsers creates root and alice accounts on a fresh test server
// and returns its handler and auth store.
func seedPasswordUsers(t *testing.T) (http.Handler, *Server) {
	t.Helper()
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("root", "root-correct-password"); err != nil {
		t.Fatalf("SetPassword root: %v", err)
	}
	if err := store.SetPassword("alice", "alice-correct-password"); err != nil {
		t.Fatalf("SetPassword alice: %v", err)
	}
	// Leave the shared global store with no accounts: later tests in this
	// package that build a server without clearing users assume login is
	// disabled, and this file sorts after auth_middleware_test.go (whose
	// last test happens to leave no users).
	t.Cleanup(func() {
		for _, name := range store.ListUsernames() {
			_ = store.DeleteUser(name)
		}
	})
	return srv.Handler(), srv
}

// loginAsUser logs in from remoteAddr and returns the session cookie, bearer
// token, and CSRF token.
func loginAsUser(t *testing.T, h http.Handler, remoteAddr, username, password string) (*http.Cookie, string, string) {
	t.Helper()
	blob, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(blob))
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login as %s = %d, want 200: %s", username, rec.Code, rec.Body.String())
	}
	var login struct {
		Token     string `json:"token"`
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &login); err != nil {
		t.Fatalf("decode login as %s: %v", username, err)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookieName {
			cookie = c
		}
	}
	if cookie == nil || login.Token == "" || login.CSRFToken == "" {
		t.Fatalf("incomplete login as %s", username)
	}
	return cookie, login.Token, login.CSRFToken
}

// tryLoginAsUser attempts a login from the default httptest address and
// returns the status code.
func tryLoginAsUser(t *testing.T, h http.Handler, username, password string) int {
	t.Helper()
	return doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": username, "password": password,
	}).Code
}

// tryLoginFrom attempts a login from remoteAddr and returns the status code.
func tryLoginFrom(h http.Handler, remoteAddr, username, password string) int {
	blob, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(blob))
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// postSetPassword issues a POST /api/auth/password from remoteAddr with an
// optional cookie and CSRF header.
func postSetPassword(t *testing.T, h http.Handler, remoteAddr string, cookie *http.Cookie, csrf string, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	blob, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/password", bytes.NewReader(blob))
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	if csrf != "" {
		req.Header.Set(CSRFHeaderName, csrf)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestSetPasswordEndpointCannotChangeAnotherAccount is the regression test
// for the pre-existing takeover flaw: a signed-in alice must not be able to
// set root's password, even when she supplies her own correct current
// password.
func TestSetPasswordEndpointCannotChangeAnotherAccount(t *testing.T) {
	h, _ := seedPasswordUsers(t)
	cookie, _, csrf := loginAsUser(t, h, "192.0.2.1:1234", "alice", "alice-correct-password")

	w := postSetPassword(t, h, "192.0.2.1:1234", cookie, csrf, map[string]string{
		"username":        "root",
		"password":        "attacker-password",
		"currentPassword": "alice-correct-password",
	})
	if w.Code == http.StatusOK {
		t.Fatalf("alice set root's password, want rejection: %s", w.Body.String())
	}
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("cross-account password change = %d, want 401: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "already") || strings.Contains(w.Body.String(), "not found") {
		t.Fatalf("cross-account response leaked account state: %s", w.Body.String())
	}

	// Root's password is unchanged; the attacker's password was not set.
	if code := tryLoginAsUser(t, h, "root", "root-correct-password"); code != http.StatusOK {
		t.Fatalf("root login with original password = %d, want 200", code)
	}
	if code := tryLoginAsUser(t, h, "root", "attacker-password"); code != http.StatusUnauthorized {
		t.Fatalf("root login with attacker password = %d, want 401", code)
	}
	// Alice's own password is also unchanged.
	if code := tryLoginAsUser(t, h, "alice", "alice-correct-password"); code != http.StatusOK {
		t.Fatalf("alice login with original password = %d, want 200", code)
	}
}

func TestSetPasswordEndpointRequiresCurrentForOwnAccount(t *testing.T) {
	h, _ := seedPasswordUsers(t)
	cookie, token, csrf := loginAsUser(t, h, "192.0.2.1:1234", "alice", "alice-correct-password")

	// Missing current password.
	w := postSetPassword(t, h, "192.0.2.1:1234", cookie, csrf, map[string]string{
		"username": "alice",
		"password": "a-brand-new-password",
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing current password = %d, want 400: %s", w.Code, w.Body.String())
	}

	// Wrong current password.
	w = postSetPassword(t, h, "192.0.2.1:1234", cookie, csrf, map[string]string{
		"username":        "alice",
		"password":        "a-brand-new-password",
		"currentPassword": "not-the-password",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong current password = %d, want 401: %s", w.Code, w.Body.String())
	}

	// Neither rejection changed the password.
	if code := tryLoginAsUser(t, h, "alice", "alice-correct-password"); code != http.StatusOK {
		t.Fatalf("alice login after rejections = %d, want 200", code)
	}
	if code := tryLoginAsUser(t, h, "alice", "a-brand-new-password"); code != http.StatusUnauthorized {
		t.Fatalf("alice login with rejected new password = %d, want 401", code)
	}

	// Correct current password rotates the password and revokes sessions.
	w = postSetPassword(t, h, "192.0.2.1:1234", cookie, csrf, map[string]string{
		"username":        "alice",
		"password":        "a-brand-new-password",
		"currentPassword": "alice-correct-password",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("own password change = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Success        bool   `json:"success"`
		Username       string `json:"username"`
		SessionRevoked bool   `json:"sessionRevoked"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode password change response: %v", err)
	}
	if !resp.Success || resp.Username != "alice" || !resp.SessionRevoked {
		t.Fatalf("unexpected password change response: %+v", resp)
	}
	for _, secret := range []string{"alice-correct-password", "a-brand-new-password", token, csrf} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("password change response leaked a secret")
		}
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName && c.MaxAge >= 0 && c.Value != "" {
			t.Fatalf("session cookie not cleared: %+v", c)
		}
	}

	// The pre-change bearer token no longer authenticates.
	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-change token = %d, want 401", rec.Code)
	}

	if code := tryLoginAsUser(t, h, "alice", "alice-correct-password"); code != http.StatusUnauthorized {
		t.Fatalf("login with old password = %d, want 401", code)
	}
	if code := tryLoginAsUser(t, h, "alice", "a-brand-new-password"); code != http.StatusOK {
		t.Fatalf("login with new password = %d, want 200", code)
	}
}

func TestSetPasswordEndpointRequiresAuthAndCSRF(t *testing.T) {
	h, srv := seedPasswordUsers(t)
	cookie, _, csrf := loginAsUser(t, h, "192.0.2.1:1234", "alice", "alice-correct-password")
	body := map[string]string{
		"username":        "alice",
		"password":        "a-brand-new-password",
		"currentPassword": "alice-correct-password",
	}

	// Unauthenticated: refused by the auth middleware.
	if w := postSetPassword(t, h, "192.0.2.1:1234", nil, "", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated password change = %d, want 401: %s", w.Code, w.Body.String())
	}

	// Cookie without CSRF: refused like other cookie mutations.
	if w := postSetPassword(t, h, "192.0.2.1:1234", cookie, "", body); w.Code != http.StatusForbidden {
		t.Fatalf("password change without CSRF = %d, want 403: %s", w.Code, w.Body.String())
	}

	// Loopback bypass without a token: middleware lets it through, but the
	// handler re-resolves the session and refuses (same as
	// change-credentials).
	srv.SetAuthLoopbackBypass(true)
	if w := postSetPassword(t, h, "127.0.0.1:54321", nil, "", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("loopback-bypass password change without session = %d, want 401: %s", w.Code, w.Body.String())
	}
	srv.SetAuthLoopbackBypass(false)

	// With cookie + CSRF it goes through.
	if w := postSetPassword(t, h, "192.0.2.1:1234", cookie, csrf, body); w.Code != http.StatusOK {
		t.Fatalf("password change with CSRF = %d, want 200: %s", w.Code, w.Body.String())
	}
}

// TestChangeCredentialsThrottlesWrongCurrentPassword proves the login
// limiter engages on change-credentials current-password attempts. A unique
// client address isolates the global limiter for this test.
func TestChangeCredentialsThrottlesWrongCurrentPassword(t *testing.T) {
	h, _ := seedPasswordUsers(t)
	addr := "198.51.100.201:1234"
	cookie, _, csrf := loginAsUser(t, h, addr, "alice", "alice-correct-password")

	wrong := map[string]string{
		"currentPassword": "not-the-password",
		"newPassword":     "a-brand-new-password",
		"confirmPassword": "a-brand-new-password",
	}
	for i := 0; i < loginMaxFails; i++ {
		w := postChangeCredentialsFrom(t, h, addr, cookie, csrf, wrong)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong current attempt %d = %d, want 401: %s", i+1, w.Code, w.Body.String())
		}
	}
	// The next attempt is throttled before the password is even checked,
	// even with the correct current password.
	correct := map[string]string{
		"currentPassword": "alice-correct-password",
		"newPassword":     "a-brand-new-password",
		"confirmPassword": "a-brand-new-password",
	}
	if w := postChangeCredentialsFrom(t, h, addr, cookie, csrf, correct); w.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled correct attempt = %d, want 429: %s", w.Code, w.Body.String())
	}

	// The password was never changed (verified from a different address,
	// which the limiter does not block).
	if code := tryLoginFrom(h, "198.51.100.203:1234", "alice", "alice-correct-password"); code != http.StatusOK {
		t.Fatalf("alice login after throttling = %d, want 200", code)
	}
	if code := tryLoginFrom(h, "198.51.100.203:1234", "alice", "a-brand-new-password"); code != http.StatusUnauthorized {
		t.Fatalf("alice login with throttled new password = %d, want 401", code)
	}
}

// TestSetPasswordEndpointThrottlesWrongCurrentPassword proves the same
// login limiter engages on /api/auth/password current-password attempts.
func TestSetPasswordEndpointThrottlesWrongCurrentPassword(t *testing.T) {
	h, _ := seedPasswordUsers(t)
	addr := "198.51.100.202:1234"
	cookie, _, csrf := loginAsUser(t, h, addr, "alice", "alice-correct-password")

	wrong := map[string]string{
		"username":        "alice",
		"password":        "a-brand-new-password",
		"currentPassword": "not-the-password",
	}
	for i := 0; i < loginMaxFails; i++ {
		w := postSetPassword(t, h, addr, cookie, csrf, wrong)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong current attempt %d = %d, want 401: %s", i+1, w.Code, w.Body.String())
		}
	}
	correct := map[string]string{
		"username":        "alice",
		"password":        "a-brand-new-password",
		"currentPassword": "alice-correct-password",
	}
	if w := postSetPassword(t, h, addr, cookie, csrf, correct); w.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled correct attempt = %d, want 429: %s", w.Code, w.Body.String())
	}

	if code := tryLoginFrom(h, "198.51.100.204:1234", "alice", "alice-correct-password"); code != http.StatusOK {
		t.Fatalf("alice login after throttling = %d, want 200", code)
	}
	if code := tryLoginFrom(h, "198.51.100.204:1234", "alice", "a-brand-new-password"); code != http.StatusUnauthorized {
		t.Fatalf("alice login with throttled new password = %d, want 401", code)
	}
}

// postChangeCredentialsFrom is postChangeCredentials with an explicit
// RemoteAddr (for limiter-isolated tests).
func postChangeCredentialsFrom(t *testing.T, h http.Handler, remoteAddr string, cookie *http.Cookie, csrf string, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	blob, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/change-credentials", bytes.NewReader(blob))
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	if csrf != "" {
		req.Header.Set(CSRFHeaderName, csrf)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
