package proxy

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestResolveBuildID(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"empty falls back to dev", "", "dev"},
		{"whitespace-only falls back to dev", "  \t ", "dev"},
		{"short commit unchanged", "7ae6e21", "7ae6e21"},
		{"12-char commit unchanged", "7ae6e2164a94", "7ae6e2164a94"},
		{"full 40-char sha shortened to 7", "7ae6e2164a948cc641daa8de0c02810d63b0e77b", "7ae6e21"},
		{"13-char hex shortened to 7", "7ae6e2164a948", "7ae6e21"},
		{"uppercase hex shortened", "7AE6E2164A948CC64", "7AE6E21"},
		{"surrounding whitespace trimmed", " 7ae6e21 ", "7ae6e21"},
		{"non-hex long value unchanged", "dev-build-2026-xyz", "dev-build-2026-xyz"},
		{"dev fallback unchanged", "dev", "dev"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveBuildID(tc.raw); got != tc.want {
				t.Errorf("resolveBuildID(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestBuildInfoEndpointStamped(t *testing.T) {
	srv, _ := newAuthTestServer(t)
	// A full SHA must surface in the short display form.
	srv.SetBuildInfo("0.7.0", "7ae6e2164a948cc641daa8de0c02810d63b0e77b")

	w := doJSON(t, srv.Handler(), http.MethodGet, "/api/build-info", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/build-info = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body buildInfoResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode build-info: %v", err)
	}
	if body.Build != "7ae6e21" {
		t.Errorf("build = %q, want %q", body.Build, "7ae6e21")
	}
	if body.Version != "0.7.0" {
		t.Errorf("version = %q, want %q", body.Version, "0.7.0")
	}
}

func TestBuildInfoEndpointUnstampedFallback(t *testing.T) {
	srv, _ := newAuthTestServer(t)
	// No SetBuildInfo call: an unstamped/dev build must still answer sanely.

	w := doJSON(t, srv.Handler(), http.MethodGet, "/api/build-info", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/build-info = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode build-info: %v", err)
	}
	if body["build"] != "dev" {
		t.Errorf("build = %v, want %q", body["build"], "dev")
	}
	if _, ok := body["version"]; ok {
		t.Errorf("version = %v, want omitted when never set", body["version"])
	}
}

func TestBuildInfoRequiresLoginWhenAccountExists(t *testing.T) {
	srv, store := newAuthTestServer(t)
	// The auth store is process-global: remove the account afterwards so
	// later tests that assume login is disabled are not locked out.
	t.Cleanup(func() {
		for _, name := range store.ListUsernames() {
			_ = store.DeleteUser(name)
		}
	})
	srv.SetBuildInfo("0.7.0", "7ae6e21")
	if err := store.SetPassword("admin", "correct-horse-battery"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	h := srv.Handler()

	// Same posture as /api/settings: no session, no build identity.
	if w := doJSON(t, h, http.MethodGet, "/api/build-info", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/build-info = %d, want 401", w.Code)
	}

	// A real login unlocks it.
	w := doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin", "password": "correct-horse-battery",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("login = %d, want 200: %s", w.Code, w.Body.String())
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

	w = doJSON(t, h, http.MethodGet, "/api/build-info", nil, sessionCookie)
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated GET /api/build-info = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body buildInfoResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode build-info: %v", err)
	}
	if body.Build != "7ae6e21" {
		t.Errorf("build = %q, want %q", body.Build, "7ae6e21")
	}
}
