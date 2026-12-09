package opencode

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRefreshLocalCredential(t *testing.T) {
	var gotGrantType, gotClientID, gotRefresh string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/device/token" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		gotGrantType = r.PostForm.Get("grant_type")
		gotClientID = r.PostForm.Get("client_id")
		gotRefresh = r.PostForm.Get("refresh_token")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"st_new","refresh_token":"rt_new","expires_in":3600,"org_id":"org_new"}`))
	}))
	defer srv.Close()

	p := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	prev := localOpenCodeCredential{
		access:  "st_old",
		refresh: "rt_old",
		orgID:   "org_old",
		server:  srv.URL,
		expires: time.Now().UnixMilli() - 1000, // expired
	}
	next, ok := p.refreshLocalCredential(prev)
	if !ok {
		t.Fatal("refresh failed")
	}
	if gotGrantType != "refresh_token" || gotClientID != "opencode-cli" || gotRefresh != "rt_old" {
		t.Errorf("bad refresh request: grant=%q client=%q refresh=%q", gotGrantType, gotClientID, gotRefresh)
	}
	if next.access != "st_new" || next.refresh != "rt_new" || next.orgID != "org_new" {
		t.Errorf("bad refreshed credential: %+v", next)
	}
	if next.expires <= time.Now().UnixMilli() {
		t.Errorf("expiry not advanced: %d", next.expires)
	}
	// Cached in memory.
	if c := p.localOpenCodeAuth(); c.access != "st_new" {
		t.Errorf("refreshed credential not cached: %q", c.access)
	}
}

func TestRefreshLocalCredentialFailureKeepsPrev(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer srv.Close()
	p := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	prev := localOpenCodeCredential{access: "st_old", refresh: "rt_old", server: srv.URL, expires: time.Now().UnixMilli() - 1000}
	if _, ok := p.refreshLocalCredential(prev); ok {
		t.Fatal("refresh should fail on 400")
	}
}

func TestAuthForRequestUsesCredentialOrDefaults(t *testing.T) {
	// Isolate from the real opencode.db.
	t.Setenv("HOME", t.TempDir())

	// With an OAuth credential present, authForRequest returns it.
	p := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	p.mu.Lock()
	p.localCred = localOpenCodeCredential{access: "st_test", expires: time.Now().UnixMilli() + 3600_000}
	p.localCredAt = time.Now()
	p.mu.Unlock()
	if key, _ := p.authForRequest(); key != "st_test" {
		t.Errorf("authForRequest with credential = %q, want st_test", key)
	}

	// Without one, it returns "" and the caller falls back to Bearer public.
	bare := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	if key, _ := bare.authForRequest(); key != "" {
		t.Errorf("authForRequest with no credential = %q, want empty (Bearer public)", key)
	}
}
