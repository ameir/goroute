package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/auth"
	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
)

// syncPruneFakeProvider is a hermetic providers.Provider whose Models()
// result is fully controlled by the test.
type syncPruneFakeProvider struct {
	id     string
	models []providers.ModelInfo
	err    error
}

func (p *syncPruneFakeProvider) ID() string   { return p.id }
func (p *syncPruneFakeProvider) Type() string { return "sync-prune-fake" }
func (p *syncPruneFakeProvider) IsHealthy() bool {
	return true
}
func (p *syncPruneFakeProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	return io.NopCloser(strings.NewReader(`{}`)), false, http.StatusOK, nil
}
func (p *syncPruneFakeProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return &providers.EmbeddingResponse{Object: "list", Model: req.Model}, nil
}
func (p *syncPruneFakeProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return p.models, p.err
}

type syncPruneLogBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncPruneLogBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *syncPruneLogBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
func (l *syncPruneLogBuf) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
}

func captureSyncPruneLogs(t *testing.T) *syncPruneLogBuf {
	t.Helper()
	buf := &syncPruneLogBuf{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

func newSyncPruneServer(t *testing.T, prov providers.Provider) *Server {
	t.Helper()
	dir := t.TempDir()
	r := router.NewRouter()
	r.RegisterProvider(prov)
	srv := NewServer(r, quota.NewLimiter(), false)
	srv.SetConfigPaths(filepath.Join(dir, "config.yaml"), filepath.Join(dir, "vault.json"))
	return srv
}

func seedSyncPruneState(t *testing.T, provider string, radarModels []string, combos map[string]string) {
	t.Helper()
	if _, _, err := storage.GetRadarStore().InsertOrUpdateModels(provider, radarModels); err != nil {
		t.Fatalf("seed radar models for %s: %v", provider, err)
	}
	for name, targets := range combos {
		if err := storage.GetDB().SaveCombo(name, "failover", targets); err != nil {
			t.Fatalf("seed combo %q: %v", name, err)
		}
	}
	names := make([]string, 0, len(combos))
	for name := range combos {
		names = append(names, name)
	}
	t.Cleanup(func() {
		for _, n := range names {
			_ = storage.GetDB().DeleteCombo(n)
		}
		_, _ = storage.GetRadarStore().PruneModels(provider, nil)
	})
}

func syncPruneComboTargets(t *testing.T, name string) ([]map[string]interface{}, bool) {
	t.Helper()
	combos, err := storage.GetDB().GetCombos()
	if err != nil {
		t.Fatalf("GetCombos: %v", err)
	}
	for _, c := range combos {
		n, _ := c["name"].(string)
		if n != name {
			continue
		}
		raw, _ := c["targets"].([]interface{})
		var out []map[string]interface{}
		for _, item := range raw {
			if m, ok := item.(map[string]interface{}); ok {
				out = append(out, m)
			}
		}
		return out, true
	}
	return nil, false
}

func syncPruneRadarModels(t *testing.T, provider string) map[string]bool {
	t.Helper()
	entries, err := storage.GetRadarStore().ListEntries()
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	out := map[string]bool{}
	for _, e := range entries {
		if e.Provider == provider {
			out[e.Model] = true
		}
	}
	return out
}

func TestSyncProviderModelsLogsPrunedModelsAndCombos(t *testing.T) {
	providerID := "syncprov-log"
	fake := &syncPruneFakeProvider{
		id: providerID,
		models: []providers.ModelInfo{
			{ID: "keep-model"},
			{ID: "new-model"},
		},
	}
	srv := newSyncPruneServer(t, fake)
	logBuf := captureSyncPruneLogs(t)

	seedSyncPruneState(t, providerID,
		[]string{"keep-model", "stale-model"},
		map[string]string{
			"sync-log-main":      `[{"provider_id":"syncprov-log","model":"stale-model"},{"provider_id":"syncprov-log","model":"keep-model"}]`,
			"sync-log-doomed":    `[{"provider_id":"syncprov-log","model":"stale-model"}]`,
			"sync-log-untouched": `[{"provider_id":"other","model":"keep-model"}]`,
		},
	)

	saved, added, removed, combosModified, combosDeleted, err := srv.syncProviderModels(providerID, 5*time.Second)
	if err != nil {
		t.Fatalf("syncProviderModels failed: %v", err)
	}
	if saved != 2 {
		t.Errorf("saved = %d, want 2", saved)
	}
	// keep-model already existed; only new-model is added.
	if added != 1 {
		t.Errorf("added = %d, want 1", added)
	}
	if len(removed) != 1 || removed[0] != "stale-model" {
		t.Errorf("removed = %v, want [stale-model]", removed)
	}
	if combosModified != 1 || combosDeleted != 1 {
		t.Errorf("combosModified=%d combosDeleted=%d, want 1/1", combosModified, combosDeleted)
	}

	logs := logBuf.String()
	wantOnce := []string{
		`Pruned stale model "syncprov-log"/"stale-model"`,
		`Removed target "syncprov-log"/"stale-model" from combo "sync-log-main"`,
		`Removed target "syncprov-log"/"stale-model" from combo "sync-log-doomed"`,
		`deleted combo "sync-log-doomed"`,
	}
	for _, want := range wantOnce {
		if n := strings.Count(logs, want); n != 1 {
			t.Errorf("log line %q appeared %d times, want exactly 1\nlogs:\n%s", want, n, logs)
		}
	}
	if n := strings.Count(logs, "Removed target"); n != 2 {
		t.Errorf("expected exactly 2 dropped-target log lines, got %d\nlogs:\n%s", n, logs)
	}
	if strings.Contains(logs, "sync-log-untouched") {
		t.Errorf("untouched combo must not appear in prune logs\nlogs:\n%s", logs)
	}

	// DB state matches the logs.
	if got := syncPruneRadarModels(t, providerID); got["stale-model"] || !got["keep-model"] || !got["new-model"] {
		t.Errorf("radar models after sync = %v, want keep-model+new-model only", got)
	}
	if targets, ok := syncPruneComboTargets(t, "sync-log-main"); !ok || len(targets) != 1 || targets[0]["model"] != "keep-model" {
		t.Errorf("sync-log-main targets = %v (present=%v), want only keep-model", targets, ok)
	}
	if _, ok := syncPruneComboTargets(t, "sync-log-doomed"); ok {
		t.Errorf("sync-log-doomed should have been deleted")
	}
	if targets, ok := syncPruneComboTargets(t, "sync-log-untouched"); !ok || len(targets) != 1 {
		t.Errorf("sync-log-untouched targets = %v (present=%v), want unchanged", targets, ok)
	}

	// A repeat sync with nothing stale prunes nothing, adds nothing, and
	// logs no prune lines.
	logBuf.Reset()
	if saved2, added2, removed2, _, _, err := srv.syncProviderModels(providerID, 5*time.Second); err != nil || len(removed2) != 0 || added2 != 0 || saved2 != 2 {
		t.Fatalf("repeat sync saved=%d added=%d removed=%v err=%v, want 2/0/none/nil", saved2, added2, removed2, err)
	}
	if logs2 := logBuf.String(); strings.Contains(logs2, "Pruned stale model") || strings.Contains(logs2, "Removed target") || strings.Contains(logs2, "deleted combo") {
		t.Errorf("repeat sync with nothing removed must not log prune lines\nlogs:\n%s", logs2)
	}
}

func TestSyncProviderModelsSafetyModelsErrorPrunesNothing(t *testing.T) {
	providerID := "syncprov-err-models"
	fake := &syncPruneFakeProvider{id: providerID, err: errors.New("upstream unavailable")}
	srv := newSyncPruneServer(t, fake)
	logBuf := captureSyncPruneLogs(t)

	seedSyncPruneState(t, providerID,
		[]string{"keep-model", "stale-model"},
		map[string]string{
			"sync-safety-combo": `[{"provider_id":"syncprov-err-models","model":"stale-model"}]`,
		},
	)

	saved, added, removed, combosModified, combosDeleted, err := srv.syncProviderModels(providerID, 5*time.Second)
	if err == nil {
		t.Fatalf("expected Models() error to be returned, got nil")
	}
	if saved != 0 || added != 0 || len(removed) != 0 || combosModified != 0 || combosDeleted != 0 {
		t.Errorf("saved=%d added=%d removed=%v modified=%d deleted=%d, want all zero on Models() error", saved, added, removed, combosModified, combosDeleted)
	}
	if got := syncPruneRadarModels(t, providerID); !got["stale-model"] || !got["keep-model"] {
		t.Errorf("radar models after failed sync = %v, want both seeded models intact", got)
	}
	if targets, ok := syncPruneComboTargets(t, "sync-safety-combo"); !ok || len(targets) != 1 {
		t.Errorf("combo after failed sync = %v (present=%v), want untouched", targets, ok)
	}
	if logs := logBuf.String(); strings.Contains(logs, "Pruned stale model") || strings.Contains(logs, "Removed target") || strings.Contains(logs, "deleted combo") {
		t.Errorf("failed Models() sync must not log prune lines\nlogs:\n%s", logs)
	}
}

func TestSyncProviderModelsEmptyCatalogPrunesNothing(t *testing.T) {
	providerID := "syncprov-empty"
	fake := &syncPruneFakeProvider{id: providerID, models: []providers.ModelInfo{}}
	srv := newSyncPruneServer(t, fake)
	logBuf := captureSyncPruneLogs(t)

	seedSyncPruneState(t, providerID,
		[]string{"keep-model", "stale-model"},
		map[string]string{
			"sync-empty-combo": `[{"provider_id":"syncprov-empty","model":"stale-model"}]`,
		},
	)

	saved, added, removed, combosModified, combosDeleted, err := srv.syncProviderModels(providerID, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "empty model catalog") {
		t.Fatalf("empty catalog sync err = %v, want empty-catalog error", err)
	}
	if saved != 0 || added != 0 || len(removed) != 0 || combosModified != 0 || combosDeleted != 0 {
		t.Errorf("saved=%d added=%d removed=%v modified=%d deleted=%d, want all zero on empty catalog", saved, added, removed, combosModified, combosDeleted)
	}
	if got := syncPruneRadarModels(t, providerID); !got["stale-model"] || !got["keep-model"] {
		t.Errorf("radar models after empty-catalog sync = %v, want both seeded models intact", got)
	}
	if targets, ok := syncPruneComboTargets(t, "sync-empty-combo"); !ok || len(targets) != 1 {
		t.Errorf("combo after empty-catalog sync = %v (present=%v), want untouched", targets, ok)
	}
	if logs := logBuf.String(); !strings.Contains(logs, "empty model catalog") {
		t.Errorf("expected empty-catalog warning log line\nlogs:\n%s", logs)
	}
}

func syncJSONCount(t *testing.T, m map[string]interface{}, key string) float64 {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("response missing %q field: %v", key, m)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("response field %q = %T %v, want number", key, v, v)
	}
	return f
}

func TestSyncModelsHandlerReportsAddedAndRemovedCounts(t *testing.T) {
	providerID := "syncprov-added-single"
	fake := &syncPruneFakeProvider{
		id: providerID,
		models: []providers.ModelInfo{
			{ID: "keep-model"},
			{ID: "new-model"},
		},
	}
	srv := newSyncPruneServer(t, fake)
	// Seed: 1 existing (keep-model) + 1 stale (stale-model). Upstream
	// advertises keep-model + new-model, so added=1, removed=1, saved=2.
	seedSyncPruneState(t, providerID, []string{"keep-model", "stale-model"}, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/providers/"+providerID+"/sync-models", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("sync-models response not JSON: %v (%s)", err, w.Body.String())
	}
	if resp["status"] != "ok" {
		t.Fatalf("sync-models status = %v, want ok (body: %s)", resp["status"], w.Body.String())
	}
	if got := syncJSONCount(t, resp, "saved_count"); got != 2 {
		t.Errorf("saved_count = %v, want 2 (body: %s)", got, w.Body.String())
	}
	if got := syncJSONCount(t, resp, "added_count"); got != 1 {
		t.Errorf("added_count = %v, want 1 (body: %s)", got, w.Body.String())
	}
	if got := syncJSONCount(t, resp, "pruned_count"); got != 1 {
		t.Errorf("pruned_count = %v, want 1 (body: %s)", got, w.Body.String())
	}
	removedRaw, _ := resp["removed"].([]interface{})
	if len(removedRaw) != 1 || removedRaw[0] != "stale-model" {
		t.Errorf("removed = %v, want [stale-model] (body: %s)", resp["removed"], w.Body.String())
	}
}

func TestSyncAllModelsHandlerReportsAddedAndRemovedCounts(t *testing.T) {
	providerID := "syncprov-added-all"
	fake := &syncPruneFakeProvider{
		id: providerID,
		models: []providers.ModelInfo{
			{ID: "keep-model"},
			{ID: "new-model"},
		},
	}
	srv := newSyncPruneServer(t, fake)
	seedSyncPruneState(t, providerID, []string{"keep-model", "stale-model"}, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/providers/sync-all-models", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("sync-all response not JSON: %v (%s)", err, w.Body.String())
	}
	if resp["status"] != "ok" {
		t.Fatalf("sync-all status = %v, want ok (body: %s)", resp["status"], w.Body.String())
	}
	if got := syncJSONCount(t, resp, "added_count"); got != 1 {
		t.Errorf("top-level added_count = %v, want 1 (body: %s)", got, w.Body.String())
	}
	if got := syncJSONCount(t, resp, "pruned_count"); got != 1 {
		t.Errorf("top-level pruned_count = %v, want 1 (body: %s)", got, w.Body.String())
	}
	if got := syncJSONCount(t, resp, "saved_count"); got != 2 {
		t.Errorf("top-level saved_count = %v, want 2 (body: %s)", got, w.Body.String())
	}

	results, _ := resp["results"].([]interface{})
	if len(results) != 1 {
		t.Fatalf("sync-all results = %v, want exactly 1 provider (body: %s)", resp["results"], w.Body.String())
	}
	res, _ := results[0].(map[string]interface{})
	if res["provider"] != providerID {
		t.Fatalf("sync-all result provider = %v, want %s (body: %s)", res["provider"], providerID, w.Body.String())
	}
	if got := syncJSONCount(t, res, "added_count"); got != 1 {
		t.Errorf("per-provider added_count = %v, want 1 (body: %s)", got, w.Body.String())
	}
	if got := syncJSONCount(t, res, "pruned_count"); got != 1 {
		t.Errorf("per-provider pruned_count = %v, want 1 (body: %s)", got, w.Body.String())
	}
	if got := syncJSONCount(t, res, "saved_count"); got != 2 {
		t.Errorf("per-provider saved_count = %v, want 2 (body: %s)", got, w.Body.String())
	}

	// Top-level added_count must equal the sum over ok providers.
	sumOK := 0.0
	for _, raw := range results {
		r, _ := raw.(map[string]interface{})
		if r["status"] == "ok" {
			sumOK += syncJSONCount(t, r, "added_count")
		}
	}
	if top := syncJSONCount(t, resp, "added_count"); top != sumOK {
		t.Errorf("top-level added_count = %v, want sum over ok providers = %v", top, sumOK)
	}
}

// TestSyncProviderModelsPruneFailureIsSurfaced forces the radar store to fail
// (closed DB) and asserts the failure is returned/logged (not swallowed as
// success) and that combo pruning does not run on the unreliable removed
// list. It must run last in this file: it closes and reopens the shared test
// DB (located via the TestMain temp dir + GOROUTE_DB_PATH).
func TestSyncProviderModelsPruneFailureIsSurfaced(t *testing.T) {
	providerID := "syncprov-err"
	fake := &syncPruneFakeProvider{
		id:     providerID,
		models: []providers.ModelInfo{{ID: "keep-model"}},
	}
	srv := newSyncPruneServer(t, fake)
	logBuf := captureSyncPruneLogs(t)

	seedSyncPruneState(t, providerID,
		[]string{"keep-model", "stale-model"},
		map[string]string{
			"sync-err-combo": `[{"provider_id":"syncprov-err","model":"stale-model"},{"provider_id":"syncprov-err","model":"keep-model"}]`,
		},
	)

	// Warm the auth store (middleware calls auth.GetStore() per request,
	// which lazily calls storage.GetDB()) so the closed-DB window below is
	// not silently healed by a lazy reopen inside request middleware.
	_ = auth.GetStore()

	if err := storage.GetDB().Close(); err != nil {
		t.Fatalf("close DB: %v", err)
	}

	// Direct sync: error surfaced, no combo pruning on a bogus removed list.
	_, _, removed, combosModified, combosDeleted, err := srv.syncProviderModels(providerID, 5*time.Second)
	if err == nil {
		t.Errorf("expected prune failure to be returned as error, got nil (removed=%v)", removed)
	} else if !strings.Contains(err.Error(), "prune") {
		t.Errorf("sync error %q should mention the failed prune", err.Error())
	}
	if combosModified != 0 || combosDeleted != 0 {
		t.Errorf("combosModified=%d combosDeleted=%d, want 0/0 when prune failed", combosModified, combosDeleted)
	}
	if logs := logBuf.String(); !strings.Contains(logs, "failed to prune stale models for provider syncprov-err") {
		t.Errorf("expected prune-failure warning log line\nlogs:\n%s", logs)
	}
	if logs := logBuf.String(); strings.Contains(logs, "Removed target") {
		t.Errorf("combo pruning must not run (or log drops) after a failed PruneModels\nlogs:\n%s", logs)
	}

	// Single-provider handler: status error, counts fields still present.
	req := httptest.NewRequest(http.MethodPost, "/api/providers/"+providerID+"/sync-models", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var single map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &single); err != nil {
		t.Fatalf("single sync handler response not JSON: %v (%s)", err, w.Body.String())
	}
	if single["status"] != "error" {
		t.Errorf("single sync status = %v, want error (body: %s)", single["status"], w.Body.String())
	}
	if _, ok := single["saved_count"]; !ok {
		t.Errorf("single sync error response must still carry saved_count (body: %s)", w.Body.String())
	}
	if _, ok := single["added_count"]; !ok {
		t.Errorf("single sync error response must still carry added_count (body: %s)", w.Body.String())
	}
	if _, ok := single["pruned_count"]; !ok {
		t.Errorf("single sync error response must still carry pruned_count (body: %s)", w.Body.String())
	}
	if _, ok := single["combos_deleted"]; !ok {
		t.Errorf("single sync error response must still carry combos_deleted (body: %s)", w.Body.String())
	}

	// Sync-all handler: this provider's result is marked error.
	reqAll := httptest.NewRequest(http.MethodPost, "/api/providers/sync-all-models", nil)
	wAll := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wAll, reqAll)
	var all map[string]interface{}
	if err := json.Unmarshal(wAll.Body.Bytes(), &all); err != nil {
		t.Fatalf("sync-all handler response not JSON: %v (%s)", err, wAll.Body.String())
	}
	results, _ := all["results"].([]interface{})
	found := false
	for _, raw := range results {
		res, _ := raw.(map[string]interface{})
		if res["provider"] == providerID {
			found = true
			if res["status"] != "error" {
				t.Errorf("sync-all result for %s status = %v, want error (body: %s)", providerID, res["status"], wAll.Body.String())
			}
			if _, ok := res["added_count"]; !ok {
				t.Errorf("sync-all result for %s must carry added_count (body: %s)", providerID, wAll.Body.String())
			}
		}
	}
	if !found {
		t.Fatalf("sync-all results missing provider %s (body: %s)", providerID, wAll.Body.String())
	}

	// Reopen the same DB file that holds the seeded combo and prove combo
	// pruning never ran: stale target still present, radar row intact.
	reopenSyncPruneDB(t, "sync-err-combo")
	if targets, ok := syncPruneComboTargets(t, "sync-err-combo"); !ok || len(targets) != 2 {
		t.Errorf("combo after failed sync + reopen = %v (present=%v), want both original targets", targets, ok)
	}
	if got := syncPruneRadarModels(t, providerID); !got["stale-model"] {
		t.Errorf("radar stale-model after failed sync = %v, want still present", got)
	}
}

func reopenSyncPruneDB(t *testing.T, sentinelCombo string) {
	t.Helper()
	dir := filepath.Dir(os.Getenv("GOROUTE_DB_PATH"))
	files, err := filepath.Glob(filepath.Join(dir, "*.db"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no candidate test DB files in %s (err=%v)", dir, err)
	}
	sort.Strings(files)
	for _, f := range files {
		if _, err := storage.InitDB(f); err != nil {
			continue
		}
		combos, err := storage.GetDB().GetCombos()
		if err != nil {
			continue
		}
		for _, c := range combos {
			if n, _ := c["name"].(string); n == sentinelCombo {
				return
			}
		}
	}
	t.Fatalf("could not reopen DB containing sentinel combo %q (candidates %v)", sentinelCombo, files)
}
