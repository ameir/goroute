package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
)

func newCloneProviderServer(t *testing.T, providers_cfg ...config.ProviderConfig) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	seed := &config.Config{Providers: providers_cfg}
	if err := seed.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	return srv, cfgPath
}

func postCloneProvider(srv *Server, id string, body interface{}) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body == nil {
		rdr = bytes.NewReader(nil)
	} else {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/providers/"+id+"/clone", rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func modelsUpstream(t *testing.T, models ...string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		var data []providers.ModelInfo
		for _, m := range models {
			data = append(data, providers.ModelInfo{ID: m, Object: "model"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": data})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func cleanupClonedProviderArtifacts(t *testing.T, providerID string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = storage.GetRadarStore().PruneModels(providerID, nil)
	})
}

type cloneResponse struct {
	Status      string `json:"status"`
	Provider    string `json:"provider"`
	ClonedFrom  string `json:"cloned_from"`
	Name        string `json:"name"`
	SyncedCount int    `json:"synced_count"`
	AddedCount  int    `json:"added_count"`
	PrunedCount int    `json:"pruned_count"`
	SyncError   string `json:"sync_error"`
	Message     string `json:"message"`
	Note        string `json:"note"`
	Error       string `json:"error"`
}

func decodeCloneResponse(t *testing.T, w *httptest.ResponseRecorder) cloneResponse {
	t.Helper()
	var resp cloneResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode clone response: %v (body: %s)", err, w.Body.String())
	}
	return resp
}

func TestCloneProviderCopiesFieldsAccountsAndHeaders(t *testing.T) {
	up := modelsUpstream(t, "gpt-4o", "gpt-4o-mini")
	t.Cleanup(func() {
		_, _ = storage.GetRadarStore().PruneModels("src-copy", nil)
	})
	src := config.ProviderConfig{
		ID:           "src",
		Name:         "Source Provider",
		Type:         "openai",
		BaseURL:      up.URL,
		APIKey:       "sk-provider-key",
		RefreshToken: "rt-src",
		ProfileARN:   "arn:aws:codewhisperer:us-east-1:123:profile/X",
		Strategy:     "round_robin",
		Headers:      map[string]string{"X-Test": "one", "X-Other": "two"},
		Accounts: []config.AccountConfig{
			{ID: "src-acc-a", APIKey: "sk-a", Pool: "pool1", Weight: 2.5, Disabled: true, Email: "a@example.com"},
			{ID: "src-acc-b", APIKey: "sk-b", Pool: "pool2", Weight: 1.0},
		},
	}
	srv, cfgPath := newCloneProviderServer(t, src)

	w := postCloneProvider(srv, "src", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("clone failed: %d %s", w.Code, w.Body.String())
	}
	resp := decodeCloneResponse(t, w)
	if resp.Status != "ok" || resp.Provider != "src-copy" || resp.ClonedFrom != "src" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Name != "Source Provider (copy)" {
		t.Errorf("clone name = %q, want %q", resp.Name, "Source Provider (copy)")
	}
	if resp.Message == "" || resp.Note == "" {
		t.Errorf("expected message and standalone note in response: %+v", resp)
	}
	if resp.SyncError != "" {
		t.Errorf("unexpected sync_error: %s", resp.SyncError)
	}
	if resp.AddedCount != 2 || resp.SyncedCount < 2 || resp.PrunedCount != 0 {
		t.Errorf("sync counts = saved:%d added:%d pruned:%d, want saved>=2 added=2 pruned=0", resp.SyncedCount, resp.AddedCount, resp.PrunedCount)
	}

	clone := loadProviderFromPath(t, cfgPath, "src-copy")
	if clone == nil {
		t.Fatal("clone missing from config.yaml")
	}
	if clone.Name != "Source Provider (copy)" || clone.Type != src.Type || clone.BaseURL != src.BaseURL ||
		clone.APIKey != src.APIKey || clone.RefreshToken != src.RefreshToken || clone.ProfileARN != src.ProfileARN ||
		clone.Strategy != src.Strategy {
		t.Errorf("clone fields not copied: %+v", clone)
	}
	if len(clone.Headers) != 2 || clone.Headers["X-Test"] != "one" || clone.Headers["X-Other"] != "two" {
		t.Errorf("clone headers = %v, want deep copy of source", clone.Headers)
	}
	if len(clone.Accounts) != 2 {
		t.Fatalf("clone accounts len = %d, want 2", len(clone.Accounts))
	}
	if clone.Accounts[0].ID != "src-copy-acc-1" || clone.Accounts[1].ID != "src-copy-acc-2" {
		t.Errorf("clone account ids = %q,%q, want src-copy-acc-1,src-copy-acc-2", clone.Accounts[0].ID, clone.Accounts[1].ID)
	}
	if clone.Accounts[0].ID == src.Accounts[0].ID || clone.Accounts[1].ID == src.Accounts[1].ID {
		t.Errorf("clone account ids collide with source: %+v", clone.Accounts)
	}
	if clone.Accounts[0].APIKey != "sk-a" || clone.Accounts[0].Pool != "pool1" || clone.Accounts[0].Weight != 2.5 ||
		!clone.Accounts[0].Disabled || clone.Accounts[0].Email != "a@example.com" {
		t.Errorf("clone account[0] did not mirror source: %+v", clone.Accounts[0])
	}
	// Source untouched.
	orig := loadProviderFromPath(t, cfgPath, "src")
	if orig == nil || len(orig.Accounts) != 2 || orig.Accounts[0].ID != "src-acc-a" {
		t.Errorf("source provider mutated: %+v", orig)
	}
}

func TestCloneProviderDefaultIDDerivation(t *testing.T) {
	up := modelsUpstream(t, "m1")
	src := config.ProviderConfig{ID: "derive", Type: "openai", BaseURL: up.URL, APIKey: "k"}
	srv, cfgPath := newCloneProviderServer(t, src)
	for _, id := range []string{"derive-copy", "derive-copy-2", "derive-copy-3"} {
		t.Cleanup(func() { cleanupClonedProviderArtifacts(t, id) })
	}

	w := postCloneProvider(srv, "derive", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("first clone failed: %d %s", w.Code, w.Body.String())
	}
	if r := decodeCloneResponse(t, w); r.Provider != "derive-copy" {
		t.Fatalf("first clone id = %q, want derive-copy", r.Provider)
	}
	w = postCloneProvider(srv, "derive", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("second clone failed: %d %s", w.Code, w.Body.String())
	}
	if r := decodeCloneResponse(t, w); r.Provider != "derive-copy-2" {
		t.Fatalf("second clone id = %q, want derive-copy-2", r.Provider)
	}
	// Cloning a copy increments on the original base.
	w = postCloneProvider(srv, "derive-copy", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("clone of copy failed: %d %s", w.Code, w.Body.String())
	}
	if r := decodeCloneResponse(t, w); r.Provider != "derive-copy-3" {
		t.Fatalf("clone of copy id = %q, want derive-copy-3", r.Provider)
	}
	for _, id := range []string{"derive-copy", "derive-copy-2", "derive-copy-3"} {
		if loadProviderFromPath(t, cfgPath, id) == nil {
			t.Errorf("expected provider %s in config.yaml", id)
		}
	}
}

func TestCloneProviderExplicitIDAndName(t *testing.T) {
	up := modelsUpstream(t, "m1")
	src := config.ProviderConfig{ID: "explicit-src", Name: "Old", Type: "openai", BaseURL: up.URL, APIKey: "k"}
	srv, cfgPath := newCloneProviderServer(t, src)
	t.Cleanup(func() { cleanupClonedProviderArtifacts(t, "my-clone") })

	w := postCloneProvider(srv, "explicit-src", map[string]string{"new_id": "  my-clone  ", "name": "  Custom Name  "})
	if w.Code != http.StatusOK {
		t.Fatalf("explicit clone failed: %d %s", w.Code, w.Body.String())
	}
	resp := decodeCloneResponse(t, w)
	if resp.Provider != "my-clone" || resp.ClonedFrom != "explicit-src" || resp.Name != "Custom Name" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	clone := loadProviderFromPath(t, cfgPath, "my-clone")
	if clone == nil || clone.Name != "Custom Name" {
		t.Fatalf("explicit clone not saved with trimmed name: %+v", clone)
	}

	// Source without a display name gets an empty clone name by default.
	up2 := modelsUpstream(t, "m1")
	unnamed := config.ProviderConfig{ID: "unnamed-src", Type: "openai", BaseURL: up2.URL, APIKey: "k"}
	srv2, cfgPath2 := newCloneProviderServer(t, unnamed)
	t.Cleanup(func() { cleanupClonedProviderArtifacts(t, "unnamed-src-copy") })
	w = postCloneProvider(srv2, "unnamed-src", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("unnamed clone failed: %d %s", w.Code, w.Body.String())
	}
	if r := decodeCloneResponse(t, w); r.Name != "" {
		t.Errorf("unnamed clone default name = %q, want empty", r.Name)
	}
	if clone := loadProviderFromPath(t, cfgPath2, "unnamed-src-copy"); clone == nil {
		t.Fatal("unnamed clone missing from config")
	}
}

func TestCloneProviderErrors(t *testing.T) {
	src := config.ProviderConfig{ID: "err-src", Type: "openai", BaseURL: "http://127.0.0.1:1/v1", APIKey: "k"}
	srv, cfgPath := newCloneProviderServer(t, src)

	// Unknown source -> 404.
	w := postCloneProvider(srv, "does-not-exist", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown source: got %d, want 404 (body: %s)", w.Code, w.Body.String())
	}

	// Duplicate explicit new_id -> 400 and nothing created.
	w = postCloneProvider(srv, "err-src", map[string]string{"new_id": "err-src"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("duplicate new_id: got %d, want 400 (body: %s)", w.Code, w.Body.String())
	}
	if strings.TrimSpace(decodeCloneResponse(t, w).Error) == "" {
		t.Errorf("expected error message in duplicate new_id body: %s", w.Body.String())
	}

	// Empty/invalid explicit new_id -> 400.
	cases := []string{"", "   ", "bad/id", "bad id", "bad\x00id", "..", strings.Repeat("a", 101)}
	for _, raw := range cases {
		body, _ := json.Marshal(map[string]string{"new_id": raw})
		req := httptest.NewRequest(http.MethodPost, "/api/providers/err-src/clone", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("new_id %q: got %d, want 400 (body: %s)", raw, rec.Code, rec.Body.String())
		}
	}

	// Invalid name -> 400.
	w = postCloneProvider(srv, "err-src", map[string]string{"new_id": "err-copy", "name": "bad\nname"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("control-char name: got %d, want 400 (body: %s)", w.Code, w.Body.String())
	}
	w = postCloneProvider(srv, "err-src", map[string]string{"new_id": "err-copy", "name": strings.Repeat("n", 101)})
	if w.Code != http.StatusBadRequest {
		t.Errorf("overlong name: got %d, want 400 (body: %s)", w.Code, w.Body.String())
	}

	// Invalid JSON -> 400.
	req := httptest.NewRequest(http.MethodPost, "/api/providers/err-src/clone", strings.NewReader("{bad"))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid JSON: got %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}

	// No clone was persisted by any rejected request.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].ID != "err-src" {
		t.Errorf("rejected clones mutated config: %+v", cfg.Providers)
	}
}

func TestCloneProviderSyncFailureStillSucceeds(t *testing.T) {
	// A closed server guarantees an immediate connection-refused Models() error.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()

	src := config.ProviderConfig{ID: "offline", Type: "openai", BaseURL: closedURL, APIKey: "k"}
	srv, cfgPath := newCloneProviderServer(t, src)

	w := postCloneProvider(srv, "offline", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("clone with unreachable upstream: got %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	resp := decodeCloneResponse(t, w)
	if resp.Status != "ok" || resp.Provider != "offline-copy" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.SyncError == "" {
		t.Errorf("expected sync_error for unreachable upstream, got none: %s", w.Body.String())
	}
	if clone := loadProviderFromPath(t, cfgPath, "offline-copy"); clone == nil {
		t.Fatal("clone missing despite sync failure")
	}
}

func TestCloneProviderRouteNonVacuity(t *testing.T) {
	src := config.ProviderConfig{ID: "nv-src", Type: "openai", BaseURL: "http://127.0.0.1:1/v1", APIKey: "k"}
	srv, cfgPath := newCloneProviderServer(t, src)

	// POST on an unknown source proves the handler is reachable: the error is
	// the handler's JSON 404, not the router/wildcard's plain-text 404 that an
	// absent route would produce.
	w := postCloneProvider(srv, "nv-missing", nil)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "provider not found") {
		t.Fatalf("POST clone on unknown source: got %d %s, want handler 404 'provider not found'", w.Code, w.Body.String())
	}

	// The clone route is POST-only: HEAD is absent (404), matching a route
	// that was never registered, and it must not create anything.
	req := httptest.NewRequest(http.MethodHead, "/api/providers/nv-src/clone", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("HEAD clone route: got %d, want 404 (route absent on HEAD)", rec.Code)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(cfg.Providers) != 1 {
		t.Errorf("HEAD/unknown-source clone created providers: %+v", cfg.Providers)
	}
}
