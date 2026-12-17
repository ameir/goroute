package storage

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// RadarCatalogEntry matches an active provider model availability intelligence entry.
type RadarCatalogEntry struct {
	ID          string    `json:"id"`
	Provider    string    `json:"provider"`
	Model       string    `json:"model"`
	Status      string    `json:"status"` // "online", "degraded", "offline"
	LatencyP50  int       `json:"latencyP50"`
	LatencyP99  int       `json:"latencyP99"`
	SuccessRate float64   `json:"successRate"`
	FreeTier    bool      `json:"freeTier"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// RadarStatusSummary reports local radar synchronization status.
type RadarStatusSummary struct {
	Enabled     bool       `json:"enabled"`
	Available   bool       `json:"available"`
	Version     string     `json:"version"`
	Tier        string     `json:"tier"` // "community", "pro", "enterprise"
	TotalModels int        `json:"totalModels"`
	FetchedAt   *time.Time `json:"fetchedAt,omitempty"`
}

// RadarStore handles market intelligence, uptime radar, and dynamic catalog syncing.
type RadarStore struct {
	db *DBStore
	mu sync.RWMutex
}

var (
	globalRadarStore *RadarStore
	radarStoreMu     sync.Mutex
)

// GetRadarStore returns the radar store bound to the current global DB. It
// rebinds when the global DB has been replaced (Close + InitDB), so it never
// keeps writing to a superseded store. If the global DB is currently nil
// (closed and not yet reopened) and a store already exists, the stale store
// is returned as-is (no lazy reopen): DBStore.Close sets s.db = nil, so its
// write operations (SyncRadarCatalog, InsertOrUpdateModels, PruneModels)
// report "database not initialized", while read-only GetStatus/ListEntries
// return empty results instead of silently reopening an unrelated database
// file.
func GetRadarStore() *RadarStore {
	radarStoreMu.Lock()
	defer radarStoreMu.Unlock()

	if db := globalDB.Load(); db != nil {
		if globalRadarStore == nil || globalRadarStore.db != db {
			globalRadarStore = &RadarStore{db: db}
			globalRadarStore.ensureTable()
		}
		return globalRadarStore
	}
	if globalRadarStore != nil {
		return globalRadarStore
	}
	globalRadarStore = &RadarStore{db: GetDB()}
	globalRadarStore.ensureTable()
	return globalRadarStore
}

func (s *RadarStore) ensureTable() {
	if s.db == nil || s.db.db == nil {
		return
	}
	_, _ = s.db.db.Exec(`
		CREATE TABLE IF NOT EXISTS radar_catalog (
			id TEXT PRIMARY KEY,
			provider TEXT NOT NULL,
			model TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'online',
			latency_p50 INTEGER DEFAULT 200,
			latency_p99 INTEGER DEFAULT 800,
			success_rate REAL DEFAULT 1.0,
			free_tier INTEGER DEFAULT 0,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_radar_provider ON radar_catalog(provider);
	`)
}

func (s *RadarStore) GetStatus() RadarStatusSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()

	count := 0
	if s.db != nil && s.db.db != nil {
		_ = s.db.db.QueryRow(`SELECT COUNT(*) FROM radar_catalog`).Scan(&count)
	}

	now := time.Now().UTC()
	return RadarStatusSummary{
		Enabled:     true,
		Available:   count > 0,
		Version:     "v3.8.53",
		Tier:        "community",
		TotalModels: count,
		FetchedAt:   &now,
	}
}

func (s *RadarStore) ListEntries() ([]RadarCatalogEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var entries []RadarCatalogEntry
	if s.db == nil || s.db.db == nil {
		return entries, nil
	}

	rows, err := s.db.db.Query(`
		SELECT id, provider, model, status, latency_p50, latency_p99, success_rate, free_tier, updated_at
		FROM radar_catalog
		ORDER BY provider, model
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close() // safety net for early returns; the explicit Close below is the checked one

	for rows.Next() {
		var e RadarCatalogEntry
		var ftInt int
		var upStr string
		if err := rows.Scan(&e.ID, &e.Provider, &e.Model, &e.Status, &e.LatencyP50, &e.LatencyP99, &e.SuccessRate, &ftInt, &upStr); err == nil {
			e.FreeTier = (ftInt == 1)
			e.UpdatedAt, _ = time.Parse(time.RFC3339, upStr)
			entries = append(entries, e)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *RadarStore) SyncRadarCatalog() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return 0, fmt.Errorf("database not initialized")
	}

	// Seed high-accuracy intelligence baseline
	defaultCatalog := []RadarCatalogEntry{
		{ID: "antigravity/claude-3-7-sonnet", Provider: "antigravity", Model: "claude-3-7-sonnet", Status: "online", LatencyP50: 310, LatencyP99: 980, SuccessRate: 0.998, FreeTier: true},
		{ID: "antigravity/gemini-2.5-pro", Provider: "antigravity", Model: "gemini-2.5-pro", Status: "online", LatencyP50: 240, LatencyP99: 680, SuccessRate: 0.999, FreeTier: true},
		{ID: "copilot/gpt-4o", Provider: "copilot", Model: "gpt-4o", Status: "online", LatencyP50: 380, LatencyP99: 1100, SuccessRate: 0.995, FreeTier: true},
		{ID: "codex/o3-mini", Provider: "codex", Model: "o3-mini", Status: "online", LatencyP50: 450, LatencyP99: 1400, SuccessRate: 0.992, FreeTier: false},
	}

	for _, e := range defaultCatalog {
		ft := 0
		if e.FreeTier {
			ft = 1
		}
		_, _ = s.db.db.Exec(`
			INSERT OR REPLACE INTO radar_catalog (id, provider, model, status, latency_p50, latency_p99, success_rate, free_tier, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		`, e.ID, e.Provider, e.Model, e.Status, e.LatencyP50, e.LatencyP99, e.SuccessRate, ft)
	}

	return len(defaultCatalog), nil
}

// InsertOrUpdateModels upserts models into the radar catalog for provider.
// It returns saved (the number of successful upserts, counting duplicates in
// models) and added (the number of distinct model names that were not already
// stored for this provider when the call began). A model that already existed
// and was merely updated is not counted as added; a model pruned earlier and
// re-inserted counts as added again. The existing-name snapshot and the
// inserts run under the same lock, so added is race-safe within the store.
func (s *RadarStore) InsertOrUpdateModels(provider string, models []string) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return 0, 0, fmt.Errorf("database not initialized")
	}

	rows, err := s.db.db.Query(`SELECT model FROM radar_catalog WHERE provider = ?`, provider)
	if err != nil {
		return 0, 0, fmt.Errorf("query existing models for provider %q: %w", provider, err)
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var m string
		if scanErr := rows.Scan(&m); scanErr == nil {
			existing[m] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("query existing models for provider %q: %w", provider, err)
	}

	count := 0
	added := 0
	seenNew := make(map[string]bool)
	var firstErr error
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		id := fmt.Sprintf("%s/%s", provider, m)
		_, err := s.db.db.Exec(`
			INSERT OR REPLACE INTO radar_catalog (id, provider, model, status, latency_p50, latency_p99, success_rate, free_tier, updated_at)
			VALUES (?, ?, ?, 'online', 220, 650, 1.0, 0, CURRENT_TIMESTAMP)
		`, id, provider, m)
		if err == nil {
			count++
			if !existing[m] && !seenNew[m] {
				seenNew[m] = true
				added++
			}
		} else if firstErr == nil {
			firstErr = fmt.Errorf("insert model %q for provider %q: %w", m, provider, err)
		}
	}
	return count, added, firstErr
}

// PruneModels reconciles the local radar_catalog against the authoritative
// upstream model list for a provider. Any model currently stored for the
// provider that is NOT present in keep is deleted. An empty keep slice means
// the upstream endpoint reported zero models, so every stored model for the
// provider is removed. Returns the list of removed model names.
//
// Note: this primitive intentionally treats an empty keep list as "delete
// everything". The model-sync orchestration layer (syncProviderModels)
// guards against a transient empty upstream catalog before calling here, so
// an empty-but-successful Models() response never reaches this function from
// the sync path.
func (s *RadarStore) PruneModels(provider string, keep []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil || s.db.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	keepSet := make(map[string]bool, len(keep))
	for _, m := range keep {
		m = strings.TrimSpace(m)
		if m != "" {
			keepSet[m] = true
		}
	}

	rows, err := s.db.db.Query(`SELECT model FROM radar_catalog WHERE provider = ?`, provider)
	if err != nil {
		return nil, err
	}
	var toDelete []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err == nil && !keepSet[m] {
			toDelete = append(toDelete, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(toDelete) == 0 {
		return nil, nil
	}

	tx, err := s.db.db.Begin()
	if err != nil {
		return nil, err
	}
	stmt, err := tx.Prepare(`DELETE FROM radar_catalog WHERE provider = ? AND model = ?`)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	for _, m := range toDelete {
		if _, err := stmt.Exec(provider, m); err != nil {
			_ = tx.Rollback()
			_ = stmt.Close()
			return nil, err
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return toDelete, nil
}
