package keys

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/storage"
)

// KeyPrefix is the visible prefix of every minted virtual key.
const KeyPrefix = "sk-goroute-"

var (
	// ErrKeyNotFound is returned when a key ID does not exist.
	ErrKeyNotFound = errors.New("api key not found")

	// ErrInvalidKey is returned when a presented key is unknown or revoked.
	ErrInvalidKey = errors.New("invalid or revoked API key")

	// ErrKeyExpired is returned when a key is past its ExpiresAt.
	ErrKeyExpired = errors.New("API key has expired")

	// ErrModelNotAllowed is returned when a key's allowlist excludes the model.
	ErrModelNotAllowed = errors.New("API key not permitted to access this model")

	// ErrRateLimited is returned when a key exceeds its MaxRPM.
	ErrRateLimited = errors.New("API key rate limit exceeded")

	// ErrMissingKey is returned when no credential was presented at all.
	ErrMissingKey = errors.New("missing API key (provide via Authorization: Bearer, x-api-key, or x-goog-api-key)")
)

// Manager holds virtual keys in memory and persists them to config.yaml.
type Manager struct {
	mu      sync.RWMutex
	cfgPath string
	keys    map[string]*config.VirtualKey // by raw key string
	byID    map[string]*config.VirtualKey // by ID
	limiter *quota.Limiter

	// requireKey locks inference to registered keys even when none exist, so
	// revoking the last key does not reopen the gateway.
	requireKey bool
}

// NewManager builds a manager over the given config path.
func NewManager(cfgPath string) *Manager {
	m := &Manager{
		cfgPath: cfgPath,
		keys:    make(map[string]*config.VirtualKey),
		byID:    make(map[string]*config.VirtualKey),
		limiter: quota.NewLimiter(),
	}
	m.Reload()
	return m
}

// Reload re-reads keys from disk.
func (m *Manager) Reload() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cfg, err := config.Load(m.cfgPath)
	if err != nil {
		return err
	}

	m.requireKey = cfg.Server.RequireAPIKey
	m.keys = make(map[string]*config.VirtualKey)
	m.byID = make(map[string]*config.VirtualKey)
	for i := range cfg.Keys {
		k := &cfg.Keys[i]
		// Restore the usage total persisted by TrackUsage so it survives a
		// restart instead of resetting to whatever config.yaml last held.
		if db := storage.GetDB(); db != nil {
			if stored, err := db.GetVirtualKeyUsage(k.ID); err == nil && stored > k.TotalTokensUsed {
				k.TotalTokensUsed = stored
			}
		}
		m.keys[k.Key] = k
		m.byID[k.ID] = k
		if k.MaxRPM > 0 {
			m.limiter.SetRPM(k.ID, k.MaxRPM)
		}
	}
	return nil
}

// HasKeys reports whether any virtual key is registered. When false the
// gateway allows unauthenticated inference, which is the local single-user
// default, unless RequireAPIKey is set.
func (m *Manager) HasKeys() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.byID) > 0
}

// RequiresKey reports whether inference must present a valid key. True when
// at least one key exists, or when the operator set require_api_key.
func (m *Manager) RequiresKey() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.byID) > 0 || m.requireKey
}

// ListKeys returns all keys with the raw secret redacted.
func (m *Manager) ListKeys() []config.VirtualKey {
	m.mu.RLock()
	defer m.mu.RUnlock()

	res := make([]config.VirtualKey, 0, len(m.byID))
	for _, k := range m.byID {
		res = append(res, redact(*k))
	}
	return res
}

// redact returns a copy of the key safe to hand to a client.
func redact(k config.VirtualKey) config.VirtualKey {
	if len(k.Key) > 16 {
		k.Key = k.Key[:10] + "..." + k.Key[len(k.Key)-4:]
	} else if k.Key != "" {
		k.Key = "***"
	}
	return k
}

// CreateKeyOptions describes a new key.
type CreateKeyOptions struct {
	Name          string
	AllowedModels []string
	MaxRPM        int
	Description   string
	ExpiresAt     *time.Time
}

// CreateKey mints and persists a new virtual key, returning the raw secret
// exactly once. Callers must show it to the operator immediately; it is never
// recoverable from ListKeys afterwards.
func (m *Manager) CreateKey(name string, allowedModels []string, maxRPM int) (*config.VirtualKey, error) {
	return m.CreateKeyWithOptions(CreateKeyOptions{
		Name:          name,
		AllowedModels: allowedModels,
		MaxRPM:        maxRPM,
	})
}

// CreateKeyWithOptions is CreateKey with the full option set.
func (m *Manager) CreateKeyWithOptions(opts CreateKeyOptions) (*config.VirtualKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	cfg, err := config.Load(m.cfgPath)
	if err != nil {
		return nil, err
	}

	raw, err := generateKey()
	if err != nil {
		return nil, err
	}

	newKey := config.VirtualKey{
		ID:            fmt.Sprintf("key_%d", time.Now().UnixNano()),
		Name:          opts.Name,
		Key:           raw,
		IsActive:      true,
		AllowedModels: opts.AllowedModels,
		MaxRPM:        opts.MaxRPM,
		Description:   opts.Description,
		ExpiresAt:     opts.ExpiresAt,
		CreatedAt:     time.Now().UTC(),
	}

	cfg.Keys = append(cfg.Keys, newKey)
	if err := cfg.Save(m.cfgPath); err != nil {
		return nil, err
	}

	stored := newKey
	m.keys[stored.Key] = &stored
	m.byID[stored.ID] = &stored
	if stored.MaxRPM > 0 {
		m.limiter.SetRPM(stored.ID, stored.MaxRPM)
	}

	// Return the raw secret; this is the only time it is available.
	return &newKey, nil
}

func generateKey() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return KeyPrefix + hex.EncodeToString(buf), nil
}

// RevokeKey deletes a key by ID.
func (m *Manager) RevokeKey(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cfg, err := config.Load(m.cfgPath)
	if err != nil {
		return err
	}

	var newKeys []config.VirtualKey
	found := false
	for _, k := range cfg.Keys {
		if k.ID != id {
			newKeys = append(newKeys, k)
		} else {
			found = true
		}
	}
	if !found {
		return ErrKeyNotFound
	}

	cfg.Keys = newKeys
	if err := cfg.Save(m.cfgPath); err != nil {
		return err
	}

	if k, ok := m.byID[id]; ok {
		delete(m.keys, k.Key)
		delete(m.byID, id)
	}
	return nil
}

// UpdateKey patches the mutable fields of a key. A nil pointer leaves the
// corresponding field untouched; MaxRPM of 0 means unlimited.
func (m *Manager) UpdateKey(id string, name *string, allowedModels []string, maxRPM *int, isActive *bool, description *string, expiresAt *time.Time, clearExpiry bool) (*config.VirtualKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	cfg, err := config.Load(m.cfgPath)
	if err != nil {
		return nil, err
	}

	idx := -1
	for i := range cfg.Keys {
		if cfg.Keys[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, ErrKeyNotFound
	}

	k := &cfg.Keys[idx]
	if name != nil {
		k.Name = *name
	}
	if allowedModels != nil {
		k.AllowedModels = allowedModels
	}
	if maxRPM != nil {
		k.MaxRPM = *maxRPM
	}
	if isActive != nil {
		k.IsActive = *isActive
	}
	if description != nil {
		k.Description = *description
	}
	if clearExpiry {
		k.ExpiresAt = nil
	} else if expiresAt != nil {
		k.ExpiresAt = expiresAt
	}

	if err := cfg.Save(m.cfgPath); err != nil {
		return nil, err
	}

	// Refresh the in-memory copy under the same lock.
	if old, ok := m.byID[id]; ok {
		delete(m.keys, old.Key)
	}
	updated := *k
	m.keys[updated.Key] = &updated
	m.byID[updated.ID] = &updated
	if updated.MaxRPM > 0 {
		m.limiter.SetRPM(updated.ID, updated.MaxRPM)
	}

	safe := redact(updated)
	return &safe, nil
}

// ExtractToken pulls a credential from the standard headers or ?key=.
func ExtractToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		trimmed := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if trimmed != "" {
			return trimmed
		}
	}
	if xKey := r.Header.Get("x-api-key"); xKey != "" {
		return strings.TrimSpace(xKey)
	}
	if gKey := r.Header.Get("x-goog-api-key"); gKey != "" {
		return strings.TrimSpace(gKey)
	}
	if r.URL != nil {
		if qKey := r.URL.Query().Get("key"); qKey != "" {
			return strings.TrimSpace(qKey)
		}
	}
	return ""
}

func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return host == "127.0.0.1" || host == "::1" || host == "localhost" || host == ""
}

// ValidateRequest extracts a token and validates it for the given model.
//
// Loopback callers presenting a placeholder credential (local CLI tools that
// send a dummy token) are trusted, matching the documented loopback exemption.
func (m *Manager) ValidateRequest(r *http.Request, model string) (bool, *config.VirtualKey, string) {
	if !m.RequiresKey() {
		return true, nil, ""
	}

	token := ExtractToken(r)

	if r != nil && isLoopback(r.RemoteAddr) {
		if token == "" || isPlaceholderToken(token) {
			return true, nil, ""
		}
	}

	if token == "" {
		return false, nil, ErrMissingKey.Error()
	}
	return m.Validate(token, model)
}

// isPlaceholderToken reports whether a token is a known local dummy rather
// than a real credential.
func isPlaceholderToken(token string) bool {
	switch token {
	case "goroute", "dummy", "test", "antigravity":
		return true
	}
	return strings.HasPrefix(token, "sk-ant-") || strings.Contains(token, "antigravity")
}

// Validate checks a raw key against the store, enforcing active state, expiry,
// model allowlist, and RPM.
//
// Placeholder tokens are NOT trusted here: this entry point has no view of the
// caller's address, so trusting a dummy token would let any remote client
// bypass authentication with "Bearer dummy". Only ValidateRequest, which can
// check loopback, may grant that exemption.
func (m *Manager) Validate(authHeader string, model string) (bool, *config.VirtualKey, string) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// No keys registered and not locked down: open access, the local
	// single-user default.
	if len(m.byID) == 0 && !m.requireKey {
		return true, nil, ""
	}

	token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	if token == "" {
		return false, nil, ErrMissingKey.Error()
	}

	vk, ok := m.keys[token]
	if !ok || !vk.IsActive {
		return false, nil, ErrInvalidKey.Error()
	}

	if vk.ExpiresAt != nil && time.Now().UTC().After(*vk.ExpiresAt) {
		return false, vk, ErrKeyExpired.Error()
	}

	if len(vk.AllowedModels) > 0 && model != "" {
		if !m.ModelAllowed(vk, model) {
			return false, vk, fmt.Sprintf("%s: %q", ErrModelNotAllowed.Error(), model)
		}
	}

	// RPM is enforced last so a rejected request never consumes quota.
	if vk.MaxRPM > 0 && !m.limiter.Allow(vk.ID) {
		return false, vk, ErrRateLimited.Error()
	}

	return true, vk, ""
}

// TrackUsage accumulates token usage against a key and persists the running
// total to SQLite (when a database is available) so it survives a restart.
func (m *Manager) TrackUsage(keyID string, tokens int) {
	if keyID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.byID[keyID]
	if !ok {
		return
	}
	k.TotalTokensUsed += tokens
	now := time.Now().UTC()
	k.LastUsedAt = &now

	// Persist under the same lock as the in-memory update: a read-modify-write
	// from two concurrent requests could otherwise lose an increment. Errors
	// are dropped so usage accounting never breaks an inference response.
	if db := storage.GetDB(); db != nil {
		if prev, err := db.GetVirtualKeyUsage(keyID); err == nil {
			_ = db.SetVirtualKeyUsage(keyID, prev+tokens)
		}
	}
}

func matchGlob(pattern, val string) bool {
	matched, _ := filepath.Match(pattern, val)
	return matched
}

// ModelAllowed reports whether a key's allowlist permits a model. An empty
// allowlist (or nil key) permits everything. Matching is exact, glob, or "*".
func (m *Manager) ModelAllowed(vk *config.VirtualKey, model string) bool {
	if vk == nil || len(vk.AllowedModels) == 0 {
		return true
	}
	for _, pattern := range vk.AllowedModels {
		if pattern == "*" || pattern == model || matchGlob(pattern, model) {
			return true
		}
	}
	return false
}

// KeyForRequest returns the virtual key presented on a request without
// enforcing anything (no expiry, allowlist, or RPM side effects). It exists for
// read-only decisions such as filtering a model listing.
func (m *Manager) KeyForRequest(r *http.Request) *config.VirtualKey {
	token := ExtractToken(r)
	if token == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.keys[token]
}
