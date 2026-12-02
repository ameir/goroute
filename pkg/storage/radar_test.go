package storage

import (
	"path/filepath"
	"testing"
)

func TestRadarPruneModels(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "radar_test.db")

	db, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	defer db.Close()

	store := &RadarStore{db: db}
	store.ensureTable()

	// Seed three models for provider "openai".
	if _, err := store.InsertOrUpdateModels("openai", []string{"gpt-4o", "gpt-4o-mini", "o3-mini"}); err != nil {
		t.Fatalf("InsertOrUpdateModels failed: %v", err)
	}

	// Upstream now only reports gpt-4o and o3-mini: gpt-4o-mini must be pruned.
	removed, err := store.PruneModels("openai", []string{"gpt-4o", "o3-mini"})
	if err != nil {
		t.Fatalf("PruneModels failed: %v", err)
	}
	if len(removed) != 1 || removed[0] != "gpt-4o-mini" {
		t.Fatalf("expected [gpt-4o-mini] removed, got %v", removed)
	}

	entries, err := store.ListEntries()
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 remaining models, got %d", len(entries))
	}
	for _, e := range entries {
		if e.Model == "gpt-4o-mini" {
			t.Errorf("gpt-4o-mini should have been pruned")
		}
	}

	// An empty authoritative list removes every model for the provider.
	removed, err = store.PruneModels("openai", nil)
	if err != nil {
		t.Fatalf("PruneModels(empty) failed: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("expected 2 removed on empty keep, got %d (%v)", len(removed), removed)
	}
	entries, _ = store.ListEntries()
	if len(entries) != 0 {
		t.Fatalf("expected 0 models after empty prune, got %d", len(entries))
	}
}