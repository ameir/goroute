package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

	if cfg.Providers[0].APIKey != "secret-token-123" {
		t.Errorf("expected expanded env var, got %s", cfg.Providers[0].APIKey)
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
	if p.ID != "legacy-prov" || p.BaseURL != "https://api.example.com/v1" || p.APIKey != "sk-legacy" {
		t.Errorf("legacy provider fields = %+v", p)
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
