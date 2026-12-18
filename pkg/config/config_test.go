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

func TestProviderDisplayNameRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// A display name must survive Load -> mutate -> Save -> Load, and an empty
	// name must be omitted from the serialized YAML (omitempty).
	cfg := DefaultConfig()
	cfg.Providers = []ProviderConfig{
		{ID: "named-prov", Type: "openai", Name: "My Production Key", BaseURL: "https://api.example.com/v1"},
		{ID: "plain-prov", Type: "openai"},
	}
	if err := cfg.Save(configPath); err != nil {
		t.Fatalf("save config: %v", err)
	}

	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if strings.Contains(string(raw), "name:") {
		// The named provider keeps its name, but the unnamed one must not emit
		// an empty name key; count occurrences instead of rejecting outright.
		if n := strings.Count(string(raw), "name:"); n != 1 {
			t.Errorf("expected exactly 1 name: key (empty names omitted), got %d in:\n%s", n, raw)
		}
	}

	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(loaded.Providers) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(loaded.Providers))
	}
	if loaded.Providers[0].Name != "My Production Key" {
		t.Errorf("provider name = %q, want %q", loaded.Providers[0].Name, "My Production Key")
	}
	if loaded.Providers[1].Name != "" {
		t.Errorf("unnamed provider name = %q, want empty", loaded.Providers[1].Name)
	}
}
