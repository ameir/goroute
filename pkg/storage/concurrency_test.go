package storage

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestConcurrentWritesWaitForBusyTimeout verifies that writes on separate
// pooled connections wait for a held write transaction instead of failing
// immediately with SQLITE_BUSY. The busy_timeout must be configured per
// connection (via the DSN); a one-shot PRAGMA at init only covers the single
// connection it ran on, so new pooled connections fail instantly.
func TestConcurrentWritesWaitForBusyTimeout(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "busy_test.db")
	db, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	defer db.Close()

	radar := &RadarStore{db: db}
	radar.ensureTable()
	if _, _, err := radar.InsertOrUpdateModels("prov", []string{"keep", "stale"}); err != nil {
		t.Fatalf("InsertOrUpdateModels failed: %v", err)
	}
	if err := db.SaveCombo("c1", "failover", `[{"provider_id":"prov","model":"stale"},{"provider_id":"prov","model":"keep"}]`); err != nil {
		t.Fatalf("SaveCombo failed: %v", err)
	}

	// Hold the SQLite write lock on a dedicated connection for a deterministic
	// window. Writers that try to write meanwhile must wait, not fail.
	blocker, err := db.db.Begin()
	if err != nil {
		t.Fatalf("begin blocker tx: %v", err)
	}
	if _, err := blocker.Exec(`INSERT INTO key_value(namespace, key, value) VALUES ('test', 'hold', '1') ON CONFLICT(namespace, key) DO UPDATE SET value = '1'`); err != nil {
		t.Fatalf("blocker write: %v", err)
	}

	const writers = 8
	errCh := make(chan error, writers*4)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if err := db.RecordCall(CallLog{
				ID:        fmt.Sprintf("call-%d", i),
				Timestamp: time.Now(),
				Model:     "keep",
				Provider:  "prov",
				AccountID: "acct",
			}); err != nil {
				errCh <- fmt.Errorf("RecordCall %d: %w", i, err)
			}
			if err := db.SaveCombo(fmt.Sprintf("combo-%d", i), "failover", `[{"provider_id":"prov","model":"keep"}]`); err != nil {
				errCh <- fmt.Errorf("SaveCombo %d: %w", i, err)
			}
			if _, _, _, err := db.PruneComboModelsDetailed("prov", []string{"stale"}); err != nil {
				errCh <- fmt.Errorf("PruneComboModelsDetailed %d: %w", i, err)
			}
			if _, err := radar.PruneModels("prov", []string{"keep"}); err != nil {
				errCh <- fmt.Errorf("PruneModels %d: %w", i, err)
			}
		}(i)
	}
	close(start)

	// Let writers pile up on the lock, then release it well within the 10s
	// busy_timeout but far longer than an immediate-fail connection would wait.
	time.Sleep(200 * time.Millisecond)
	if err := blocker.Commit(); err != nil {
		t.Fatalf("blocker commit: %v", err)
	}
	wg.Wait()
	close(errCh)

	var busy []string
	for err := range errCh {
		if strings.Contains(strings.ToLower(err.Error()), "locked") || strings.Contains(err.Error(), "SQLITE_BUSY") {
			busy = append(busy, err.Error())
		} else {
			t.Errorf("unexpected write error: %v", err)
		}
	}
	if len(busy) > 0 {
		t.Fatalf("got %d SQLITE_BUSY failures under contention (busy_timeout not applied per connection?): %s", len(busy), strings.Join(busy, "; "))
	}
}
