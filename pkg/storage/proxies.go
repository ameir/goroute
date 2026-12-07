package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ProxyRecord represents a proxy registration in proxy_registry.
type ProxyRecord struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // "http", "https", "socks5"
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Region   string `json:"region,omitempty"`
	Notes    string `json:"notes,omitempty"`
	Status   string `json:"status"` // "active", "inactive", "error"

	// HasPassword reports that a password is stored, without revealing it.
	// Populated by the listing handler; never persisted.
	HasPassword bool      `json:"hasPassword,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// ProxyAssignment represents a route mapping (global, per-provider, or per-connection).
type ProxyAssignment struct {
	ID        int64     `json:"id"`
	ProxyID   string    `json:"proxyId"`
	Scope     string    `json:"scope"` // "global", "provider", "connection"
	ScopeID   string    `json:"scopeId,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ProxyStore manages proxy registrations and route assignments in SQLite.
type ProxyStore struct {
	db *DBStore
	mu sync.RWMutex
}

var (
	globalProxyStore *ProxyStore
	proxyOnce        sync.Once
)

// GetProxyStore returns the singleton proxy store.
func GetProxyStore() *ProxyStore {
	proxyOnce.Do(func() {
		globalProxyStore = &ProxyStore{
			db: GetDB(),
		}
		globalProxyStore.ensureTables()
	})
	return globalProxyStore
}

func (s *ProxyStore) ensureTables() {
	if s.db == nil || s.db.db == nil {
		return
	}
	_, _ = s.db.db.Exec(`
		CREATE TABLE IF NOT EXISTS proxy_registry (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			type TEXT NOT NULL,
			host TEXT NOT NULL,
			port INTEGER NOT NULL,
			username TEXT,
			password TEXT,
			region TEXT,
			notes TEXT,
			status TEXT NOT NULL DEFAULT 'active',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_proxy_registry_status ON proxy_registry(status);

		CREATE TABLE IF NOT EXISTS proxy_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			proxy_id TEXT NOT NULL,
			scope TEXT NOT NULL,
			scope_id TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(scope, scope_id)
		);

		CREATE INDEX IF NOT EXISTS idx_proxy_assignments_scope ON proxy_assignments(scope, scope_id);
	`)
}

// ListProxies returns all registered proxies.
func (s *ProxyStore) ListProxies() ([]ProxyRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []ProxyRecord
	if s.db == nil || s.db.db == nil {
		return result, nil
	}

	rows, err := s.db.db.Query(`
		SELECT id, name, type, host, port, username, password, region, notes, status, created_at, updated_at
		FROM proxy_registry
		ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var p ProxyRecord
		var u, pw, reg, n sql.NullString
		var caStr, uaStr string

		if err := rows.Scan(
			&p.ID,
			&p.Name,
			&p.Type,
			&p.Host,
			&p.Port,
			&u,
			&pw,
			&reg,
			&n,
			&p.Status,
			&caStr,
			&uaStr,
		); err != nil {
			continue
		}

		if u.Valid {
			p.Username = u.String
		}
		if pw.Valid {
			p.Password = pw.String
		}
		if reg.Valid {
			p.Region = reg.String
		}
		if n.Valid {
			p.Notes = n.String
		}
		p.CreatedAt, _ = time.Parse(time.RFC3339, caStr)
		p.UpdatedAt, _ = time.Parse(time.RFC3339, uaStr)

		result = append(result, p)
	}

	return result, nil
}

// CreateProxy adds a new proxy into the registry.
func (s *ProxyStore) CreateProxy(p ProxyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return fmt.Errorf("database not initialized")
	}

	_, err := s.db.db.Exec(`
		INSERT INTO proxy_registry (id, name, type, host, port, username, password, region, notes, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`, p.ID, p.Name, p.Type, p.Host, p.Port, p.Username, p.Password, p.Region, p.Notes, p.Status)

	return err
}

// ProxyUpdate carries the mutable fields of a proxy. A nil field is left
// untouched, so a caller can rotate a password without resending the host.
//
// Password is a pointer for a second reason: the listing API never returns a
// stored password, so a round-tripped record has an empty one. Treating empty
// as "clear it" would silently wipe credentials on every unrelated edit, so
// only an explicit pointer sets it.
type ProxyUpdate struct {
	Name      *string
	Type      *string
	Host      *string
	Port      *int
	Username  *string
	Password  *string
	Region    *string
	Notes     *string
	Status    *string
	ClearAuth bool
}

// UpdateProxy applies a partial update to a registered proxy.
func (s *ProxyStore) UpdateProxy(id string, u ProxyUpdate) (*ProxyRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	sets := make([]string, 0, 10)
	args := make([]interface{}, 0, 11)

	add := func(column string, value interface{}) {
		sets = append(sets, column+" = ?")
		args = append(args, value)
	}

	if u.Name != nil {
		add("name", *u.Name)
	}
	if u.Type != nil {
		add("type", *u.Type)
	}
	if u.Host != nil {
		add("host", *u.Host)
	}
	if u.Port != nil {
		add("port", *u.Port)
	}
	if u.Username != nil {
		add("username", *u.Username)
	}
	if u.Region != nil {
		add("region", *u.Region)
	}
	if u.Notes != nil {
		add("notes", *u.Notes)
	}
	if u.Status != nil {
		add("status", *u.Status)
	}
	if u.ClearAuth {
		add("username", "")
		add("password", "")
	} else if u.Password != nil {
		add("password", *u.Password)
	}

	if len(sets) == 0 {
		// Nothing to change: return the current row rather than erroring, so a
		// no-op PATCH is harmless.
		row := s.db.db.QueryRow(`
			SELECT id, name, type, host, port, COALESCE(username,''), COALESCE(password,''),
			       COALESCE(region,''), COALESCE(notes,''), status
			FROM proxy_registry WHERE id = ?
		`, id)
		var p ProxyRecord
		if err := row.Scan(&p.ID, &p.Name, &p.Type, &p.Host, &p.Port, &p.Username, &p.Password, &p.Region, &p.Notes, &p.Status); err != nil {
			return nil, fmt.Errorf("proxy not found: %s", id)
		}
		return &p, nil
	}

	sets = append(sets, "updated_at = CURRENT_TIMESTAMP")
	args = append(args, id)

	query := fmt.Sprintf(`UPDATE proxy_registry SET %s WHERE id = ?`, strings.Join(sets, ", "))
	res, err := s.db.db.Exec(query, args...)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("proxy not found: %s", id)
	}

	return s.getProxyLocked(id)
}

// getProxyLocked reads a proxy row; the caller must already hold the lock.
func (s *ProxyStore) getProxyLocked(id string) (*ProxyRecord, error) {
	row := s.db.db.QueryRow(`
		SELECT id, name, type, host, port, COALESCE(username,''), COALESCE(password,''),
		       COALESCE(region,''), COALESCE(notes,''), status
		FROM proxy_registry WHERE id = ?
	`, id)
	var p ProxyRecord
	if err := row.Scan(&p.ID, &p.Name, &p.Type, &p.Host, &p.Port, &p.Username, &p.Password, &p.Region, &p.Notes, &p.Status); err != nil {
		return nil, fmt.Errorf("proxy not found: %s", id)
	}
	return &p, nil
}

// DeleteProxy removes a proxy from the registry and any assignments referencing it.
func (s *ProxyStore) DeleteProxy(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return fmt.Errorf("database not initialized")
	}

	_, _ = s.db.db.Exec(`DELETE FROM proxy_assignments WHERE proxy_id = ?`, id)
	_, err := s.db.db.Exec(`DELETE FROM proxy_registry WHERE id = ?`, id)
	return err
}

// GetProxy returns a single proxy by ID.
func (s *ProxyStore) GetProxy(id string) (*ProxyRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.db == nil || s.db.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	var p ProxyRecord
	var u, pw, reg, n sql.NullString
	var caStr, uaStr string
	err := s.db.db.QueryRow(`
		SELECT id, name, type, host, port, username, password, region, notes, status, created_at, updated_at
		FROM proxy_registry WHERE id = ?
	`, id).Scan(&p.ID, &p.Name, &p.Type, &p.Host, &p.Port, &u, &pw, &reg, &n, &p.Status, &caStr, &uaStr)
	if err != nil {
		return nil, err
	}
	if u.Valid {
		p.Username = u.String
	}
	if pw.Valid {
		p.Password = pw.String
	}
	if reg.Valid {
		p.Region = reg.String
	}
	if n.Valid {
		p.Notes = n.String
	}
	p.CreatedAt, _ = time.Parse(time.RFC3339, caStr)
	p.UpdatedAt, _ = time.Parse(time.RFC3339, uaStr)
	return &p, nil
}

// SetAssignment binds a proxy to a scope. Scope is "global", "provider", or
// "connection"; ScopeID is the provider ID for provider scope and empty for
// global. An existing assignment for the same scope is replaced, so a provider
// can only ever have one proxy.
func (s *ProxyStore) SetAssignment(proxyID, scope, scopeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return fmt.Errorf("database not initialized")
	}
	switch scope {
	case "global", "provider", "connection":
	default:
		return fmt.Errorf("invalid scope %q (want global, provider, or connection)", scope)
	}
	if scope != "global" && scopeID == "" {
		return fmt.Errorf("scope %q requires a scope id", scope)
	}
	if scope == "global" {
		scopeID = ""
	}

	// Verify the proxy exists so we never store a dangling assignment.
	var exists int
	if err := s.db.db.QueryRow(`SELECT COUNT(1) FROM proxy_registry WHERE id = ?`, proxyID).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return fmt.Errorf("proxy %q not found", proxyID)
	}

	_, err := s.db.db.Exec(`
		INSERT INTO proxy_assignments (proxy_id, scope, scope_id, created_at, updated_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(scope, scope_id) DO UPDATE SET
			proxy_id = excluded.proxy_id,
			updated_at = CURRENT_TIMESTAMP
	`, proxyID, scope, scopeID)
	return err
}

// ClearAssignment removes the assignment for a scope.
func (s *ProxyStore) ClearAssignment(scope, scopeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return fmt.Errorf("database not initialized")
	}
	if scope == "global" {
		scopeID = ""
	}
	_, err := s.db.db.Exec(`DELETE FROM proxy_assignments WHERE scope = ? AND scope_id = ?`, scope, scopeID)
	return err
}

// ListAssignments returns every proxy assignment.
func (s *ProxyStore) ListAssignments() ([]ProxyAssignment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []ProxyAssignment
	if s.db == nil || s.db.db == nil {
		return out, nil
	}

	rows, err := s.db.db.Query(`
		SELECT id, proxy_id, scope, COALESCE(scope_id, ''), created_at, updated_at
		FROM proxy_assignments ORDER BY scope, scope_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var a ProxyAssignment
		var caStr, uaStr string
		if err := rows.Scan(&a.ID, &a.ProxyID, &a.Scope, &a.ScopeID, &caStr, &uaStr); err != nil {
			continue
		}
		a.CreatedAt, _ = time.Parse(time.RFC3339, caStr)
		a.UpdatedAt, _ = time.Parse(time.RFC3339, uaStr)
		out = append(out, a)
	}
	return out, nil
}

// ResolveProxy returns the proxy that applies to a provider: a provider-scoped
// assignment wins over the global one. Returns nil when neither applies, or
// when the assigned proxy is not active.
//
// Precedence matters: an operator who sets a global proxy and then overrides
// one provider expects the override to win, not to be shadowed by the global.
func (s *ProxyStore) ResolveProxy(providerID string) (*ProxyRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.db == nil || s.db.db == nil {
		return nil, nil
	}

	// Provider scope first, then global.
	if providerID != "" {
		if p := s.lookupAssignedProxy("provider", providerID); p != nil {
			return p, nil
		}
	}
	if p := s.lookupAssignedProxy("global", ""); p != nil {
		return p, nil
	}
	return nil, nil
}

// lookupAssignedProxy resolves one scope. Caller holds the read lock.
func (s *ProxyStore) lookupAssignedProxy(scope, scopeID string) *ProxyRecord {
	var proxyID string
	err := s.db.db.QueryRow(`
		SELECT proxy_id FROM proxy_assignments WHERE scope = ? AND scope_id = ?
	`, scope, scopeID).Scan(&proxyID)
	if err != nil || proxyID == "" {
		return nil
	}

	var p ProxyRecord
	var u, pw, reg, n sql.NullString
	var caStr, uaStr string
	err = s.db.db.QueryRow(`
		SELECT id, name, type, host, port, username, password, region, notes, status, created_at, updated_at
		FROM proxy_registry WHERE id = ?
	`, proxyID).Scan(&p.ID, &p.Name, &p.Type, &p.Host, &p.Port, &u, &pw, &reg, &n, &p.Status, &caStr, &uaStr)
	if err != nil {
		return nil
	}
	// An inactive proxy is treated as absent rather than as a failure, so
	// disabling a proxy restores direct connections instead of breaking them.
	if p.Status != "" && p.Status != "active" {
		return nil
	}
	if u.Valid {
		p.Username = u.String
	}
	if pw.Valid {
		p.Password = pw.String
	}
	if reg.Valid {
		p.Region = reg.String
	}
	if n.Valid {
		p.Notes = n.String
	}
	p.CreatedAt, _ = time.Parse(time.RFC3339, caStr)
	p.UpdatedAt, _ = time.Parse(time.RFC3339, uaStr)
	return &p
}
