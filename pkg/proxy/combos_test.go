package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
)

func TestNextDuplicateComboName(t *testing.T) {
	cases := []struct {
		name      string
		source    string
		existing  []string
		max       int
		want      string
		wantError bool
	}{
		{name: "plain gets -copy", source: "salam", existing: nil, max: 100, want: "salam-copy"},
		{name: "source itself taken does not block -copy", source: "salam", existing: []string{"salam"}, max: 100, want: "salam-copy"},
		{name: "taken -copy increments to -2", source: "salam", existing: []string{"salam", "salam-copy"}, max: 100, want: "salam-copy-2"},
		{name: "taken -copy and -copy-2 increments to -3", source: "salam", existing: []string{"salam-copy", "salam-copy-2"}, max: 100, want: "salam-copy-3"},
		{name: "duplicating a copy increments on original base", source: "salam-copy", existing: []string{"salam", "salam-copy"}, max: 100, want: "salam-copy-2"},
		{name: "duplicating -copy-2 increments on original base", source: "salam-copy-2", existing: []string{"salam-copy", "salam-copy-2"}, max: 100, want: "salam-copy-3"},
		{name: "duplicating -copy-9 reuses freed -copy", source: "salam-copy-9", existing: []string{"salam-copy-9"}, max: 100, want: "salam-copy"},
		{name: "leading-zero suffix is stripped", source: "salam-copy-01", existing: []string{"salam-copy-01"}, max: 100, want: "salam-copy"},
		{name: "non-numeric -copy-x is not a suffix", source: "salam-copy-x", existing: []string{"salam-copy-x"}, max: 100, want: "salam-copy-x-copy"},
		{name: "-copy in the middle is not a suffix", source: "my-copy-cat", existing: nil, max: 100, want: "my-copy-cat-copy"},
		{name: "bare copy word", source: "copy", existing: nil, max: 100, want: "copy-copy"},
		{name: "name that is only the suffix", source: "-copy", existing: nil, max: 100, want: "-copy-copy"},
		{name: "exhaustion within limit", source: "salam", existing: []string{"salam-copy", "salam-copy-2", "salam-copy-3"}, max: 3, wantError: true},
		{name: "empty source", source: "", existing: nil, max: 100, wantError: true},
		{name: "zero limit", source: "salam", existing: nil, max: 0, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			existing := make(map[string]bool, len(tc.existing))
			for _, n := range tc.existing {
				existing[n] = true
			}
			got, err := nextDuplicateComboName(tc.source, existing, tc.max)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("nextDuplicateComboName(%q) = %q, want %q", tc.source, got, tc.want)
			}
			if existing[got] {
				t.Errorf("candidate %q collides with an existing combo", got)
			}
		})
	}
}

func newComboTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	return srv, cfgPath
}

func cleanupTestCombos(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		_ = storage.GetDB().DeleteCombo(n)
	}
	t.Cleanup(func() {
		for _, n := range names {
			_ = storage.GetDB().DeleteCombo(n)
		}
	})
}

func postCombo(t *testing.T, srv *Server, combo config.ComboConfig) {
	t.Helper()
	body, _ := json.Marshal(combo)
	req := httptest.NewRequest(http.MethodPost, "/api/combos", bytes.NewReader(body))
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("seed combo %q failed: %d %s", combo.Name, w.Code, w.Body.String())
	}
}

type duplicateResponse struct {
	Status         string             `json:"status"`
	Combo          config.ComboConfig `json:"combo"`
	DuplicatedFrom string             `json:"duplicated_from"`
}

func postDuplicate(srv *Server, name string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/combos/"+name+"/duplicate", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func listCombos(t *testing.T, srv *Server) []config.ComboConfig {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/combos", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list combos failed: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Combos []config.ComboConfig `json:"combos"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode list combos: %v", err)
	}
	return resp.Combos
}

func findCombo(combos []config.ComboConfig, name string) *config.ComboConfig {
	for i := range combos {
		if combos[i].Name == name {
			return &combos[i]
		}
	}
	return nil
}

func TestDuplicateComboHandler(t *testing.T) {
	srv, cfgPath := newComboTestServer(t)
	sourceName := "dup-salam"
	cleanupTestCombos(t, sourceName, sourceName+"-copy", sourceName+"-copy-2", sourceName+"-copy-3", sourceName+"-copy-4")

	wantTargets := []config.ComboTarget{
		{ProviderID: "antigravity", Model: "model-a"},
		{ProviderID: "kiro", Model: "model-b", QuotaPercent: 12.5},
		{ProviderID: "combo", Model: "nested-tier"},
	}
	postCombo(t, srv, config.ComboConfig{Name: sourceName, Strategy: "round_robin", Targets: wantTargets})

	duplicate := func(from, wantName string) {
		t.Helper()
		w := postDuplicate(srv, from)
		if w.Code != http.StatusOK {
			t.Fatalf("duplicate %q failed: %d %s", from, w.Code, w.Body.String())
		}
		var resp duplicateResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode duplicate response: %v", err)
		}
		if resp.Combo.Name != wantName {
			t.Fatalf("duplicate %q created %q, want %q", from, resp.Combo.Name, wantName)
		}
		if resp.DuplicatedFrom != from {
			t.Errorf("duplicated_from = %q, want %q", resp.DuplicatedFrom, from)
		}
		if resp.Combo.Strategy != "round_robin" {
			t.Errorf("copy strategy = %q, want round_robin", resp.Combo.Strategy)
		}
		if !reflect.DeepEqual(resp.Combo.Targets, wantTargets) {
			t.Errorf("copy targets = %+v, want %+v", resp.Combo.Targets, wantTargets)
		}
	}

	// One click semantics: -copy, then -copy-2 for the same source, and
	// duplicating a copy keeps incrementing on the original base (-copy-3,
	// never -copy-copy).
	duplicate(sourceName, sourceName+"-copy")
	duplicate(sourceName, sourceName+"-copy-2")
	duplicate(sourceName+"-copy", sourceName+"-copy-3")

	// Original untouched, copies identical and persisted in the list API.
	combos := listCombos(t, srv)
	for _, name := range []string{sourceName, sourceName + "-copy", sourceName + "-copy-2", sourceName + "-copy-3"} {
		c := findCombo(combos, name)
		if c == nil {
			t.Fatalf("combo %q missing from list", name)
		}
		if c.Strategy != "round_robin" || !reflect.DeepEqual(c.Targets, wantTargets) {
			t.Errorf("combo %q = %+v, want round_robin %+v", name, *c, wantTargets)
		}
	}

	// Persisted in config.yaml backup too, with identical content.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config.yaml: %v", err)
	}
	for _, name := range []string{sourceName + "-copy", sourceName + "-copy-3"} {
		c := findCombo(cfg.Combos, name)
		if c == nil {
			t.Fatalf("combo %q missing from config.yaml", name)
		}
		if !reflect.DeepEqual(c.Targets, wantTargets) {
			t.Errorf("yaml combo %q targets = %+v, want %+v", name, c.Targets, wantTargets)
		}
	}

	// Persisted in SQLite with byte-identical targets_json to the source.
	dbCombos, err := storage.GetDB().GetCombos()
	if err != nil {
		t.Fatalf("GetCombos: %v", err)
	}
	targetsByName := map[string]string{}
	for _, raw := range dbCombos {
		n, _ := raw["name"].(string)
		b, _ := json.Marshal(raw["targets"])
		targetsByName[n] = string(b)
	}
	if targetsByName[sourceName+"-copy"] == "" || targetsByName[sourceName+"-copy"] != targetsByName[sourceName] {
		t.Errorf("db targets_json mismatch: source=%s copy=%s", targetsByName[sourceName], targetsByName[sourceName+"-copy"])
	}

	// Missing source: clean 404, nothing created.
	before := len(listCombos(t, srv))
	w := postDuplicate(srv, "dup-no-such-combo")
	if w.Code != http.StatusNotFound {
		t.Fatalf("duplicate missing combo: got %d, want 404 (%s)", w.Code, w.Body.String())
	}
	if after := len(listCombos(t, srv)); after != before {
		t.Errorf("failed duplicate changed combo count %d -> %d", before, after)
	}
}

func TestDuplicateComboZeroTargetsRejected(t *testing.T) {
	srv, _ := newComboTestServer(t)
	sourceName := "dup-zero-targets"
	cleanupTestCombos(t, sourceName, sourceName+"-copy")
	if err := storage.GetDB().SaveCombo(sourceName, "failover", "[]"); err != nil {
		t.Fatalf("seed zero-target combo: %v", err)
	}
	w := postDuplicate(srv, sourceName)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("duplicate zero-target combo: got %d, want 400 (%s)", w.Code, w.Body.String())
	}
	if c := findCombo(listCombos(t, srv), sourceName+"-copy"); c != nil {
		t.Errorf("zero-target duplicate was created: %+v", *c)
	}
}

func TestDuplicateComboNameExhaustion(t *testing.T) {
	srv, _ := newComboTestServer(t)
	base := "dup-exhaust"
	names := []string{base}
	for i := 1; i <= maxDuplicateComboAttempts; i++ {
		if i == 1 {
			names = append(names, base+"-copy")
		} else {
			names = append(names, fmt.Sprintf("%s-copy-%d", base, i))
		}
	}
	cleanupTestCombos(t, names...)
	targetsJSON := `[{"provider_id":"p1","model":"m1"}]`
	for _, n := range names {
		if err := storage.GetDB().SaveCombo(n, "failover", targetsJSON); err != nil {
			t.Fatalf("seed combo %q: %v", n, err)
		}
	}

	w := postDuplicate(srv, base)
	if w.Code != http.StatusConflict {
		t.Fatalf("exhausted duplicate: got %d, want 409 (%s)", w.Code, w.Body.String())
	}

	// Existing combos untouched: every seeded name still has the same targets.
	combos := listCombos(t, srv)
	for _, n := range names {
		c := findCombo(combos, n)
		if c == nil {
			t.Fatalf("seeded combo %q disappeared after exhausted duplicate", n)
		}
		if len(c.Targets) != 1 || c.Targets[0].Model != "m1" {
			t.Errorf("seeded combo %q changed: %+v", n, *c)
		}
	}
	if extra := findCombo(combos, base+"-copy-"+fmt.Sprint(maxDuplicateComboAttempts+1)); extra != nil {
		t.Errorf("exhausted duplicate created %q: %+v", extra.Name, *extra)
	}
}

func TestDuplicateComboConcurrent(t *testing.T) {
	srv, _ := newComboTestServer(t)
	sourceName := "dup-concurrent"
	names := []string{sourceName}
	const n = 8
	for i := 1; i <= n; i++ {
		if i == 1 {
			names = append(names, sourceName+"-copy")
		} else {
			names = append(names, fmt.Sprintf("%s-copy-%d", sourceName, i))
		}
	}
	cleanupTestCombos(t, names...)

	wantTargets := []config.ComboTarget{{ProviderID: "antigravity", Model: "model-a"}}
	postCombo(t, srv, config.ComboConfig{Name: sourceName, Strategy: "failover", Targets: wantTargets})

	var wg sync.WaitGroup
	results := make(chan string, n)
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := postDuplicate(srv, sourceName)
			if w.Code != http.StatusOK {
				errs <- fmt.Sprintf("%d %s", w.Code, w.Body.String())
				return
			}
			var resp duplicateResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				errs <- err.Error()
				return
			}
			if !reflect.DeepEqual(resp.Combo.Targets, wantTargets) {
				errs <- fmt.Sprintf("targets mismatch for %q: %+v", resp.Combo.Name, resp.Combo.Targets)
				return
			}
			results <- resp.Combo.Name
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for e := range errs {
		t.Errorf("concurrent duplicate failed: %s", e)
	}
	seen := map[string]bool{}
	for name := range results {
		if seen[name] {
			t.Errorf("concurrent duplicates collided on name %q", name)
		}
		seen[name] = true
	}
	for _, name := range names[1:] {
		if !seen[name] {
			t.Errorf("expected duplicate %q among %v", name, seen)
		}
	}
	if len(seen) != n {
		t.Errorf("got %d distinct duplicates, want %d (%v)", len(seen), n, seen)
	}

	combos := listCombos(t, srv)
	for _, name := range names {
		if findCombo(combos, name) == nil {
			t.Errorf("combo %q missing after concurrent duplicates", name)
		}
	}
}
