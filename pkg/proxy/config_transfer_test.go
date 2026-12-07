package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
)

func TestConfigExportImportRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	seed := config.DefaultConfig()
	seed.Server.Host = "127.0.0.1"
	seed.Server.Port = 8128
	seed.Server.StorageDir = filepath.Join(dir, "store")
	seed.Providers = []config.ProviderConfig{{
		ID:       "cfg-transfer-provider",
		Type:     "test-type",
		BaseURL:  "http://127.0.0.1:9",
		Strategy: "priority",
		Accounts: []config.AccountConfig{{
			ID:       "cfg-transfer-account",
			Email:    "a@example.com",
			APIKey:   "sk-secret",
			Disabled: true,
		}},
	}}
	seed.Combos = []config.ComboConfig{{
		Name:     "cfg-transfer-combo",
		Strategy: "failover",
		Targets:  []config.ComboTarget{{ProviderID: "cfg-transfer-provider", Model: "m1"}},
	}}
	seed.Keys = []config.VirtualKey{{
		ID: "cfg-transfer-key", Name: "test key", Key: "sk-goroute-test", IsActive: true,
	}}
	if err := seed.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	db := storage.GetDB()
	originalAliases := storage.GetModelAliasesSnapshot().Custom
	t.Cleanup(func() { _ = storage.SetCustomAliases(db, originalAliases) })
	if err := storage.AddCustomAlias(db, "cfg-transfer-alias", "alias-target"); err != nil {
		t.Fatalf("seed alias: %v", err)
	}

	proxyStore := storage.GetProxyStore()
	proxyID := "prx_cfg_transfer_test"
	_ = proxyStore.DeleteProxy(proxyID)
	t.Cleanup(func() { _ = proxyStore.DeleteProxy(proxyID) })
	if err := proxyStore.CreateProxy(storage.ProxyRecord{
		ID: proxyID, Name: "cfg transfer", Type: "http", Host: "127.0.0.1",
		Port: 8080, Username: "u", Password: "p", Status: "active",
	}); err != nil {
		t.Fatalf("seed proxy: %v", err)
	}
	if err := proxyStore.SetAssignment(proxyID, "global", ""); err != nil {
		t.Fatalf("seed assignment: %v", err)
	}
	t.Cleanup(func() { _ = proxyStore.ClearAssignment("global", "") })

	// --- Export ---
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, "")
	req := httptest.NewRequest(http.MethodGet, "/api/config/export", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("export failed: %d %s", w.Code, w.Body.String())
	}
	if cd := w.Header().Get("Content-Disposition"); cd == "" {
		t.Errorf("export is missing Content-Disposition")
	}
	var bundle configBundle
	if err := json.Unmarshal(w.Body.Bytes(), &bundle); err != nil {
		t.Fatalf("decode bundle: %v", err)
	}
	if bundle.Kind != configBundleKind || bundle.Version != configBundleVersion {
		t.Errorf("unexpected bundle header: kind=%q version=%d", bundle.Kind, bundle.Version)
	}
	if bundle.Gateway.Server == nil || bundle.Gateway.Server.Port != 8128 {
		t.Errorf("bundle is missing the server section")
	}
	if len(bundle.Gateway.Providers) != 1 || bundle.Gateway.Providers[0].ID != "cfg-transfer-provider" {
		t.Errorf("bundle is missing the provider: %+v", bundle.Gateway.Providers)
	}
	if bundle.Gateway.Providers[0].Accounts[0].APIKey != "sk-secret" {
		t.Errorf("bundle must include account secrets")
	}
	if len(bundle.Gateway.Combos) != 1 || bundle.Gateway.Combos[0].Name != "cfg-transfer-combo" {
		t.Errorf("bundle is missing the combo")
	}
	if len(bundle.Gateway.Keys) != 1 || bundle.Gateway.Keys[0].ID != "cfg-transfer-key" {
		t.Errorf("bundle is missing the virtual key")
	}
	if _, ok := bundle.Runtime.Settings["modelAliases"]; !ok {
		t.Errorf("bundle is missing runtime settings")
	}
	var foundProxy bool
	for _, p := range bundle.Runtime.Proxies {
		if p.ID == proxyID {
			foundProxy = true
			if p.Password != "p" {
				t.Errorf("bundle must include proxy passwords, got %q", p.Password)
			}
		}
	}
	if !foundProxy {
		t.Errorf("bundle is missing the proxy")
	}

	// --- Import into a different config path that already has local state ---
	cfgPath2 := filepath.Join(dir, "config2.yaml")
	existing := config.DefaultConfig()
	existing.Providers = []config.ProviderConfig{{
		ID: "existing-provider", Type: "test-type", BaseURL: "http://127.0.0.1:8",
	}}
	if err := existing.Save(cfgPath2); err != nil {
		t.Fatalf("seed second config: %v", err)
	}
	if err := storage.AddCustomAlias(db, "cfg-transfer-existing-alias", "existing-target"); err != nil {
		t.Fatalf("seed existing alias: %v", err)
	}
	t.Cleanup(func() {
		_ = storage.RemoveCustomAlias(db, "cfg-transfer-existing-alias")
	})

	srv2 := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv2.SetConfigPaths(cfgPath2, "")
	body, _ := json.Marshal(bundle)
	req = httptest.NewRequest(http.MethodPost, "/api/config/import", bytes.NewReader(body))
	w = httptest.NewRecorder()
	srv2.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("import failed: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Success  bool                `json:"success"`
		Imported configImportSummary `json:"imported"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if !resp.Success {
		t.Fatalf("import was not successful: %s", w.Body.String())
	}
	if resp.Imported.ReloadError != "" {
		t.Errorf("reload after import failed: %s", resp.Imported.ReloadError)
	}
	if resp.Imported.Providers != 1 || resp.Imported.Combos != 1 || resp.Imported.Keys != 1 {
		t.Errorf("unexpected import summary: %+v", resp.Imported)
	}

	merged, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatalf("load imported config: %v", err)
	}
	if len(merged.Providers) != 2 {
		t.Fatalf("expected existing + imported provider, got %+v", merged.Providers)
	}
	var imported *config.ProviderConfig
	for i := range merged.Providers {
		if merged.Providers[i].ID == "cfg-transfer-provider" {
			imported = &merged.Providers[i]
		}
		if merged.Providers[i].ID == "existing-provider" && merged.Providers[i].BaseURL != "http://127.0.0.1:8" {
			t.Errorf("merge must not touch unrelated providers")
		}
	}
	if imported == nil {
		t.Fatalf("imported provider missing")
	}
	if len(imported.Accounts) != 1 || imported.Accounts[0].APIKey != "sk-secret" || !imported.Accounts[0].Disabled {
		t.Errorf("imported accounts wrong: %+v", imported.Accounts)
	}
	if len(merged.Combos) != 1 || merged.Combos[0].Name != "cfg-transfer-combo" {
		t.Errorf("imported combo missing")
	}
	if len(merged.Keys) != 1 || merged.Keys[0].ID != "cfg-transfer-key" {
		t.Errorf("imported key missing")
	}

	aliases := storage.GetModelAliasesSnapshot().Custom
	if aliases["cfg-transfer-alias"] != "alias-target" {
		t.Errorf("imported alias missing: %v", aliases)
	}
	if aliases["cfg-transfer-existing-alias"] != "existing-target" {
		t.Errorf("merge must keep existing aliases: %v", aliases)
	}
	if _, err := proxyStore.GetProxy(proxyID); err != nil {
		t.Errorf("proxy was not imported: %v", err)
	}
}

func TestConfigImportRejectsBadBundles(t *testing.T) {
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(filepath.Join(t.TempDir(), "config.yaml"), "")

	cases := []struct {
		name string
		body string
	}{
		{"invalid json", `{not json`},
		{"wrong kind", `{"version":1,"kind":"something-else"}`},
		{"future version", `{"version":99,"kind":"goroute-config-bundle"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/config/import", bytes.NewReader([]byte(tc.body)))
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Errorf("expected 400, got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}
