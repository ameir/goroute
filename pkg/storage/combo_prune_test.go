package storage

import (
	"path/filepath"
	"testing"
)

func TestPruneComboModelsDetailed(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "combo_prune_test.db")

	db, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	defer db.Close()

	store := &RadarStore{db: db}
	store.ensureTable()

	provider := "pruneprov"
	if _, _, err := store.InsertOrUpdateModels(provider, []string{"keep-model", "stale-model", "stale-2"}); err != nil {
		t.Fatalf("InsertOrUpdateModels failed: %v", err)
	}

	seedCombos := map[string]string{
		"prune-main":    `[{"provider_id":"pruneprov","model":"stale-model"},{"provider_id":"pruneprov","model":"keep-model"},{"provider_id":"other","model":"x-model"}]`,
		"prune-doomed":  `[{"provider_id":"pruneprov","model":"stale-2"}]`,
		"prune-emptied": `[]`,
		"prune-clean":   `[{"provider_id":"other","model":"y-model"}]`,
	}
	for name, targets := range seedCombos {
		if err := db.SaveCombo(name, "failover", targets); err != nil {
			t.Fatalf("SaveCombo %q failed: %v", name, err)
		}
	}

	// Upstream now advertises only keep-model: both stale models must go.
	removed, err := store.PruneModels(provider, []string{"keep-model"})
	if err != nil {
		t.Fatalf("PruneModels failed: %v", err)
	}
	removedSet := map[string]bool{}
	for _, m := range removed {
		removedSet[m] = true
	}
	if len(removed) != 2 || !removedSet["stale-model"] || !removedSet["stale-2"] {
		t.Fatalf("expected [stale-model stale-2] removed, got %v", removed)
	}

	modified, deleted, detail, err := db.PruneComboModelsDetailed(provider, removed)
	if err != nil {
		t.Fatalf("PruneComboModelsDetailed failed: %v", err)
	}
	if modified != 1 || deleted != 1 {
		t.Fatalf("expected modified=1 deleted=1, got modified=%d deleted=%d", modified, deleted)
	}

	wantDrops := map[ComboTargetDrop]bool{
		{ComboName: "prune-main", ProviderID: "pruneprov", Model: "stale-model"}: true,
		{ComboName: "prune-doomed", ProviderID: "pruneprov", Model: "stale-2"}:   true,
	}
	if len(detail.DroppedTargets) != len(wantDrops) {
		t.Fatalf("expected %d dropped targets, got %d (%v)", len(wantDrops), len(detail.DroppedTargets), detail.DroppedTargets)
	}
	for _, d := range detail.DroppedTargets {
		if !wantDrops[d] {
			t.Errorf("unexpected dropped target %+v", d)
		}
	}
	if len(detail.DeletedCombos) != 1 || detail.DeletedCombos[0] != "prune-doomed" {
		t.Fatalf("expected deleted combos [prune-doomed], got %v", detail.DeletedCombos)
	}

	combos, err := db.GetCombos()
	if err != nil {
		t.Fatalf("GetCombos failed: %v", err)
	}
	byName := map[string][]map[string]interface{}{}
	for _, c := range combos {
		name, _ := c["name"].(string)
		targets, _ := c["targets"].([]interface{})
		var parsed []map[string]interface{}
		for _, raw := range targets {
			if m, ok := raw.(map[string]interface{}); ok {
				parsed = append(parsed, m)
			}
		}
		byName[name] = parsed
	}

	main, ok := byName["prune-main"]
	if !ok {
		t.Fatalf("prune-main should survive pruning")
	}
	if len(main) != 2 {
		t.Fatalf("prune-main expected 2 remaining targets, got %d (%v)", len(main), main)
	}
	for _, tg := range main {
		if tg["model"] == "stale-model" {
			t.Errorf("prune-main still references stale-model: %v", main)
		}
	}
	if _, ok := byName["prune-doomed"]; ok {
		t.Errorf("prune-doomed should have been deleted after losing its only target")
	}
	if _, ok := byName["prune-emptied"]; !ok {
		t.Errorf("prune-emptied (zero targets before prune) should be left alone, not deleted")
	}
	if clean, ok := byName["prune-clean"]; !ok || len(clean) != 1 {
		t.Errorf("prune-clean should be untouched, got %v (present=%v)", clean, ok)
	}

	entries, err := store.ListEntries()
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	for _, e := range entries {
		if e.Provider == provider && e.Model != "keep-model" {
			t.Errorf("radar catalog still holds stale model %s/%s", e.Provider, e.Model)
		}
	}

	// The count-only wrapper keeps the original semantics on a repeat prune:
	// nothing left to remove, nothing changed.
	m2, d2, err := db.PruneComboModels(provider, removed)
	if err != nil || m2 != 0 || d2 != 0 {
		t.Fatalf("repeat PruneComboModels = (%d,%d,%v), want (0,0,nil)", m2, d2, err)
	}
	_, _, detail2, err := db.PruneComboModelsDetailed(provider, removed)
	if err != nil || len(detail2.DroppedTargets) != 0 || len(detail2.DeletedCombos) != 0 {
		t.Fatalf("repeat detailed prune = %+v, %v; want empty detail, nil error", detail2, err)
	}
}
