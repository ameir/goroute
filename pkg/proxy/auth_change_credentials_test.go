package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// loginForChange seeds admin/correct-horse-battery, logs in through the real
// endpoint, and returns the handler, session cookie, and CSRF token.
func loginForChange(t *testing.T) (http.Handler, *http.Cookie, string, string) {
	t.Helper()
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	h := srv.Handler()

	w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("login = %d, want 200: %s", w.Code, w.Body.String())
	}
	var login struct {
		Token     string `json:"token"`
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("missing session cookie")
	}
	return h, cookie, login.Token, login.CSRFToken
}

// postChangeCredentials issues a cookie-authenticated change request with an
// explicit CSRF header (the dashboard's apiFetch shape).
func postChangeCredentials(t *testing.T, h http.Handler, cookie *http.Cookie, csrf string, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	blob, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/change-credentials", bytes.NewReader(blob))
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

func TestChangeCredentialsPasswordFlowRevokesSession(t *testing.T) {
	h, cookie, token, csrf := loginForChange(t)

	w := postChangeCredentials(t, h, cookie, csrf, map[string]string{
		"currentPassword": "correct-horse-battery",
		"newPassword":     "a-brand-new-password",
		"confirmPassword": "a-brand-new-password",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("change password = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Success        bool   `json:"success"`
		Username       string `json:"username"`
		SessionRevoked bool   `json:"sessionRevoked"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode change response: %v", err)
	}
	if !resp.Success || resp.Username != "admin" || !resp.SessionRevoked {
		t.Fatalf("unexpected change response: %+v", resp)
	}
	for _, secret := range []string{"correct-horse-battery", "a-brand-new-password", token, csrf} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("change response leaked a secret")
		}
	}
	// The cookie is cleared and the old token no longer authenticates.
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName && c.MaxAge >= 0 && c.Value != "" {
			t.Fatalf("session cookie not cleared: %+v", c)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-change token = %d, want 401", rec.Code)
	}

	// Old password is rejected at login; the new one is accepted.
	if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	}); w.Code != http.StatusUnauthorized {
		t.Fatalf("login with old password = %d, want 401", w.Code)
	}
	if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "a-brand-new-password",
	}); w.Code != http.StatusOK {
		t.Fatalf("login with new password = %d, want 200: %s", w.Code, w.Body.String())
	}
}

func TestChangeCredentialsUsernameAndPassword(t *testing.T) {
	h, cookie, _, csrf := loginForChange(t)

	w := postChangeCredentials(t, h, cookie, csrf, map[string]string{
		"currentPassword": "correct-horse-battery",
		"newUsername":     "alice",
		"newPassword":     "a-brand-new-password",
		"confirmPassword": "a-brand-new-password",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("change credentials = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Username string `json:"username"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Username != "alice" {
		t.Fatalf("response username = %q, want alice", resp.Username)
	}

	// Old name is gone even with the new password; new name + new password works.
	if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "a-brand-new-password",
	}); w.Code != http.StatusUnauthorized {
		t.Fatalf("login as old username = %d, want 401", w.Code)
	}
	if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "alice", "password": "a-brand-new-password",
	}); w.Code != http.StatusOK {
		t.Fatalf("login as new username = %d, want 200: %s", w.Code, w.Body.String())
	}
	// Unchanged password path: the old password must not work for the new name.
	if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "alice", "password": "correct-horse-battery",
	}); w.Code != http.StatusUnauthorized {
		t.Fatalf("login with previous password = %d, want 401", w.Code)
	}
}

func TestChangeCredentialsRejectsWrongCurrentAndMismatch(t *testing.T) {
	h, cookie, _, csrf := loginForChange(t)

	cases := []struct {
		name string
		body map[string]string
	}{
		{"wrong current password", map[string]string{
			"currentPassword": "not-the-password",
			"newPassword":     "a-brand-new-password", "confirmPassword": "a-brand-new-password",
		}},
		{"confirmation mismatch", map[string]string{
			"currentPassword": "correct-horse-battery",
			"newPassword":     "a-brand-new-password", "confirmPassword": "something-else-entirely",
		}},
		{"missing confirmation", map[string]string{
			"currentPassword": "correct-horse-battery",
			"newPassword":     "a-brand-new-password",
		}},
		{"missing current password", map[string]string{
			"newPassword": "a-brand-new-password", "confirmPassword": "a-brand-new-password",
		}},
		{"weak new password", map[string]string{
			"currentPassword": "correct-horse-battery",
			"newPassword":     "short", "confirmPassword": "short",
		}},
		{"invalid new username", map[string]string{
			"currentPassword": "correct-horse-battery",
			"newUsername":     "bad name!",
		}},
		{"nothing to change", map[string]string{
			"currentPassword": "correct-horse-battery",
			"newUsername":     "admin",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := postChangeCredentials(t, h, cookie, csrf, tc.body)
			if w.Code == http.StatusOK {
				t.Fatalf("change accepted, want rejection: %s", w.Body.String())
			}
			if tc.name == "wrong current password" && w.Code != http.StatusUnauthorized {
				t.Fatalf("wrong current password = %d, want 401: %s", w.Code, w.Body.String())
			}
			if w.Code != http.StatusUnauthorized && w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 or 401: %s", w.Code, w.Body.String())
			}
			// Credentials are unchanged after every rejection.
			if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
				"username": "admin", "password": "correct-horse-battery",
			}); w.Code != http.StatusOK {
				t.Fatalf("original credentials broken after rejection: %d", w.Code)
			}
		})
	}
}

func TestChangeCredentialsRequiresAuthAndCSRF(t *testing.T) {
	h, cookie, _, csrf := loginForChange(t)
	body := map[string]string{
		"currentPassword": "correct-horse-battery",
		"newPassword":     "a-brand-new-password", "confirmPassword": "a-brand-new-password",
	}

	// Unauthenticated: refused by the auth middleware before the handler.
	if w := postChangeCredentials(t, h, nil, "", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated change = %d, want 401: %s", w.Code, w.Body.String())
	}

	// Cookie-authenticated mutation without CSRF: refused like other mutations.
	if w := postChangeCredentials(t, h, cookie, "", body); w.Code != http.StatusForbidden {
		t.Fatalf("change without CSRF = %d, want 403: %s", w.Code, w.Body.String())
	}

	// With the CSRF header it goes through (proving the 403 above was CSRF,
	// not a broken route).
	if w := postChangeCredentials(t, h, cookie, csrf, body); w.Code != http.StatusOK {
		t.Fatalf("change with CSRF = %d, want 200: %s", w.Code, w.Body.String())
	}
}

func TestChangeCredentialsUsernameTakenReturnsGenericCredentialsError(t *testing.T) {
	srv, store := newAuthTestServer(t)
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword admin: %v", err)
	}
	if err := store.SetPassword("alice", "another-good-password"); err != nil {
		t.Fatalf("SetPassword alice: %v", err)
	}
	h := srv.Handler()

	w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	})
	var login struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &login)
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName {
			cookie = c
		}
	}

	w = postChangeCredentials(t, h, cookie, login.CSRFToken, map[string]string{
		"currentPassword": "correct-horse-battery",
		"newUsername":     "alice",
	})
	// Anti-enumeration: same generic credentials error as login, never a
	// taken-name confirmation.
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("rename to taken username = %d, want 401: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "already taken") {
		t.Fatalf("rename to taken username leaked existence: %s", w.Body.String())
	}
	var errBody map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode taken-name error: %v", err)
	}
	if errBody["error"] != "invalid username or password" {
		t.Fatalf("taken-name error = %v, want generic credentials error", errBody["error"])
	}
	// Both accounts are untouched by the rejected rename.
	if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	}); w.Code != http.StatusOK {
		t.Fatalf("admin login after rejected rename = %d, want 200", w.Code)
	}
	if w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "alice", "password": "another-good-password",
	}); w.Code != http.StatusOK {
		t.Fatalf("alice login after rejected rename = %d, want 200", w.Code)
	}
}
