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
	if _, _, err := store.InsertOrUpdateModels("openai", []string{"gpt-4o", "gpt-4o-mini", "o3-mini"}); err != nil {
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

func TestInsertOrUpdateModelsAddedCount(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "radar_added_test.db")

	db, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	defer db.Close()

	store := &RadarStore{db: db}
	store.ensureTable()

	provider := "addedprov"
	cases := []struct {
		name      string
		models    []string
		wantSaved int
		wantAdded int
	}{
		{"new provider all added", []string{"m1", "m2", "m3"}, 3, 3},
		{"same models none added", []string{"m1", "m2", "m3"}, 3, 0},
		{"one new among existing", []string{"m1", "m2", "m3", "m4"}, 4, 1},
		// saved counts every successful upsert (duplicates included);
		// added counts each distinct new model only once.
		{"duplicate new model counted once", []string{"m5", "m5"}, 2, 1},
	}
	for _, tc := range cases {
		saved, added, err := store.InsertOrUpdateModels(provider, tc.models)
		if err != nil {
			t.Fatalf("%s: InsertOrUpdateModels failed: %v", tc.name, err)
		}
		if saved != tc.wantSaved || added != tc.wantAdded {
			t.Errorf("%s: saved=%d added=%d, want saved=%d added=%d", tc.name, saved, added, tc.wantSaved, tc.wantAdded)
		}
	}

	// After pruning m4, re-adding it counts as added again (state-based).
	if _, err := store.PruneModels(provider, []string{"m1", "m2", "m3", "m5"}); err != nil {
		t.Fatalf("PruneModels failed: %v", err)
	}
	saved, added, err := store.InsertOrUpdateModels(provider, []string{"m4"})
	if err != nil {
		t.Fatalf("re-add pruned model failed: %v", err)
	}
	if saved != 1 || added != 1 {
		t.Errorf("re-added pruned model: saved=%d added=%d, want 1/1", saved, added)
	}

	// A different provider has its own catalog: m1 is new there.
	saved, added, err = store.InsertOrUpdateModels("otherprov", []string{"m1"})
	if err != nil {
		t.Fatalf("other provider insert failed: %v", err)
	}
	if saved != 1 || added != 1 {
		t.Errorf("other provider: saved=%d added=%d, want 1/1", saved, added)
	}
}
