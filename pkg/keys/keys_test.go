package keys

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/config"
)

// newTestManager builds a manager over a throwaway config file.
func newTestManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := config.DefaultConfig()
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return NewManager(cfgPath)
}

func reqWith(token, remoteAddr string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if remoteAddr != "" {
		r.RemoteAddr = remoteAddr
	}
	return r
}

func TestNoKeysMeansOpenAccess(t *testing.T) {
	m := newTestManager(t)
	if m.HasKeys() {
		t.Fatal("fresh manager should have no keys")
	}
	ok, _, msg := m.ValidateRequest(reqWith("", "203.0.113.9:1234"), "any-model")
	if !ok {
		t.Fatalf("open access rejected: %s", msg)
	}
}

func TestCreateKeyReturnsUsableSecret(t *testing.T) {
	m := newTestManager(t)

	key, err := m.CreateKey("ci-runner", []string{"gpt-*"}, 60)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if !strings.HasPrefix(key.Key, KeyPrefix) {
		t.Fatalf("key %q missing prefix %q", key.Key, KeyPrefix)
	}
	if !key.IsActive {
		t.Fatal("new key should be active")
	}
	if !m.HasKeys() {
		t.Fatal("HasKeys should be true after CreateKey")
	}

	// The raw secret validates from a remote address.
	ok, vk, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "gpt-4o")
	if !ok {
		t.Fatalf("valid key rejected: %s", msg)
	}
	if vk == nil || vk.ID != key.ID {
		t.Fatalf("validated key ID = %v, want %s", vk, key.ID)
	}
}

func TestListKeysRedactsSecret(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("redact-me", nil, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	for _, listed := range m.ListKeys() {
		if listed.Key == key.Key {
			t.Fatal("ListKeys returned the raw secret")
		}
		if !strings.Contains(listed.Key, "...") {
			t.Fatalf("listed key %q does not look redacted", listed.Key)
		}
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.CreateKey("real", nil, 0); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	ok, _, msg := m.ValidateRequest(reqWith("sk-goroute-deadbeef", "203.0.113.9:1234"), "m")
	if ok {
		t.Fatal("unknown key was accepted")
	}
	if !strings.Contains(msg, "invalid or revoked") {
		t.Fatalf("unexpected message: %s", msg)
	}
}

func TestMissingKeyRejectedWhenKeysExist(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.CreateKey("real", nil, 0); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	ok, _, msg := m.ValidateRequest(reqWith("", "203.0.113.9:1234"), "m")
	if ok {
		t.Fatal("missing key accepted from a remote address")
	}
	if !strings.Contains(strings.ToLower(msg), "missing") {
		t.Fatalf("unexpected message: %s", msg)
	}
}

func TestLoopbackPlaceholderTokenAllowed(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.CreateKey("real", nil, 0); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	// Local CLI tools send a dummy token; that stays trusted on loopback.
	for _, tok := range []string{"goroute", "dummy", "test", "sk-ant-local"} {
		ok, _, msg := m.ValidateRequest(reqWith(tok, "127.0.0.1:5000"), "m")
		if !ok {
			t.Fatalf("loopback placeholder %q rejected: %s", tok, msg)
		}
	}

	// The same placeholder from a remote address is not trusted.
	ok, _, _ := m.ValidateRequest(reqWith("dummy", "203.0.113.9:1234"), "m")
	if ok {
		t.Fatal("placeholder token accepted from a remote address")
	}

	// Validate has no view of the caller's address, so it must never grant the
	// loopback exemption. Otherwise "Bearer dummy" would work from anywhere.
	if ok, _, _ := m.Validate("dummy", "m"); ok {
		t.Fatal("Validate trusted a placeholder token without checking loopback")
	}
}

func TestRevokedKeyRejected(t *testing.T) {
	m := newTestManager(t)
	// Two keys, so revoking one leaves the gateway in key-required mode and
	// the revoked secret is actually evaluated rather than short-circuited by
	// the open-access fallback.
	revoked, err := m.CreateKey("temp", nil, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	survivor, err := m.CreateKey("keeper", nil, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	if err := m.RevokeKey(revoked.ID); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}

	ok, _, _ := m.ValidateRequest(reqWith(revoked.Key, "203.0.113.9:1234"), "m")
	if ok {
		t.Fatal("revoked key still accepted")
	}
	if ok, _, msg := m.ValidateRequest(reqWith(survivor.Key, "203.0.113.9:1234"), "m"); !ok {
		t.Fatalf("surviving key rejected: %s", msg)
	}
}

func TestRevokingOnlyKeyLeavesGatewayOpenByDefault(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("temp", nil, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if err := m.RevokeKey(key.ID); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}

	// Documented fallback: no keys and no require_api_key means open access,
	// which is why require_api_key exists.
	if m.HasKeys() {
		t.Fatal("no keys should remain")
	}
	if m.RequiresKey() {
		t.Fatal("RequiresKey should be false with no keys and no require_api_key")
	}
	if ok, _, _ := m.ValidateRequest(reqWith("", "203.0.113.9:1234"), "m"); !ok {
		t.Fatal("expected open access fallback")
	}
}

func TestRevokingLastKeyKeepsGatewayLockedWhenRequired(t *testing.T) {
	m := newTestManager(t)

	// Turn on require_api_key, then revoke the only key. The gateway must stay
	// closed: an operator revoking a key is not asking to open the door.
	cfg, err := config.Load(m.cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.Server.RequireAPIKey = true
	if err := cfg.Save(m.cfgPath); err != nil {
		t.Fatalf("save config: %v", err)
	}
	if err := m.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	key, err := m.CreateKey("only", nil, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if err := m.RevokeKey(key.ID); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}

	if m.HasKeys() {
		t.Fatal("no keys should remain")
	}
	if !m.RequiresKey() {
		t.Fatal("require_api_key should keep the gateway locked")
	}
	if ok, _, _ := m.ValidateRequest(reqWith("", "203.0.113.9:1234"), "m"); ok {
		t.Fatal("gateway reopened after revoking the last key with require_api_key set")
	}
}

func TestRequireAPIKeyBlocksWhenNoKeysExist(t *testing.T) {
	m := newTestManager(t)
	cfg, err := config.Load(m.cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.Server.RequireAPIKey = true
	if err := cfg.Save(m.cfgPath); err != nil {
		t.Fatalf("save config: %v", err)
	}
	if err := m.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	if m.HasKeys() {
		t.Fatal("no keys expected")
	}
	if ok, _, _ := m.ValidateRequest(reqWith("", "203.0.113.9:1234"), "m"); ok {
		t.Fatal("require_api_key did not block an unauthenticated request")
	}
	// Loopback with a placeholder still works for local tooling.
	if ok, _, msg := m.ValidateRequest(reqWith("goroute", "127.0.0.1:5000"), "m"); !ok {
		t.Fatalf("loopback tooling blocked: %s", msg)
	}
}

func TestRevokeMissingKeyErrors(t *testing.T) {
	m := newTestManager(t)
	if err := m.RevokeKey("key_does_not_exist"); err != ErrKeyNotFound {
		t.Fatalf("RevokeKey missing = %v, want ErrKeyNotFound", err)
	}
}

func TestModelAllowlistEnforced(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("scoped", []string{"gpt-4o", "claude-*"}, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	ok, _, _ := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "gpt-4o")
	if !ok {
		t.Fatal("exact allowlist match rejected")
	}

	ok, _, _ = m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "claude-sonnet-4")
	if !ok {
		t.Fatal("glob allowlist match rejected")
	}

	ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "gemini-pro")
	if ok {
		t.Fatal("model outside the allowlist was accepted")
	}
	if !strings.Contains(msg, "not permitted") {
		t.Fatalf("unexpected message: %s", msg)
	}
}

func TestWildcardAllowlistPermitsEverything(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("wild", []string{"*"}, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	for _, model := range []string{"gpt-4o", "claude-opus-4", "anything/at-all"} {
		if ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), model); !ok {
			t.Fatalf("wildcard rejected %q: %s", model, msg)
		}
	}
}

func TestExpiredKeyRejected(t *testing.T) {
	m := newTestManager(t)
	past := time.Now().UTC().Add(-time.Hour)
	key, err := m.CreateKeyWithOptions(CreateKeyOptions{
		Name:      "expired",
		ExpiresAt: &past,
	})
	if err != nil {
		t.Fatalf("CreateKeyWithOptions: %v", err)
	}

	ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "m")
	if ok {
		t.Fatal("expired key was accepted")
	}
	if !strings.Contains(msg, "expired") {
		t.Fatalf("unexpected message: %s", msg)
	}
}

func TestFutureExpiryAccepted(t *testing.T) {
	m := newTestManager(t)
	future := time.Now().UTC().Add(24 * time.Hour)
	key, err := m.CreateKeyWithOptions(CreateKeyOptions{
		Name:      "valid-for-a-day",
		ExpiresAt: &future,
	})
	if err != nil {
		t.Fatalf("CreateKeyWithOptions: %v", err)
	}
	if ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "m"); !ok {
		t.Fatalf("key with future expiry rejected: %s", msg)
	}
}

func TestRPMEnforced(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("limited", nil, 2)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	for i := 0; i < 2; i++ {
		if ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "m"); !ok {
			t.Fatalf("request %d within RPM rejected: %s", i+1, msg)
		}
	}

	ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "m")
	if ok {
		t.Fatal("request beyond MaxRPM was accepted")
	}
	if !strings.Contains(msg, "rate limit") {
		t.Fatalf("unexpected message: %s", msg)
	}
}

func TestRejectedRequestDoesNotConsumeRPM(t *testing.T) {
	m := newTestManager(t)
	// Allowlist excludes the model we will ask for.
	key, err := m.CreateKey("scoped", []string{"allowed-model"}, 1)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	// A model rejection must not burn the single allowed request.
	for i := 0; i < 3; i++ {
		if ok, _, _ := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "denied-model"); ok {
			t.Fatal("denied model accepted")
		}
	}

	// The one legitimate request still fits.
	if ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "allowed-model"); !ok {
		t.Fatalf("rejected requests consumed the RPM budget: %s", msg)
	}
}

func TestUpdateKey(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("original", []string{"a"}, 10)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	newName := "renamed"
	newRPM := 0
	inactive := false
	desc := "rotated for the data team"
	updated, err := m.UpdateKey(key.ID, &newName, []string{"b"}, &newRPM, &inactive, &desc, nil, false)
	if err != nil {
		t.Fatalf("UpdateKey: %v", err)
	}
	if updated.Name != "renamed" || updated.MaxRPM != 0 || updated.IsActive || updated.Description != desc {
		t.Fatalf("update did not apply: %+v", updated)
	}

	// Deactivating the key blocks it.
	if ok, _, _ := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "b"); ok {
		t.Fatal("deactivated key still accepted")
	}

	// Reactivate and confirm the new allowlist governs.
	active := true
	if _, err := m.UpdateKey(key.ID, nil, nil, nil, &active, nil, nil, false); err != nil {
		t.Fatalf("reactivate: %v", err)
	}
	if ok, _, _ := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "a"); ok {
		t.Fatal("old allowlist entry still permitted after update")
	}
	if ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "b"); !ok {
		t.Fatalf("new allowlist entry rejected: %s", msg)
	}
}

func TestUpdateMissingKeyErrors(t *testing.T) {
	m := newTestManager(t)
	name := "x"
	if _, err := m.UpdateKey("nope", &name, nil, nil, nil, nil, nil, false); err != ErrKeyNotFound {
		t.Fatalf("UpdateKey missing = %v, want ErrKeyNotFound", err)
	}
}

func TestClearExpiry(t *testing.T) {
	m := newTestManager(t)
	past := time.Now().UTC().Add(-time.Hour)
	key, err := m.CreateKeyWithOptions(CreateKeyOptions{Name: "expired", ExpiresAt: &past})
	if err != nil {
		t.Fatalf("CreateKeyWithOptions: %v", err)
	}
	if ok, _, _ := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "m"); ok {
		t.Fatal("expired key accepted before clearing")
	}

	if _, err := m.UpdateKey(key.ID, nil, nil, nil, nil, nil, nil, true); err != nil {
		t.Fatalf("clear expiry: %v", err)
	}
	if ok, _, msg := m.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "m"); !ok {
		t.Fatalf("key still rejected after clearing expiry: %s", msg)
	}
}

func TestKeysPersistAcrossReload(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("persisted", []string{"m1"}, 5)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	// A fresh manager over the same file must see the key.
	fresh := NewManager(m.cfgPath)
	if !fresh.HasKeys() {
		t.Fatal("key did not persist to config.yaml")
	}
	if ok, _, msg := fresh.ValidateRequest(reqWith(key.Key, "203.0.113.9:1234"), "m1"); !ok {
		t.Fatalf("persisted key rejected: %s", msg)
	}
}

func TestTrackUsageAccumulates(t *testing.T) {
	m := newTestManager(t)
	key, err := m.CreateKey("metered", nil, 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	m.TrackUsage(key.ID, 100)
	m.TrackUsage(key.ID, 250)

	for _, listed := range m.ListKeys() {
		if listed.ID != key.ID {
			continue
		}
		if listed.TotalTokensUsed != 350 {
			t.Fatalf("TotalTokensUsed = %d, want 350", listed.TotalTokensUsed)
		}
		if listed.LastUsedAt == nil {
			t.Fatal("LastUsedAt was not stamped")
		}
		return
	}
	t.Fatal("key not found in ListKeys")
}

func TestTrackUsageIgnoresUnknownKey(t *testing.T) {
	m := newTestManager(t)
	// Must not panic or create phantom state.
	m.TrackUsage("key_missing", 10)
	m.TrackUsage("", 10)
	if m.HasKeys() {
		t.Fatal("TrackUsage created a key")
	}
}

func TestExtractTokenSources(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*http.Request)
		want  string
	}{
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer abc") }, "abc"},
		{"x-api-key", func(r *http.Request) { r.Header.Set("x-api-key", "xyz") }, "xyz"},
		{"x-goog-api-key", func(r *http.Request) { r.Header.Set("x-goog-api-key", "goog") }, "goog"},
		{"query", func(r *http.Request) { r.URL.RawQuery = "key=qk" }, "qk"},
		{"none", func(r *http.Request) {}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			tc.setup(r)
			if got := ExtractToken(r); got != tc.want {
				t.Fatalf("ExtractToken = %q, want %q", got, tc.want)
			}
		})
	}
}
