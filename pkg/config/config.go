package config

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// PrimaryAccountSuffix names the account that carries a provider's own
// credentials. Accounts are the canonical home for credentials: a provider
// with one API key is modelled as a single-key pool rather than a provider
// with a stray key field nobody reads.
const PrimaryAccountSuffix = "-primary"

// PrimaryAccountID is the conventional account id for a provider's primary
// credential.
func PrimaryAccountID(providerID string) string {
	return providerID + PrimaryAccountSuffix
}

// hasProviderLevelCredentials reports whether any credential sits on the
// provider itself.
//
// ProfileARN alone is not a trigger: it is an optional pointer to an AWS
// profile rather than a credential, and migrating it would churn configs for
// no gain.
func (p ProviderConfig) hasProviderLevelCredentials() bool {
	return p.APIKey != "" || p.RefreshToken != ""
}

type ServerConfig struct {
	Port             int    `yaml:"port" json:"port"`
	Host             string `yaml:"host" json:"host"`
	StorageDir       string `yaml:"storage_dir" json:"storage_dir"`
	DisableDashboard bool   `yaml:"disable_dashboard,omitempty" json:"disable_dashboard,omitempty"`
	EnableDashboard  bool   `yaml:"enable_dashboard,omitempty" json:"enable_dashboard,omitempty"`

	// RequireAPIKey locks the inference endpoints to registered virtual keys.
	//
	// Without it, revoking the last key would silently reopen the gateway to
	// the world, which is the opposite of what an operator revoking a key
	// intends. With it, "no keys" means "nobody gets in" rather than
	// "everybody gets in".
	RequireAPIKey bool `yaml:"require_api_key,omitempty" json:"require_api_key,omitempty"`
}

type AccountConfig struct {
	ID           string    `yaml:"id" json:"id"`
	Pool         string    `yaml:"pool,omitempty" json:"pool,omitempty"`
	Email        string    `yaml:"email,omitempty" json:"email,omitempty"`
	RefreshToken string    `yaml:"refresh_token,omitempty" json:"refresh_token,omitempty"`
	AccessToken  string    `yaml:"access_token,omitempty" json:"access_token,omitempty"`
	ExpiresAt    time.Time `yaml:"expires_at,omitempty" json:"expires_at,omitempty"`
	ProjectID    string    `yaml:"project_id,omitempty" json:"project_id,omitempty"`
	ProfileARN   string    `yaml:"profile_arn,omitempty" json:"profile_arn,omitempty"`
	APIKey       string    `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	AccountID    string    `yaml:"account_id,omitempty" json:"account_id,omitempty"`
	Status       string    `yaml:"status,omitempty" json:"status,omitempty"`
	Disabled     bool      `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	Weight       float64   `yaml:"weight,omitempty" json:"weight,omitempty"`
}

type ProviderConfig struct {
	ID           string            `yaml:"id" json:"id"`
	Type         string            `yaml:"type" json:"type"` // "openai", "antigravity", "kiro"
	BaseURL      string            `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKey       string            `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	RefreshToken string            `yaml:"refresh_token,omitempty" json:"refresh_token,omitempty"`
	ProfileARN   string            `yaml:"profile_arn,omitempty" json:"profile_arn,omitempty"`
	Strategy     string            `yaml:"strategy,omitempty" json:"strategy,omitempty"` // "priority", "round_robin", "balanced"
	Disabled     bool              `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	Headers      map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Accounts     []AccountConfig   `yaml:"accounts,omitempty" json:"accounts,omitempty"`
}

type ComboTarget struct {
	ProviderID   string  `yaml:"provider_id" json:"provider_id"`
	Model        string  `yaml:"model" json:"model"`
	QuotaPercent float64 `yaml:"quota_percent,omitempty" json:"quota_percent,omitempty"`
}

type ComboConfig struct {
	Name     string        `yaml:"name" json:"name"`
	Strategy string        `yaml:"strategy" json:"strategy"` // "failover", "round_robin"
	Targets  []ComboTarget `yaml:"targets" json:"targets"`
}

type VirtualKey struct {
	ID              string    `yaml:"id" json:"id"`
	Name            string    `yaml:"name" json:"name"`
	Key             string    `yaml:"key" json:"key"` // e.g. "sk-goroute-..."
	IsActive        bool      `yaml:"is_active" json:"is_active"`
	AllowedModels   []string  `yaml:"allowed_models,omitempty" json:"allowed_models,omitempty"`
	MaxRPM          int       `yaml:"max_rpm,omitempty" json:"max_rpm,omitempty"`
	TotalTokensUsed int       `yaml:"total_tokens_used,omitempty" json:"total_tokens_used,omitempty"`
	CreatedAt       time.Time `yaml:"created_at" json:"created_at"`

	// ExpiresAt is when the key stops working. Zero means it never expires.
	ExpiresAt *time.Time `yaml:"expires_at,omitempty" json:"expires_at,omitempty"`
	// Description is a free-form note about who or what the key is for.
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// LastUsedAt is stamped on the first successful use after a write.
	LastUsedAt *time.Time `yaml:"last_used_at,omitempty" json:"last_used_at,omitempty"`
}

type Config struct {
	Server    ServerConfig     `yaml:"server"`
	Providers []ProviderConfig `yaml:"providers"`
	Combos    []ComboConfig    `yaml:"combos"`
	Keys      []VirtualKey     `yaml:"keys,omitempty" json:"keys,omitempty"`

	// migrated records that Normalize moved credentials into accounts on this
	// instance, so the caller knows a write is pending. It is unexported and
	// therefore invisible to yaml: it is process state, not configuration.
	migrated bool
}

func DefaultConfig() *Config {
	home, _ := os.UserHomeDir()
	return &Config{
		Server: ServerConfig{
			Port:             8128,
			Host:             "127.0.0.1",
			StorageDir:       filepath.Join(home, ".goroute"),
			DisableDashboard: true,
		},
		Providers: []ProviderConfig{},
		Combos:    []ComboConfig{},
	}
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	// Expand environment variables
	expanded := os.ExpandEnv(string(data))

	cfg := DefaultConfig()
	if err := yaml.Unmarshal([]byte(expanded), cfg); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}

	// Normalize on read so callers only ever see canonical configs. NeedsPersist
	// then tells the caller whether writing that canonical form back to disk is
	// still pending.
	cfg.Normalize()

	return cfg, nil
}

// Normalize moves provider-level credentials into a per-provider account and
// clears the provider-level fields, reporting whether anything changed.
//
// Accounts are canonical, so provider.APIKey, RefreshToken and ProfileARN are
// redundant once this has run. The destination account is <providerID>-primary.
//
// It is idempotent: a second call finds nothing to move and returns false. An
// existing primary account is never duplicated; per credential field the
// account wins, and only empty account fields are filled from the provider.
func (c *Config) Normalize() bool {
	if c == nil {
		return false
	}

	changed := false
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.ID == "" || !p.hasProviderLevelCredentials() {
			continue
		}

		providerAPIKey := p.APIKey
		providerRefreshToken := p.RefreshToken
		providerProfileARN := p.ProfileARN

		if idx := p.findAccount(PrimaryAccountID(p.ID)); idx >= 0 {
			acc := &p.Accounts[idx]
			if acc.APIKey == "" {
				acc.APIKey = providerAPIKey
			}
			if acc.RefreshToken == "" {
				acc.RefreshToken = providerRefreshToken
			}
			if acc.ProfileARN == "" {
				acc.ProfileARN = providerProfileARN
			}
		} else {
			p.Accounts = append(p.Accounts, AccountConfig{
				ID:           PrimaryAccountID(p.ID),
				Pool:         "pool1",
				APIKey:       providerAPIKey,
				RefreshToken: providerRefreshToken,
				ProfileARN:   providerProfileARN,
				Weight:       1.0,
			})
		}

		p.APIKey = ""
		p.RefreshToken = ""
		p.ProfileARN = ""

		changed = true
		log.Printf("[config] migrated provider-level credential for %s to account %s", p.ID, PrimaryAccountID(p.ID))
	}

	if changed {
		c.migrated = true
	}
	return changed
}

// findAccount returns the index of the account with the given id, or -1.
func (p *ProviderConfig) findAccount(id string) int {
	for i := range p.Accounts {
		if p.Accounts[i].ID == id {
			return i
		}
	}
	return -1
}

// NeedsPersist reports that Normalize changed something on this instance, so
// the canonical form has not been written to disk yet.
func (c *Config) NeedsPersist() bool {
	return c != nil && c.migrated
}

// Save writes the config to path. It normalizes first, so a saved file is
// always canonical, and writes atomically: a temp file in the destination
// directory, flushed, then renamed over the target. A crash mid-write leaves
// the previous config intact rather than a truncated one.
func (c *Config) Save(path string) error {
	c.Normalize()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("serialize yaml: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpName := tmp.Name()

	// Anything failing from here on leaves a half-written temp file behind.
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}

	if err := os.Chmod(tmpName, 0600); err != nil {
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace config file: %w", err)
	}

	committed = true
	// The canonical form is now on disk.
	c.migrated = false
	return nil
}
