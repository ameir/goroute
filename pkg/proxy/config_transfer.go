package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"time"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/storage"
)

// configBundleKind identifies a GoRoute configuration bundle so an unrelated
// JSON file pasted into the import dialog is rejected instead of half-applied.
const configBundleKind = "goroute-config-bundle"

// configBundleVersion is the schema version this build writes and the highest
// it accepts on import.
const configBundleVersion = 1

// configBundle is a portable snapshot of the gateway configuration:
// the YAML config (providers, combos, virtual keys, server) plus the runtime
// state kept in SQLite (settings overrides, egress proxies and assignments).
type configBundle struct {
	Version    int                 `json:"version"`
	Kind       string              `json:"kind"`
	ExportedAt time.Time           `json:"exportedAt"`
	Gateway    configBundleGateway `json:"gateway"`
	Runtime    configBundleRuntime `json:"runtime"`
}

type configBundleGateway struct {
	Server    *config.ServerConfig    `json:"server,omitempty"`
	Providers []config.ProviderConfig `json:"providers,omitempty"`
	Combos    []config.ComboConfig    `json:"combos,omitempty"`
	Keys      []config.VirtualKey     `json:"keys,omitempty"`
}

type configBundleRuntime struct {
	// Settings holds the raw key_value overrides in the "settings" namespace,
	// which is where aliases, thinking budget, fallback chains, system prompt,
	// IP filter and cache config are persisted.
	Settings         map[string]string         `json:"settings,omitempty"`
	Proxies          []storage.ProxyRecord     `json:"proxies,omitempty"`
	ProxyAssignments []storage.ProxyAssignment `json:"proxyAssignments,omitempty"`
}

// configImportSummary reports what an import changed.
type configImportSummary struct {
	Providers        int      `json:"providers"`
	Accounts         int      `json:"accounts"`
	Combos           int      `json:"combos"`
	Keys             int      `json:"keys"`
	Settings         int      `json:"settings"`
	Proxies          int      `json:"proxies"`
	ProxyAssignments int      `json:"proxyAssignments"`
	Warnings         []string `json:"warnings,omitempty"`
	ReloadError      string   `json:"reloadError,omitempty"`
}

// handleExportConfig streams the full configuration as a JSON bundle.
// Credentials are included on purpose: the bundle is a backup, and the UI warns
// before downloading it.
func (s *Server) handleExportConfig(w http.ResponseWriter, r *http.Request) {
	exportedAt := time.Now().UTC()
	bundle := configBundle{
		Version:    configBundleVersion,
		Kind:       configBundleKind,
		ExportedAt: exportedAt,
		Runtime: configBundleRuntime{
			Settings:         map[string]string{},
			Proxies:          []storage.ProxyRecord{},
			ProxyAssignments: []storage.ProxyAssignment{},
		},
	}

	// A missing config file is not fatal: runtime state can still be exported.
	if cfg, err := config.Load(s.configPathOrDefault()); err == nil {
		bundle.Gateway.Server = &cfg.Server
		bundle.Gateway.Providers = cfg.Providers
		bundle.Gateway.Combos = cfg.Combos
		bundle.Gateway.Keys = cfg.Keys
	}

	if db := storage.GetDB(); db != nil {
		if keysList, err := db.ListKeyValueKeys("settings"); err == nil {
			for _, k := range keysList {
				if v, err := db.GetKeyValue("settings", k); err == nil {
					bundle.Runtime.Settings[k] = v
				}
			}
		}
	}

	proxyStore := storage.GetProxyStore()
	if proxies, err := proxyStore.ListProxies(); err == nil && proxies != nil {
		bundle.Runtime.Proxies = proxies
	}
	if assignments, err := proxyStore.ListAssignments(); err == nil && assignments != nil {
		bundle.Runtime.ProxyAssignments = assignments
	}

	filename := fmt.Sprintf("goroute-config-%s.json", exportedAt.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(bundle)
}

// handleImportConfig merges a bundle into the live configuration and reloads
// the router. Existing entries are upserted by ID (providers, accounts, keys),
// by name (combos) or by key (runtime settings); everything not present in the
// bundle is left untouched.
func (s *Server) handleImportConfig(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	var bundle configBundle
	if err := json.NewDecoder(r.Body).Decode(&bundle); err != nil {
		http.Error(w, "invalid config bundle json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if bundle.Kind != "" && bundle.Kind != configBundleKind {
		http.Error(w, fmt.Sprintf("unsupported bundle kind %q (want %q)", bundle.Kind, configBundleKind), http.StatusBadRequest)
		return
	}
	if bundle.Version > configBundleVersion {
		http.Error(w, fmt.Sprintf("bundle version %d is newer than this server supports (%d)", bundle.Version, configBundleVersion), http.StatusBadRequest)
		return
	}

	summary, err := s.importConfigBundle(&bundle)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":  false,
			"error":    err.Error(),
			"imported": summary,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":  true,
		"imported": summary,
	})
}

func (s *Server) importConfigBundle(bundle *configBundle) (configImportSummary, error) {
	var summary configImportSummary

	cfgPath := s.configPathOrDefault()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		// A missing file is a fresh install: start from defaults so the bundle
		// can materialize a config. Any other error (e.g. malformed YAML) must
		// abort instead of silently clobbering the operator's config.
		if !errors.Is(err, fs.ErrNotExist) {
			return summary, fmt.Errorf("load existing config: %w", err)
		}
		cfg = config.DefaultConfig()
	}

	// ---- Gateway YAML config ----
	gw := bundle.Gateway
	if gw.Server != nil {
		mergeServerConfig(&cfg.Server, *gw.Server)
	}
	for _, incoming := range gw.Providers {
		if incoming.ID == "" {
			continue
		}
		idx := -1
		for i := range cfg.Providers {
			if cfg.Providers[i].ID == incoming.ID {
				idx = i
				break
			}
		}
		if idx == -1 {
			cfg.Providers = append(cfg.Providers, incoming)
		} else {
			cfg.Providers[idx] = mergeProviderConfig(cfg.Providers[idx], incoming)
		}
		summary.Providers++
		summary.Accounts += len(incoming.Accounts)
	}
	for _, incoming := range gw.Combos {
		if incoming.Name == "" {
			continue
		}
		replaced := false
		for i := range cfg.Combos {
			if cfg.Combos[i].Name == incoming.Name {
				cfg.Combos[i] = incoming
				replaced = true
				break
			}
		}
		if !replaced {
			cfg.Combos = append(cfg.Combos, incoming)
		}
		summary.Combos++
	}
	for _, incoming := range gw.Keys {
		if incoming.ID == "" && incoming.Key == "" {
			continue
		}
		replaced := false
		for i := range cfg.Keys {
			sameID := incoming.ID != "" && cfg.Keys[i].ID == incoming.ID
			sameKey := incoming.ID == "" && incoming.Key != "" && cfg.Keys[i].Key == incoming.Key
			if sameID || sameKey {
				cfg.Keys[i] = incoming
				replaced = true
				break
			}
		}
		if !replaced {
			cfg.Keys = append(cfg.Keys, incoming)
		}
		summary.Keys++
	}

	if err := cfg.Save(cfgPath); err != nil {
		return summary, fmt.Errorf("save config: %w", err)
	}

	// ---- Runtime state (SQLite) ----
	db := storage.GetDB()
	settingsStore := storage.GetSettingsStore()

	for k, v := range bundle.Runtime.Settings {
		if err := importSetting(db, settingsStore, k, v); err != nil {
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("setting %s: %v", k, err))
			continue
		}
		summary.Settings++
	}

	proxyStore := storage.GetProxyStore()
	for _, p := range bundle.Runtime.Proxies {
		if p.ID == "" {
			summary.Warnings = append(summary.Warnings, "skipped proxy without id")
			continue
		}
		if existing, err := proxyStore.GetProxy(p.ID); err == nil && existing != nil {
			if _, err := proxyStore.UpdateProxy(p.ID, proxyRecordUpdate(p)); err != nil {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("proxy %s: %v", p.ID, err))
				continue
			}
		} else {
			if p.Status == "" {
				p.Status = "active"
			}
			if err := proxyStore.CreateProxy(p); err != nil {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("proxy %s: %v", p.ID, err))
				continue
			}
		}
		summary.Proxies++
	}
	for _, a := range bundle.Runtime.ProxyAssignments {
		if err := proxyStore.SetAssignment(a.ProxyID, a.Scope, a.ScopeID); err != nil {
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("proxy assignment %s/%s: %v", a.Scope, a.ScopeID, err))
			continue
		}
		summary.ProxyAssignments++
	}

	// Rebuild providers/combos from the saved config and re-resolve proxy
	// assignments so the imported state takes effect immediately.
	if err := s.Reload(); err != nil {
		summary.ReloadError = err.Error()
	}

	return summary, nil
}

// importSetting applies one raw key_value setting, routing known structured
// keys through their typed setters so in-memory state is refreshed too.
func importSetting(db *storage.DBStore, settingsStore *storage.SettingsStore, key, value string) error {
	switch key {
	case "modelAliases":
		var incoming map[string]string
		if err := json.Unmarshal([]byte(value), &incoming); err != nil {
			return err
		}
		merged := storage.GetModelAliasesSnapshot().Custom
		if merged == nil {
			merged = map[string]string{}
		}
		for k, v := range incoming {
			merged[k] = v
		}
		return storage.SetCustomAliases(db, merged)
	case "thinkingBudget":
		var cfg storage.ThinkingBudgetConfig
		if err := json.Unmarshal([]byte(value), &cfg); err != nil {
			return err
		}
		return storage.SetThinkingBudgetConfig(db, cfg)
	case "fallbackChains":
		var chains map[string][]string
		if err := json.Unmarshal([]byte(value), &chains); err != nil {
			return err
		}
		for model, chain := range chains {
			if err := storage.RegisterFallbackChain(db, model, chain); err != nil {
				return err
			}
		}
		return nil
	case "systemPrompt":
		var cfg storage.SystemPromptConfig
		if err := json.Unmarshal([]byte(value), &cfg); err != nil {
			return err
		}
		return storage.SetSystemPromptConfig(db, cfg)
	case "ipFilter":
		var cfg storage.IPFilterConfig
		if err := json.Unmarshal([]byte(value), &cfg); err != nil {
			return err
		}
		return storage.SetIPFilterConfig(db, cfg)
	case "cacheConfig":
		var cfg storage.CacheConfig
		if err := json.Unmarshal([]byte(value), &cfg); err != nil {
			return err
		}
		return storage.SetCacheConfig(db, cfg)
	default:
		if settingsStore != nil {
			return settingsStore.UpdateKey(key, value)
		}
		return nil
	}
}

// mergeServerConfig applies non-zero fields from src onto dst so a partial
// bundle cannot blank out the listener configuration by omission.
func mergeServerConfig(dst *config.ServerConfig, src config.ServerConfig) {
	if src.Host != "" {
		dst.Host = src.Host
	}
	if src.Port != 0 {
		dst.Port = src.Port
	}
	if src.StorageDir != "" {
		dst.StorageDir = src.StorageDir
	}
	dst.DisableDashboard = src.DisableDashboard
	dst.EnableDashboard = src.EnableDashboard
	dst.RequireAPIKey = src.RequireAPIKey
}

// mergeProviderConfig upserts a provider: non-empty scalar fields win, headers
// are merged, and accounts are upserted by ID.
func mergeProviderConfig(dst, src config.ProviderConfig) config.ProviderConfig {
	if src.Type != "" {
		dst.Type = src.Type
	}
	if src.BaseURL != "" {
		dst.BaseURL = src.BaseURL
	}
	if src.APIKey != "" {
		dst.APIKey = src.APIKey
	}
	if src.RefreshToken != "" {
		dst.RefreshToken = src.RefreshToken
	}
	if src.ProfileARN != "" {
		dst.ProfileARN = src.ProfileARN
	}
	if src.Strategy != "" {
		dst.Strategy = src.Strategy
	}
	dst.Disabled = src.Disabled
	if len(src.Headers) > 0 {
		if dst.Headers == nil {
			dst.Headers = map[string]string{}
		}
		for k, v := range src.Headers {
			dst.Headers[k] = v
		}
	}
	for _, incoming := range src.Accounts {
		merged := false
		if incoming.ID != "" {
			for i := range dst.Accounts {
				if dst.Accounts[i].ID == incoming.ID {
					dst.Accounts[i] = mergeAccountConfig(dst.Accounts[i], incoming)
					merged = true
					break
				}
			}
		}
		if !merged {
			dst.Accounts = append(dst.Accounts, incoming)
		}
	}
	return dst
}

// mergeAccountConfig upserts one account; credentials are only overwritten
// when the bundle actually carries a value for them.
func mergeAccountConfig(dst, src config.AccountConfig) config.AccountConfig {
	if src.Pool != "" {
		dst.Pool = src.Pool
	}
	if src.Email != "" {
		dst.Email = src.Email
	}
	if src.RefreshToken != "" {
		dst.RefreshToken = src.RefreshToken
	}
	if src.AccessToken != "" {
		dst.AccessToken = src.AccessToken
	}
	if !src.ExpiresAt.IsZero() {
		dst.ExpiresAt = src.ExpiresAt
	}
	if src.ProjectID != "" {
		dst.ProjectID = src.ProjectID
	}
	if src.ProfileARN != "" {
		dst.ProfileARN = src.ProfileARN
	}
	if src.APIKey != "" {
		dst.APIKey = src.APIKey
	}
	if src.AccountID != "" {
		dst.AccountID = src.AccountID
	}
	if src.Status != "" {
		dst.Status = src.Status
	}
	dst.Disabled = src.Disabled
	if src.Weight != 0 {
		dst.Weight = src.Weight
	}
	return dst
}

// proxyRecordUpdate converts a full proxy record into the patch shape used by
// ProxyStore.UpdateProxy. An empty password means "keep the stored one".
func proxyRecordUpdate(p storage.ProxyRecord) storage.ProxyUpdate {
	u := storage.ProxyUpdate{
		Name:     &p.Name,
		Type:     &p.Type,
		Host:     &p.Host,
		Port:     &p.Port,
		Username: &p.Username,
		Region:   &p.Region,
		Notes:    &p.Notes,
		Status:   &p.Status,
	}
	if p.Password != "" {
		u.Password = &p.Password
	}
	return u
}
