package storage

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteCallLogs(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	store, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	defer store.Close()

	log := CallLog{
		ID:           "test-req-1",
		Timestamp:    time.Now().UTC(),
		Model:        "claude-3-7-sonnet",
		Provider:     "antigravity",
		AccountID:    "acc-123",
		InputTokens:  120,
		OutputTokens: 350,
		CostUSD:      0.0025,
		LatencyMs:    450,
		StatusCode:   200,
	}

	if err := store.RecordCall(log); err != nil {
		t.Fatalf("RecordCall failed: %v", err)
	}

	logs, err := store.QueryRecentLogs(10, 0)
	if err != nil {
		t.Fatalf("QueryRecentLogs failed: %v", err)
	}

	if len(logs) != 1 {
		t.Fatalf("expected 1 log, got %d", len(logs))
	}
	if logs[0].Model != "claude-3-7-sonnet" {
		t.Errorf("expected claude-3-7-sonnet, got %s", logs[0].Model)
	}
	if logs[0].CostUSD != 0.0025 {
		t.Errorf("expected 0.0025 cost, got %f", logs[0].CostUSD)
	}
}

func TestSaveComboIfAbsentNeverOverwrites(t *testing.T) {
	store, err := InitDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	defer store.Close()

	inserted, err := store.SaveComboIfAbsent("combo-a", "failover", `[{"provider_id":"p1","model":"m1"}]`)
	if err != nil || !inserted {
		t.Fatalf("first insert: inserted=%v err=%v", inserted, err)
	}

	// A racing writer picking the same name must not overwrite the combo.
	inserted, err = store.SaveComboIfAbsent("combo-a", "round_robin", `[{"provider_id":"p2","model":"m2"}]`)
	if err != nil {
		t.Fatalf("second insert err=%v", err)
	}
	if inserted {
		t.Fatalf("second insert reported success for a taken name")
	}

	combos, err := store.GetCombos()
	if err != nil {
		t.Fatalf("GetCombos: %v", err)
	}
	if len(combos) != 1 {
		t.Fatalf("expected 1 combo, got %d (%v)", len(combos), combos)
	}
	if combos[0]["strategy"] != "failover" {
		t.Errorf("combo strategy overwritten: %v", combos[0]["strategy"])
	}
	targets, ok := combos[0]["targets"].([]interface{})
	if !ok || len(targets) != 1 {
		t.Fatalf("unexpected targets: %v", combos[0]["targets"])
	}
	if first, ok := targets[0].(map[string]interface{}); !ok || first["model"] != "m1" {
		t.Errorf("combo targets overwritten: %v", targets[0])
	}

	// A free name still inserts, and SaveCombo keeps its upsert behaviour.
	inserted, err = store.SaveComboIfAbsent("combo-a-copy", "failover", `[{"provider_id":"p1","model":"m1"}]`)
	if err != nil || !inserted {
		t.Fatalf("insert free name: inserted=%v err=%v", inserted, err)
	}
	if err := store.SaveCombo("combo-a", "round_robin", `[{"provider_id":"p2","model":"m2"}]`); err != nil {
		t.Fatalf("SaveCombo upsert: %v", err)
	}
	combos, _ = store.GetCombos()
	for _, c := range combos {
		if c["name"] == "combo-a" && c["strategy"] != "round_robin" {
			t.Errorf("SaveCombo upsert no longer updates: %v", c)
		}
	}
}
