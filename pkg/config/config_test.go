package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// decodeRawProvider reads the on-disk YAML and returns the provider map for
// id, so tests can assert what was actually written rather than what Load
// normalizes in memory.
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

func TestLoadConfig(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	os.Setenv("TEST_KEY", "secret-token-123")
	defer os.Unsetenv("TEST_KEY")

	yamlContent := `
server:
  port: 8128
  host: "127.0.0.1"
  storage_dir: "` + filepath.ToSlash(tmpDir) + `"

providers:
  - id: "test-openai"
    type: "openai"
    base_url: "https://api.tokenrouter.io/v1"
    api_key: "${TEST_KEY}"

combos:
  - name: "claude-combo"
    strategy: "failover"
    targets:
      - provider_id: "test-openai"
        model: "claude-3-7-sonnet"
`
	if err := os.WriteFile(configPath, []byte(yamlContent), 0600); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("unexpected error loading config: %v", err)
	}

	if cfg.Server.Port != 8128 {
		t.Errorf("expected port 8128, got %d", cfg.Server.Port)
	}

	if len(cfg.Providers) != 1 {
		t.Fatalf("expected 1 provider, got %d", len(cfg.Providers))
	}

	// Accounts are canonical: the provider-level key is migrated into a
	// <id>-primary account on load, and the provider field is cleared.
	if cfg.Providers[0].APIKey != "" {
		t.Errorf("provider-level api_key should be migrated, got %q", cfg.Providers[0].APIKey)
	}
	if len(cfg.Providers[0].Accounts) != 1 {
		t.Fatalf("expected 1 migrated account, got %d", len(cfg.Providers[0].Accounts))
	}
	acc := cfg.Providers[0].Accounts[0]
	if acc.ID != "test-openai-primary" {
		t.Errorf("migrated account id = %q, want %q", acc.ID, "test-openai-primary")
	}
	if acc.APIKey != "secret-token-123" {
		t.Errorf("expected expanded env var on account, got %q", acc.APIKey)
	}
	if acc.Pool != "pool1" || acc.Weight != 1.0 {
		t.Errorf("migrated account pool/weight = %q/%v, want pool1/1", acc.Pool, acc.Weight)
	}

	if len(cfg.Combos) != 1 || cfg.Combos[0].Name != "claude-combo" {
		t.Errorf("expected combo 'claude-combo', got %+v", cfg.Combos)
	}
}

func TestConfigIgnoresLegacyProviderName(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// Configs written while ProviderConfig had a display name must still load
	// (yaml.v3 ignores unknown fields by default) and drop the stale key on the
	// next save.
	legacy := `
providers:
  - id: "legacy-prov"
    name: "Old Display Name"
    type: "openai"
    base_url: "https://api.example.com/v1"
    api_key: "sk-legacy"
`
	if err := os.WriteFile(configPath, []byte(legacy), 0600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("legacy config with name: failed to load: %v", err)
	}
	if len(loaded.Providers) != 1 {
		t.Fatalf("expected 1 provider, got %d", len(loaded.Providers))
	}
	p := loaded.Providers[0]
	if p.ID != "legacy-prov" || p.BaseURL != "https://api.example.com/v1" {
		t.Errorf("legacy provider fields = %+v", p)
	}
	if p.APIKey != "" {
		t.Errorf("provider-level api_key should be cleared after normalization, got %q", p.APIKey)
	}
	if len(p.Accounts) != 1 || p.Accounts[0].ID != "legacy-prov-primary" || p.Accounts[0].APIKey != "sk-legacy" {
		t.Errorf("expected sk-legacy on legacy-prov-primary account, got %+v", p.Accounts)
	}

	if err := loaded.Save(configPath); err != nil {
		t.Fatalf("save config: %v", err)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if strings.Contains(string(raw), "name:") {
		t.Errorf("saved config still emits provider name key:\n%s", raw)
	}
	// The saved file must be canonical: no provider-level api_key, and the
	// credential lives on the account.
	assertRawProviderCanonical(t, configPath, "legacy-prov", "sk-legacy")
}

func TestProviderBaseURLRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{
		{ID: "custom-prov", Type: "openai", BaseURL: "https://api.example.com/v1"},
		{ID: "plain-prov", Type: "openai"},
	}
	if err := cfg.Save(configPath); err != nil {
		t.Fatalf("save config: %v", err)
	}

	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(loaded.Providers) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(loaded.Providers))
	}
	if loaded.Providers[0].BaseURL != "https://api.example.com/v1" {
		t.Errorf("provider base_url = %q, want %q", loaded.Providers[0].BaseURL, "https://api.example.com/v1")
	}
	if loaded.Providers[1].BaseURL != "" {
		t.Errorf("plain provider base_url = %q, want empty", loaded.Providers[1].BaseURL)
	}
}

// primaryAccount returns the <id>-primary account for a provider, failing the
// test when there is not exactly one.
func primaryAccount(t *testing.T, p ProviderConfig) AccountConfig {
	t.Helper()
	var found *AccountConfig
	for i := range p.Accounts {
		if p.Accounts[i].ID == p.ID+"-primary" {
			found = &p.Accounts[i]
		}
	}
	if found == nil {
		t.Fatalf("no %s account; accounts = %+v", p.ID+"-primary", p.Accounts)
	}
	return *found
}

func TestNormalizeMigratesAllCredentialFields(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:           "kiro-like",
		Type:         "kiro",
		APIKey:       "sk-api",
		RefreshToken: "rt-value",
		ProfileARN:   "arn:aws:iam::1:profile/x",
	}}

	if !cfg.Normalize() {
		t.Fatal("Normalize reported no change for a provider-level credential")
	}
	if !cfg.NeedsPersist() {
		t.Error("NeedsPersist should be true after normalizing")
	}

	p := cfg.Providers[0]
	if p.APIKey != "" || p.RefreshToken != "" || p.ProfileARN != "" {
		t.Errorf("provider-level credentials not cleared: %+v", p)
	}

	acc := primaryAccount(t, p)
	if acc.APIKey != "sk-api" || acc.RefreshToken != "rt-value" || acc.ProfileARN != "arn:aws:iam::1:profile/x" {
		t.Errorf("migrated account = %+v", acc)
	}
	if acc.Pool != "pool1" || acc.Weight != 1.0 {
		t.Errorf("migrated account pool/weight = %q/%v, want pool1/1", acc.Pool, acc.Weight)
	}
}

// TestNormalizeIdempotent proves a second Normalize is a no-op, which matters
// because Load and Save both call it.
func TestNormalizeIdempotent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:     "idem",
		Type:   "openai",
		APIKey: "sk-once",
	}}

	if !cfg.Normalize() {
		t.Fatal("first Normalize should report a change")
	}
	snapshot := cfg.Providers[0].Accounts
	if cfg.Normalize() {
		t.Error("second Normalize should report no change")
	}
	if len(cfg.Providers[0].Accounts) != len(snapshot) {
		t.Errorf("second Normalize duplicated accounts: %d -> %d", len(snapshot), len(cfg.Providers[0].Accounts))
	}
}

// TestNormalizeDoesNotDuplicateExistingPrimary covers the merge branch: the
// account wins and the provider value only fills an empty field.
func TestNormalizeDoesNotDuplicateExistingPrimary(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:     "merge",
		Type:   "openai",
		APIKey: "provider-key",
		Accounts: []AccountConfig{
			{ID: "merge-primary", Pool: "pool1", APIKey: "account-key", Weight: 2.0},
			{ID: "merge-second", Pool: "pool1", APIKey: "second-key"},
		},
	}}

	if !cfg.Normalize() {
		t.Fatal("Normalize should report a change")
	}
	p := cfg.Providers[0]
	if len(p.Accounts) != 2 {
		t.Fatalf("primary account duplicated or lost: %+v", p.Accounts)
	}

	acc := primaryAccount(t, p)
	if acc.APIKey != "account-key" {
		t.Errorf("account should win the merge, got %q", acc.APIKey)
	}
	if acc.Weight != 2.0 {
		t.Errorf("existing weight should be preserved, got %v", acc.Weight)
	}
	if p.Accounts[1].APIKey != "second-key" {
		t.Errorf("non-primary account altered: %+v", p.Accounts[1])
	}
}

// TestNormalizeFillsEmptyPrimaryFieldsFromProvider checks the per-field merge:
// an empty account field takes the provider value while the others stay.
func TestNormalizeFillsEmptyPrimaryFieldsFromProvider(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:           "fill",
		Type:         "kiro",
		APIKey:       "provider-api",
		RefreshToken: "provider-rt",
		ProfileARN:   "provider-arn",
		Accounts: []AccountConfig{
			{ID: "fill-primary", Pool: "pool1", RefreshToken: "account-rt"},
		},
	}}

	cfg.Normalize()

	acc := primaryAccount(t, cfg.Providers[0])
	if acc.APIKey != "provider-api" {
		t.Errorf("empty account APIKey should be filled from provider, got %q", acc.APIKey)
	}
	if acc.RefreshToken != "account-rt" {
		t.Errorf("populated account RefreshToken should win, got %q", acc.RefreshToken)
	}
	if acc.ProfileARN != "provider-arn" {
		t.Errorf("empty account ProfileARN should be filled from provider, got %q", acc.ProfileARN)
	}
	if cfg.Providers[0].APIKey != "" || cfg.Providers[0].RefreshToken != "" || cfg.Providers[0].ProfileARN != "" {
		t.Errorf("provider-level credentials should be cleared: %+v", cfg.Providers[0])
	}
}

// TestNormalizeIgnoresProfileARNWithoutCredentials pins the trigger rule: a
// ProfileARN on its own is not a credential, so it is left alone.
func TestNormalizeIgnoresProfileARNWithoutCredentials(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:         "arn-only",
		Type:       "codex",
		ProfileARN: "arn:aws:iam::1:profile/alone",
	}}

	if cfg.Normalize() {
		t.Error("ProfileARN alone should not trigger normalization")
	}
	if len(cfg.Providers[0].Accounts) != 0 {
		t.Errorf("no account should be created, got %+v", cfg.Providers[0].Accounts)
	}
	if cfg.Providers[0].ProfileARN == "" {
		t.Error("ProfileARN should be left in place")
	}
}

// TestNormalizeLeavesNonPrimaryAccountsAlone guards against a migration that
// rewrites accounts it has no business touching.
func TestNormalizeLeavesNonPrimaryAccountsAlone(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:     "multi",
		Type:   "openai",
		APIKey: "provider-key",
		Accounts: []AccountConfig{
			{ID: "multi-a", Pool: "pool1", APIKey: "a"},
			{ID: "multi-b", Pool: "pool2", Email: "b@example.com"},
		},
	}}

	cfg.Normalize()

	p := cfg.Providers[0]
	if len(p.Accounts) != 3 {
		t.Fatalf("expected the existing accounts plus primary, got %d", len(p.Accounts))
	}
	if p.Accounts[0].ID != "multi-a" || p.Accounts[0].APIKey != "a" {
		t.Errorf("existing account altered: %+v", p.Accounts[0])
	}
	if p.Accounts[1].ID != "multi-b" || p.Accounts[1].Email != "b@example.com" {
		t.Errorf("existing account altered: %+v", p.Accounts[1])
	}
	acc := primaryAccount(t, p)
	if acc.APIKey != "provider-key" || acc.Pool != "pool1" {
		t.Errorf("primary account = %+v", acc)
	}
}

// TestNormalizeSkipsBlankProviderID keeps an anonymous provider from getting a
// "-primary" account that no code could ever resolve.
func TestNormalizeSkipsBlankProviderID(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{Type: "openai", APIKey: "sk-anon"}}

	if cfg.Normalize() {
		t.Error("a provider with no id should not be normalized")
	}
	if len(cfg.Providers[0].Accounts) != 0 {
		t.Errorf("no account expected, got %+v", cfg.Providers[0].Accounts)
	}
}

// TestSaveRoundTripCanonicalizes proves the write path emits canonical config
// and that reloading it needs no further normalization.
func TestSaveRoundTripCanonicalizes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")

	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:     "round",
		Type:   "openai",
		APIKey: "sk-round",
	}}
	if err := cfg.Save(path); err != nil {
		t.Fatalf("save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved: %v", err)
	}
	if !strings.Contains(string(raw), "round-primary") {
		t.Errorf("saved config lost the primary account:\n%s", raw)
	}

	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Providers[0].APIKey != "" {
		t.Errorf("provider-level key should be empty, got %q", reloaded.Providers[0].APIKey)
	}
	if acc := primaryAccount(t, reloaded.Providers[0]); acc.APIKey != "sk-round" {
		t.Errorf("primary account key = %q, want %q", acc.APIKey, "sk-round")
	}

	// A canonical file needs no further migration, so NeedsPersist stays false.
	if reloaded.NeedsPersist() {
		t.Error("a canonical file should not need persisting")
	}
}

// TestSaveIsAtomicNoTempLeftBehind checks the temp file is cleaned up and the
// final file is the canonical one with 0600 permissions.
func TestSaveIsAtomicNoTempLeftBehind(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{ID: "atomic", Type: "openai", APIKey: "sk-atomic"}}
	if err := cfg.Save(path); err != nil {
		t.Fatalf("save: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat saved: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("saved config mode = %o, want 0600", perm)
	}
}

func TestProviderDisabledRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{
		{ID: "off-prov", Type: "openai", Disabled: true, APIKey: "sk-off"},
		{ID: "on-prov", Type: "openai", APIKey: "sk-on"},
	}
	if err := cfg.Save(configPath); err != nil {
		t.Fatalf("save config: %v", err)
	}

	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "id: off-prov") || !strings.Contains(text, "disabled: true") {
		t.Errorf("saved YAML missing provider-level disabled: true:\n%s", text)
	}
	if strings.Count(text, "disabled: true") != 1 {
		t.Errorf("expected exactly one disabled: true (only the off-prov provider), got:\n%s", text)
	}

	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(loaded.Providers) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(loaded.Providers))
	}
	if !loaded.Providers[0].Disabled {
		t.Errorf("off-prov Disabled = false, want true")
	}
	if loaded.Providers[1].Disabled {
		t.Errorf("on-prov Disabled = true, want false")
	}
	// Normalization folds the provider-level key into the primary account and
	// must preserve the provider-level disabled flag.
	if loaded.Providers[0].APIKey != "" {
		t.Errorf("provider-level api_key should be migrated, got %q", loaded.Providers[0].APIKey)
	}
	if acc := primaryAccount(t, loaded.Providers[0]); acc.Disabled {
		t.Errorf("migrated primary account should stay enabled, got %+v", acc)
	}
}

func TestNormalizePreservesAccountDisabledWhenFoldingKeys(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{{
		ID:     "fold-disabled",
		Type:   "openai",
		APIKey: "sk-fold",
		Accounts: []AccountConfig{
			{ID: "fold-disabled-primary", APIKey: "sk-fold", Disabled: true},
		},
	}}
	cfg.Normalize()
	p := cfg.Providers[0]
	if len(p.Accounts) != 1 {
		t.Fatalf("expected one primary account, got %+v", p.Accounts)
	}
	if !p.Accounts[0].Disabled {
		t.Errorf("Normalize lost account disabled flag: %+v", p.Accounts[0])
	}
}

func TestExistingConfigWithoutDisabledDefaultsFalse(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	raw := `
providers:
  - id: "no-disabled"
    type: "openai"
    api_key: "sk-old"
`
	if err := os.WriteFile(configPath, []byte(raw), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(loaded.Providers) != 1 || loaded.Providers[0].Disabled {
		t.Fatalf("provider from legacy config = %+v, want Disabled=false", loaded.Providers)
	}
}
