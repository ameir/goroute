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
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// newUpdateProviderServer builds a Server whose config path points at a
// freshly written config.yaml containing a single "upd-prov" provider.
func newUpdateProviderServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	seed := &config.Config{
		Providers: []config.ProviderConfig{
			{ID: "upd-prov", Type: "openai", BaseURL: "https://old.example.com/v1", APIKey: "sk-test"},
		},
	}
	if err := seed.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	return srv, cfgPath
}

func putProviderJSON(srv *Server, id string, body interface{}) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/providers/"+id, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func loadProviderFromPath(t *testing.T, cfgPath, id string) *config.ProviderConfig {
	t.Helper()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	for _, p := range cfg.Providers {
		if p.ID == id {
			return &p
		}
	}
	return nil
}

func TestUpdateProviderHandlerFullUpdate(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	w := putProviderJSON(srv, "upd-prov", map[string]string{
		"name":     "My Production Key",
		"base_url": "https://new.example.com/v1",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT provider failed: %d %s", w.Code, w.Body.String())
	}

	var resp struct {
		Status   string `json:"status"`
		Provider string `json:"provider"`
		Name     string `json:"name"`
		BaseURL  string `json:"base_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "ok" || resp.Provider != "upd-prov" {
		t.Errorf("response = %+v, want status=ok provider=upd-prov", resp)
	}
	if resp.Name != "My Production Key" {
		t.Errorf("response name = %q, want %q", resp.Name, "My Production Key")
	}
	if resp.BaseURL != "https://new.example.com/v1" {
		t.Errorf("response base_url = %q", resp.BaseURL)
	}

	// Persisted in the config file.
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil {
		t.Fatal("provider missing from config.yaml after update")
	}
	if prov.Name != "My Production Key" {
		t.Errorf("saved name = %q, want %q", prov.Name, "My Production Key")
	}
	if prov.BaseURL != "https://new.example.com/v1" {
		t.Errorf("saved base_url = %q, want %q", prov.BaseURL, "https://new.example.com/v1")
	}
	if prov.ID != "upd-prov" || prov.APIKey != "sk-test" {
		t.Errorf("update clobbered immutable/other fields: %+v", prov)
	}
}

func TestUpdateProviderHandlerPartialNameOnly(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	// Only name is provided: base_url must remain untouched.
	w := putProviderJSON(srv, "upd-prov", map[string]string{"name": "  Trimmed Name  "})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT provider (name only) failed: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Name != "Trimmed Name" {
		t.Errorf("response name = %q, want trimmed %q", resp.Name, "Trimmed Name")
	}
	if resp.BaseURL != "https://old.example.com/v1" {
		t.Errorf("response base_url = %q, want unchanged %q", resp.BaseURL, "https://old.example.com/v1")
	}

	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil {
		t.Fatal("provider missing from config.yaml")
	}
	if prov.Name != "Trimmed Name" {
		t.Errorf("saved name = %q, want trimmed %q", prov.Name, "Trimmed Name")
	}
	if prov.BaseURL != "https://old.example.com/v1" {
		t.Errorf("saved base_url changed to %q", prov.BaseURL)
	}
}

func TestUpdateProviderHandlerUnknownProvider(t *testing.T) {
	srv, _ := newUpdateProviderServer(t)

	w := putProviderJSON(srv, "no-such-prov", map[string]string{"name": "x"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown provider: got %d, want 404 (body: %s)", w.Code, w.Body.String())
	}
}

func TestUpdateProviderHandlerInvalidBaseURL(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	cases := []struct {
		name string
		url  string
	}{
		{"not a url", "not-a-url"},
		{"wrong scheme", "ftp://example.com/v1"},
		{"ssrf metadata", "http://169.254.169.254/latest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := putProviderJSON(srv, "upd-prov", map[string]string{"base_url": tc.url})
			if w.Code != http.StatusBadRequest {
				t.Fatalf("base_url %q: got %d, want 400 (body: %s)", tc.url, w.Code, w.Body.String())
			}
			var resp map[string]interface{}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if resp["status"] != "error" {
				t.Errorf("error body = %+v, want status=error", resp)
			}
		})
	}
	// Nothing was mutated by the rejected updates.
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil || prov.BaseURL != "https://old.example.com/v1" {
		t.Errorf("config mutated by rejected updates: %+v", prov)
	}
}

func TestUpdateProviderHandlerNameLengthAndClear(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	// Overlong name rejected with 400.
	long := strings.Repeat("a", 101)
	w := putProviderJSON(srv, "upd-prov", map[string]string{"name": long})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("overlong name: got %d, want 400", w.Code)
	}

	// Explicit empty string clears the display name.
	w = putProviderJSON(srv, "upd-prov", map[string]string{"name": "Temp Name"})
	if w.Code != http.StatusOK {
		t.Fatalf("set name failed: %d %s", w.Code, w.Body.String())
	}
	w = putProviderJSON(srv, "upd-prov", map[string]interface{}{"name": ""})
	if w.Code != http.StatusOK {
		t.Fatalf("clear name failed: %d %s", w.Code, w.Body.String())
	}
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil || prov.Name != "" {
		t.Errorf("name not cleared: %+v", prov)
	}
}

func TestUpdateProviderTopologyLabelUsesName(t *testing.T) {
	srv, _ := newUpdateProviderServer(t)

	w := putProviderJSON(srv, "upd-prov", map[string]string{"name": "Shown Label"})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT provider failed: %d %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/topology", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/topology failed: %d %s", rec.Code, rec.Body.String())
	}
	var topo struct {
		Nodes []struct {
			ID      string                 `json:"id"`
			Label   string                 `json:"label"`
			Type    string                 `json:"type"`
			Details map[string]interface{} `json:"details"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &topo); err != nil {
		t.Fatalf("decode topology: %v", err)
	}
	for _, n := range topo.Nodes {
		if n.ID == "upd-prov" && n.Type == "provider" {
			if n.Label != "Shown Label" {
				t.Errorf("topology label = %q, want %q", n.Label, "Shown Label")
			}
			if n.Details["name"] != "Shown Label" {
				t.Errorf("topology details.name = %v, want %q", n.Details["name"], "Shown Label")
			}
			return
		}
	}
	t.Fatal("provider node upd-prov missing from topology")
}

func TestUpdateProviderHandlerEmptyBodyIsNoop(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	w := putProviderJSON(srv, "upd-prov", map[string]string{})
	if w.Code != http.StatusOK {
		t.Fatalf("noop PUT failed: %d %s", w.Code, w.Body.String())
	}
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil || prov.Name != "" || prov.BaseURL != "https://old.example.com/v1" {
		t.Errorf("noop PUT changed config: %+v", prov)
	}
}

func TestUpdateProviderHandlerRejectsControlCharsInName(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	for _, name := range []string{"bad\x00name", "line\nbreak", "tab\there", "del\x7f"} {
		w := putProviderJSON(srv, "upd-prov", map[string]string{"name": name})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("name %q: got %d, want 400 (body: %s)", name, w.Code, w.Body.String())
		}
	}
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil || prov.Name != "" {
		t.Errorf("config mutated by rejected names: %+v", prov)
	}
}

func TestUpdateProviderHandlerMultibyteNameLengthBoundary(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	// 101 CJK runes (>100 bytes too) rejected.
	over := strings.Repeat("名", 101)
	if w := putProviderJSON(srv, "upd-prov", map[string]string{"name": over}); w.Code != http.StatusBadRequest {
		t.Fatalf("101 runes: got %d, want 400 (body: %s)", w.Code, w.Body.String())
	}
	// Exactly 100 CJK runes accepted (303 bytes, rune-counted not byte-counted).
	exact := strings.Repeat("名", 100)
	if w := putProviderJSON(srv, "upd-prov", map[string]string{"name": exact}); w.Code != http.StatusOK {
		t.Fatalf("100 runes: got %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil || prov.Name != exact {
		t.Errorf("saved name len(runes)=%d, want 100", len([]rune(prov.Name)))
	}
}

func TestUpdateProviderTopologyLabelFallsBackAfterClear(t *testing.T) {
	srv, _ := newUpdateProviderServer(t)

	if w := putProviderJSON(srv, "upd-prov", map[string]string{"name": "Temp"}); w.Code != http.StatusOK {
		t.Fatalf("set name failed: %d %s", w.Code, w.Body.String())
	}
	if w := putProviderJSON(srv, "upd-prov", map[string]string{"name": ""}); w.Code != http.StatusOK {
		t.Fatalf("clear name failed: %d %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/topology", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/topology failed: %d %s", rec.Code, rec.Body.String())
	}
	var topo struct {
		Nodes []struct {
			ID      string                 `json:"id"`
			Label   string                 `json:"label"`
			Type    string                 `json:"type"`
			Details map[string]interface{} `json:"details"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &topo); err != nil {
		t.Fatalf("decode topology: %v", err)
	}
	for _, n := range topo.Nodes {
		if n.ID == "upd-prov" && n.Type == "provider" {
			if n.Label != "upd-prov" {
				t.Errorf("topology label after clear = %q, want fallback %q", n.Label, "upd-prov")
			}
			if n.Details["name"] != "" {
				t.Errorf("topology details.name after clear = %v, want empty", n.Details["name"])
			}
			return
		}
	}
	t.Fatal("provider node upd-prov missing from topology")
}

func TestUpdateProviderHandlerUserinfoSSRFHost(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	// Metadata host in userinfo position with a public host: allowed, because
	// ValidateBaseURL inspects u.Hostname() (evil.com), not the userinfo.
	allowed := "http://169.254.169.254@evil.com/"
	if w := putProviderJSON(srv, "upd-prov", map[string]string{"base_url": allowed}); w.Code != http.StatusOK {
		t.Fatalf("userinfo-metadata + public host: got %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	// Metadata host with userinfo: blocked, since Hostname() is 169.254.169.254.
	blocked := "http://user:pass@169.254.169.254/"
	if w := putProviderJSON(srv, "upd-prov", map[string]string{"base_url": blocked}); w.Code != http.StatusBadRequest {
		t.Fatalf("userinfo + metadata host: got %d, want 400 (body: %s)", w.Code, w.Body.String())
	}
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil || prov.BaseURL != allowed {
		t.Errorf("saved base_url = %+v, want %q (blocked URL must not overwrite)", prov, allowed)
	}
}

func TestAddProviderHandlerRejectsInvalidBaseURL(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	cases := []string{
		"not-a-url",
		"ftp://example.com/v1",
		"http://169.254.169.254/latest",
		"http://user:pass@169.254.169.254/",
		"   ",
	}
	for _, raw := range cases {
		body, _ := json.Marshal(map[string]string{
			"id": "new-prov", "type": "openai", "base_url": raw, "api_key": "sk-x",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/providers/add", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("base_url %q: got %d, want 400 (body: %s)", raw, w.Code, w.Body.String())
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	for _, p := range cfg.Providers {
		if p.ID == "new-prov" {
			t.Fatalf("rejected add mutated config: %+v", p)
		}
	}
}
