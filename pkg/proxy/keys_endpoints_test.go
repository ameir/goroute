package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// newKeysTestServer builds a server whose key manager is backed by a temp
// config file, so the key endpoints can be exercised over real HTTP.
func newKeysTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.DefaultConfig()
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	srv := NewServer(router.NewRouter(), quota.NewLimiter(), true)
	srv.SetConfigPaths(cfgPath, "")

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func doKeysJSON(t *testing.T, method, url, body string) (*http.Response, map[string]interface{}) {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Loopback so the auth middleware leaves the management API open in tests.
	req.RemoteAddr = "127.0.0.1:12345"

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()

	var out map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

// TestRevokeKeyEndpointLifecycle covers the contract the dashboard panel
// depends on: create returns the raw secret once, list redacts it, and revoke
// removes it.
func TestRevokeKeyEndpointLifecycle(t *testing.T) {
	ts := newKeysTestServer(t)

	// Create.
	resp, body := doKeysJSON(t, http.MethodPost, ts.URL+"/api/keys",
		`{"name":"panel-test","allowed_models":["gpt-*"],"max_rpm":30,"expires_in_days":7}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create status = %d, want 200", resp.StatusCode)
	}
	keyObj, ok := body["key"].(map[string]interface{})
	if !ok {
		t.Fatalf("create response missing key object: %v", body)
	}
	raw, _ := keyObj["key"].(string)
	id, _ := keyObj["id"].(string)
	if raw == "" || id == "" {
		t.Fatalf("create returned empty key/id: %v", keyObj)
	}
	if !strings.HasPrefix(raw, "sk-goroute-") {
		t.Fatalf("raw key = %q, want sk-goroute- prefix", raw)
	}

	// List must redact, never echo the secret.
	resp, body = doKeysJSON(t, http.MethodGet, ts.URL+"/api/keys", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d, want 200", resp.StatusCode)
	}
	keys, _ := body["keys"].([]interface{})
	if len(keys) != 1 {
		t.Fatalf("list returned %d keys, want 1", len(keys))
	}
	listed := keys[0].(map[string]interface{})
	displayed, _ := listed["key"].(string)
	if displayed == raw {
		t.Fatal("list returned the raw secret")
	}
	if !strings.Contains(displayed, "...") {
		t.Fatalf("listed key %q is not redacted", displayed)
	}

	// Revoke.
	resp, body = doKeysJSON(t, http.MethodDelete, ts.URL+"/api/keys/"+id, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200", resp.StatusCode)
	}
	if body["status"] != "ok" {
		t.Fatalf("revoke body = %v", body)
	}

	// Gone from the listing.
	_, body = doKeysJSON(t, http.MethodGet, ts.URL+"/api/keys", "")
	keys, _ = body["keys"].([]interface{})
	if len(keys) != 0 {
		t.Fatalf("key still listed after revoke: %v", keys)
	}
}

// TestRevokeUnknownKeyReturns404 guards the bug where revoking a missing key
// reported 500, which made the UI unable to distinguish "already gone" from a
// genuine failure.
func TestRevokeUnknownKeyReturns404(t *testing.T) {
	ts := newKeysTestServer(t)

	resp, _ := doKeysJSON(t, http.MethodDelete, ts.URL+"/api/keys/key_does_not_exist", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoke unknown key status = %d, want 404", resp.StatusCode)
	}
}

// TestUpdateKeyEndpointTogglesActive proves the panel's enable/disable control
// works over HTTP.
func TestUpdateKeyEndpointTogglesActive(t *testing.T) {
	ts := newKeysTestServer(t)

	_, body := doKeysJSON(t, http.MethodPost, ts.URL+"/api/keys", `{"name":"toggle-me"}`)
	keyObj := body["key"].(map[string]interface{})
	id := keyObj["id"].(string)

	resp, body := doKeysJSON(t, http.MethodPatch, ts.URL+"/api/keys/"+id, `{"is_active":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch status = %d, want 200", resp.StatusCode)
	}
	updated := body["key"].(map[string]interface{})
	if updated["is_active"] != false {
		t.Fatalf("is_active = %v, want false", updated["is_active"])
	}

	resp, body = doKeysJSON(t, http.MethodPatch, ts.URL+"/api/keys/"+id, `{"is_active":true}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-enable status = %d, want 200", resp.StatusCode)
	}
	updated = body["key"].(map[string]interface{})
	if updated["is_active"] != true {
		t.Fatalf("is_active = %v, want true", updated["is_active"])
	}
}

// TestUpdateUnknownKeyReturns404 mirrors the revoke case for PATCH.
func TestUpdateUnknownKeyReturns404(t *testing.T) {
	ts := newKeysTestServer(t)

	resp, _ := doKeysJSON(t, http.MethodPatch, ts.URL+"/api/keys/key_nope", `{"is_active":false}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("patch unknown key status = %d, want 404", resp.StatusCode)
	}
}
