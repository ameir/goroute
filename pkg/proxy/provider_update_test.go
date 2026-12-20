package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

func TestUpdateProviderHandlerBaseURL(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	w := putProviderJSON(srv, "upd-prov", map[string]string{
		"base_url": "  https://new.example.com/v1  ",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT provider failed: %d %s", w.Code, w.Body.String())
	}

	var resp struct {
		Status   string `json:"status"`
		Provider string `json:"provider"`
		BaseURL  string `json:"base_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "ok" || resp.Provider != "upd-prov" {
		t.Errorf("response = %+v, want status=ok provider=upd-prov", resp)
	}
	if resp.BaseURL != "https://new.example.com/v1" {
		t.Errorf("response base_url = %q", resp.BaseURL)
	}

	// Persisted in the config file.
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil {
		t.Fatal("provider missing from config.yaml after update")
	}
	if prov.BaseURL != "https://new.example.com/v1" {
		t.Errorf("saved base_url = %q, want %q", prov.BaseURL, "https://new.example.com/v1")
	}
	if prov.ID != "upd-prov" {
		t.Errorf("update clobbered immutable fields: %+v", prov)
	}
	// seed.Save normalized the provider-level key onto upd-prov-primary, and
	// the update preserved that canonical shape.
	if prov.APIKey != "" {
		t.Errorf("saved provider-level api_key = %q, want empty", prov.APIKey)
	}
	if len(prov.Accounts) != 1 || prov.Accounts[0].ID != "upd-prov-primary" || prov.Accounts[0].APIKey != "sk-test" {
		t.Errorf("expected sk-test on the upd-prov-primary account, got %+v", prov.Accounts)
	}

	// The response must not carry a retired display-name field.
	var rawResp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &rawResp); err != nil {
		t.Fatalf("decode raw response: %v", err)
	}
	if _, ok := rawResp["name"]; ok {
		t.Errorf("update response unexpectedly includes name: %s", w.Body.String())
	}
}

func TestUpdateProviderHandlerUnknownProvider(t *testing.T) {
	srv, _ := newUpdateProviderServer(t)

	w := putProviderJSON(srv, "no-such-prov", map[string]string{"base_url": "https://new.example.com/v1"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown provider: got %d, want 404 (body: %s)", w.Code, w.Body.String())
	}
}

func TestUpdateProviderHandlerRejectsMissingOrEmptyBaseURL(t *testing.T) {
	srv, cfgPath := newUpdateProviderServer(t)

	for _, body := range []map[string]interface{}{
		{},
		{"base_url": ""},
		{"base_url": "   "},
	} {
		w := putProviderJSON(srv, "upd-prov", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body %v: got %d, want 400 (body: %s)", body, w.Code, w.Body.String())
		}
		var resp map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode error body: %v", err)
		}
		if resp["status"] != "error" {
			t.Errorf("error body = %+v, want status=error", resp)
		}
	}
	prov := loadProviderFromPath(t, cfgPath, "upd-prov")
	if prov == nil || prov.BaseURL != "https://old.example.com/v1" {
		t.Errorf("config mutated by rejected updates: %+v", prov)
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

func TestTopologyLabelUsesProviderID(t *testing.T) {
	srv, _ := newUpdateProviderServer(t)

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
				t.Errorf("topology label = %q, want provider id %q", n.Label, "upd-prov")
			}
			if _, ok := n.Details["name"]; ok {
				t.Errorf("topology details unexpectedly includes name: %v", n.Details)
			}
			return
		}
	}
	t.Fatal("provider node upd-prov missing from topology")
}

func TestAPIStatusProvidersOmitName(t *testing.T) {
	srv, _ := newUpdateProviderServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/status failed: %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Providers []map[string]interface{} `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(payload.Providers) != 1 || payload.Providers[0]["id"] != "upd-prov" {
		t.Fatalf("unexpected providers payload: %s", rec.Body.String())
	}
	if _, ok := payload.Providers[0]["name"]; ok {
		t.Errorf("status providers[].name should be removed: %s", rec.Body.String())
	}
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
