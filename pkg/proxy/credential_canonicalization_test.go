package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/pool"
	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"gopkg.in/yaml.v3"
)

// decodeRawProvider reads the on-disk YAML and returns the provider map for id.
func decodeRawProvider(t *testing.T, path, id string) map[string]interface{} {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse saved yaml: %v\n%s", err, raw)
	}
	providers, _ := doc["providers"].([]interface{})
	for _, entry := range providers {
		p, _ := entry.(map[string]interface{})
		if p["id"] == id {
			return p
		}
	}
	t.Fatalf("provider %q missing from saved yaml:\n%s", id, raw)
	return nil
}

// assertRawProviderCanonical checks the persisted provider has no provider-level
// credential fields and carries its key on the <id>-primary account.
func assertRawProviderCanonical(t *testing.T, path, id, wantKey string) {
	t.Helper()
	p := decodeRawProvider(t, path, id)
	for _, field := range []string{"api_key", "refresh_token", "profile_arn"} {
		if v, ok := p[field]; ok && v != nil && v != "" {
			t.Errorf("saved provider still has provider-level %s = %v", field, v)
		}
	}
	accounts, _ := p["accounts"].([]interface{})
	for _, entry := range accounts {
		acc, _ := entry.(map[string]interface{})
		if acc["id"] == id+"-primary" {
			if acc["api_key"] != wantKey {
				t.Errorf("primary account api_key = %v, want %q", acc["api_key"], wantKey)
			}
			return
		}
	}
	t.Errorf("saved provider has no %s-primary account: %+v", id, accounts)
}

// writeOldShapeConfig writes a config in the pre-canonicalization shape: a
// provider-level api_key with no accounts at all. This is what a config file
// written by an older release looks like on disk.
func writeOldShapeConfig(t *testing.T, providerID, key string) (string, *Server) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	raw := `server:
  port: 8128
providers:
  - id: "` + providerID + `"
    type: "openai"
    api_key: "` + key + `"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatalf("write old-shape config: %v", err)
	}

	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	return cfgPath, srv
}

// providerByID loads a provider straight from disk, bypassing normalization.
func providerByID(t *testing.T, cfgPath, id string) *config.ProviderConfig {
	t.Helper()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == id {
			return &cfg.Providers[i]
		}
	}
	t.Fatalf("provider %q missing from %s", id, cfgPath)
	return nil
}

// TestOldShapeConfigRoutesAndPersists covers the whole compatibility story: a
// config file with a provider-level key still routes traffic, the credential
// lands on the <id>-primary account, and the file on disk becomes canonical.
func TestOldShapeConfigRoutesAndPersists(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	raw := `server:
  port: 8128
providers:
  - id: "legacyprov"
    type: "openai"
    base_url: "` + upstream.URL + `"
    api_key: "sk-old-shape"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatalf("write old-shape config: %v", err)
	}

	r := router.NewRouter()
	srv := &Server{router: r}
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	if err := srv.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	// The provider is registered even though the file had no accounts.
	prov, ok := r.GetProvider("legacyprov")
	if !ok {
		t.Fatal("Reload did not register legacyprov")
	}

	// Traffic carries the migrated key.
	if _, _, _, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "gpt-4o",
	}); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if gotAuth != "Bearer sk-old-shape" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer sk-old-shape")
	}

	// The account is registered in the pool under its canonical id.
	found := false
	for _, usage := range pool.GlobalPool.ListAllPools()["pool1"] {
		if usage.AccountID == "legacyprov-primary" && usage.ProviderID == "legacyprov" {
			found = true
		}
	}
	if !found {
		t.Errorf("pool1 does not contain legacyprov-primary: %+v", pool.GlobalPool.ListAllPools()["pool1"])
	}

	// The file on disk was rewritten canonically.
	assertRawProviderCanonical(t, cfgPath, "legacyprov", "sk-old-shape")
	// Reading it back is a no-op migration.
	reloaded := providerByID(t, cfgPath, "legacyprov")
	if reloaded.APIKey != "" {
		t.Errorf("provider-level api_key still set after persist: %q", reloaded.APIKey)
	}
	if len(reloaded.Accounts) != 1 || reloaded.Accounts[0].ID != "legacyprov-primary" ||
		reloaded.Accounts[0].APIKey != "sk-old-shape" {
		t.Errorf("primary account not canonical: %+v", reloaded.Accounts)
	}
}

// TestTopologyMigratedKeyHasNoSyntheticRow checks the UI sees one real account
// and not the retired "<id>-key" synthetic row.
func TestTopologyMigratedKeyHasNoSyntheticRow(t *testing.T) {
	cfgPath, srv := writeOldShapeConfig(t, "topoprovider", "sk-topo")
	// Startup calls Reload, which migrates and persists the old-shape file.
	if err := srv.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/topology", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/topology = %d %s", w.Code, w.Body.String())
	}

	body := w.Body.String()
	if strings.Contains(body, "topoprovider-key") {
		t.Errorf("topology still emits the synthetic key row: %s", body)
	}
	if !strings.Contains(body, "topoprovider-primary") {
		t.Errorf("topology missing the canonical primary account: %s", body)
	}

	// And the config was migrated on disk.
	assertRawProviderCanonical(t, cfgPath, "topoprovider", "sk-topo")
	prov := providerByID(t, cfgPath, "topoprovider")
	if prov.APIKey != "" {
		t.Errorf("provider-level api_key = %q, want empty", prov.APIKey)
	}
}

// TestAddAccountAfterMigration keeps the primary's old key while adding a new
// account to a config that started out old-shape.
func TestAddAccountAfterMigration(t *testing.T) {
	cfgPath, srv := writeOldShapeConfig(t, "addacctprov", "sk-original")

	// Touch the provider once so the migration runs and is persisted.
	if err := srv.Reload(); err != nil {
		t.Fatalf("initial Reload: %v", err)
	}

	body := `{"account_id":"addacctprov-acc-2","api_key":"sk-new","pool":"pool1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/providers/addacctprov/accounts",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST account = %d %s", w.Code, w.Body.String())
	}

	prov := providerByID(t, cfgPath, "addacctprov")
	if len(prov.Accounts) != 2 {
		t.Fatalf("expected primary + new account, got %+v", prov.Accounts)
	}
	if prov.APIKey != "" {
		t.Errorf("provider-level api_key = %q, want empty", prov.APIKey)
	}

	var primary, added *config.AccountConfig
	for i := range prov.Accounts {
		switch prov.Accounts[i].ID {
		case "addacctprov-primary":
			primary = &prov.Accounts[i]
		case "addacctprov-acc-2":
			added = &prov.Accounts[i]
		}
	}
	if primary == nil {
		t.Fatalf("primary account missing: %+v", prov.Accounts)
	}
	if primary.APIKey != "sk-original" {
		t.Errorf("primary lost the old key: %+v", primary)
	}
	if added == nil || added.APIKey != "sk-new" {
		t.Errorf("new account missing or wrong key: %+v", prov.Accounts)
	}
}

// TestOldShapeKiroMigratesRefreshToken covers the token-style credential.
func TestOldShapeKiroMigratesRefreshToken(t *testing.T) {
	cfgPath, srv := writeOldShapeConfig(t, "kirolegacy", "sk-kiro")
	// Rewrite with a refresh token, the shape a kiro provider used to have.
	dir := filepath.Dir(cfgPath)
	raw := `server:
  port: 8128
providers:
  - id: "kirolegacy"
    type: "kiro"
    refresh_token: "rt-old"
    profile_arn: "arn:aws:iam::1:profile/old"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))

	if err := srv.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	prov := providerByID(t, cfgPath, "kirolegacy")
	if len(prov.Accounts) != 1 || prov.Accounts[0].ID != "kirolegacy-primary" {
		t.Fatalf("expected kirolegacy-primary, got %+v", prov.Accounts)
	}
	if prov.Accounts[0].RefreshToken != "rt-old" {
		t.Errorf("refresh token not migrated: %+v", prov.Accounts[0])
	}
	if prov.Accounts[0].ProfileARN != "arn:aws:iam::1:profile/old" {
		t.Errorf("profile arn not migrated: %+v", prov.Accounts[0])
	}
	if prov.RefreshToken != "" || prov.ProfileARN != "" {
		t.Errorf("provider-level credentials not cleared: %+v", prov)
	}
}

// TestAddProviderPersistsCanonicalConfig checks that a provider added through
// the API is written canonically rather than with a provider-level key.
func TestAddProviderPersistsCanonicalConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 8128\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))

	body := `{"id":"brandnewprov","type":"openai","api_key":"sk-brand-new"}`
	req := httptest.NewRequest(http.MethodPost, "/api/providers/add", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/providers/add = %d %s", w.Code, w.Body.String())
	}

	prov := providerByID(t, cfgPath, "brandnewprov")
	if prov.APIKey != "" {
		t.Errorf("provider-level api_key = %q, want empty", prov.APIKey)
	}
	if len(prov.Accounts) != 1 || prov.Accounts[0].APIKey != "sk-brand-new" {
		t.Errorf("expected the key on an account, got %+v", prov.Accounts)
	}

	// And the raw file agrees.
	assertRawProviderCanonical(t, cfgPath, "brandnewprov", "sk-brand-new")
}
