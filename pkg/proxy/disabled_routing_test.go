package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/pool"
	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

func newReloadTestServer(t *testing.T, providers ...config.ProviderConfig) (*Server, *router.Router) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := config.DefaultConfig()
	cfg.Providers = providers
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("save config: %v", err)
	}
	r := router.NewRouter()
	srv := &Server{router: r}
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	if err := srv.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return srv, r
}

// A disabled account's key must never be appended to the openai provider's
// rotation candidates, while the account stays registered in the pool as
// disabled for topology/quota visibility.
func TestReloadSkipsDisabledAccountKeyFromRotation(t *testing.T) {
	var mu sync.Mutex
	var seenKeys []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/completions" {
			mu.Lock()
			seenKeys = append(seenKeys, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	const provID = "partial-disabled-rotation"
	_, r := newReloadTestServer(t, config.ProviderConfig{
		ID:      provID,
		Type:    "openai",
		BaseURL: upstream.URL,
		Accounts: []config.AccountConfig{
			{ID: provID + "-disabled", Pool: "pool1", APIKey: "sk-disabled", Weight: 1.0, Disabled: true},
			{ID: provID + "-enabled", Pool: "pool1", APIKey: "sk-enabled", Weight: 1.0},
		},
	})

	prov, ok := r.GetProvider(provID)
	if !ok {
		t.Fatal("Reload did not register the provider with one enabled account")
	}
	// Make several calls; the round-robin fallback used to pick every apiKeys
	// entry, including the disabled one.
	for i := 0; i < 4; i++ {
		body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
			Model:    "gpt-4o",
			Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		})
		if err != nil {
			t.Fatalf("call %d error: %v", i, err)
		}
		body.Close()
		if status != http.StatusOK {
			t.Fatalf("call %d status = %d, want 200", i, status)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenKeys) != 4 {
		t.Fatalf("upstream saw %d calls, want 4", len(seenKeys))
	}
	for _, auth := range seenKeys {
		if auth != "Bearer sk-enabled" {
			t.Errorf("upstream received Authorization %q, want only enabled key", auth)
		}
	}

	// The disabled account remains registered in the pool with disabled status.
	var foundDisabled, foundEnabled bool
	for _, u := range pool.GlobalPool.ListAllPools()["pool1"] {
		if u.ProviderID != provID {
			continue
		}
		switch u.AccountID {
		case provID + "-disabled":
			foundDisabled = true
			if u.Status != "disabled" {
				t.Errorf("disabled account pool status = %q, want disabled", u.Status)
			}
		case provID + "-enabled":
			foundEnabled = true
			if u.Status != "active" {
				t.Errorf("enabled account pool status = %q, want active", u.Status)
			}
		}
	}
	if !foundDisabled || !foundEnabled {
		t.Errorf("pool1 missing accounts: disabled=%v enabled=%v", foundDisabled, foundEnabled)
	}
}

func TestReloadSkipsProviderDisabledInConfig(t *testing.T) {
	const provID = "provider-level-disabled"
	_, r := newReloadTestServer(t, config.ProviderConfig{
		ID:       provID,
		Type:     "openai",
		BaseURL:  "http://127.0.0.1:1/v1",
		Disabled: true,
		Accounts: []config.AccountConfig{
			{ID: provID + "-primary", Pool: "pool1", APIKey: "sk-off", Weight: 1.0},
		},
	})
	if _, ok := r.GetProvider(provID); ok {
		t.Fatalf("disabled provider %s was registered in the router", provID)
	}
}

func TestReloadSkipsProviderWithAllAccountsDisabled(t *testing.T) {
	const provID = "all-accounts-disabled"
	_, r := newReloadTestServer(t, config.ProviderConfig{
		ID:      provID,
		Type:    "openai",
		BaseURL: "http://127.0.0.1:1/v1",
		Accounts: []config.AccountConfig{
			{ID: provID + "-a", Pool: "pool1", APIKey: "sk-a", Weight: 1.0, Disabled: true},
			{ID: provID + "-b", Pool: "pool1", APIKey: "sk-b", Weight: 1.0, Disabled: true},
		},
	})
	if _, ok := r.GetProvider(provID); ok {
		t.Fatalf("provider with all accounts disabled %s was registered in the router", provID)
	}
}

// Combo whose first target is a disabled provider (skipped at reload) must
// fall straight to the next target without calling any upstream.
func TestComboSkipsProviderDisabledAtReload(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer upstream.Close()

	const disabledID = "combo-disabled-provider"
	const enabledID = "combo-enabled-provider"
	_, r := newReloadTestServer(t,
		config.ProviderConfig{
			ID:       disabledID,
			Type:     "openai",
			BaseURL:  upstream.URL,
			Disabled: true,
			Accounts: []config.AccountConfig{{ID: disabledID + "-primary", Pool: "pool1", APIKey: "sk-off", Weight: 1.0}},
		},
		config.ProviderConfig{
			ID:      enabledID,
			Type:    "openai",
			BaseURL: upstream.URL,
			Accounts: []config.AccountConfig{
				{ID: enabledID + "-primary", Pool: "pool1", APIKey: "sk-on", Weight: 1.0},
			},
		},
	)
	r.RegisterCombo("disabled-first-combo", "failover", []router.Target{
		{ProviderID: disabledID, Model: "gpt-4o"},
		{ProviderID: enabledID, Model: "gpt-4o"},
	})

	body, _, status, err := r.Execute(context.Background(), &providers.ChatRequest{
		Model:    "disabled-first-combo",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("combo Execute error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK {
		t.Fatalf("combo status = %d, want 200", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("upstream calls = %d, want 1 (only the enabled target)", calls)
	}
	if len(auths) != 1 || auths[0] != "Bearer sk-on" {
		t.Fatalf("upstream request auths = %v, want only the enabled target's Bearer sk-on", auths)
	}
}

func TestUpdateProviderHandlerSetsDisabled(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	seed := &config.Config{
		Providers: []config.ProviderConfig{
			{ID: "toggle-prov", Type: "openai", BaseURL: "https://toggle.example.com/v1", APIKey: "sk-toggle"},
		},
	}
	if err := seed.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	r := router.NewRouter()
	srv := NewServer(r, quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	if err := srv.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if _, ok := r.GetProvider("toggle-prov"); !ok {
		t.Fatal("precondition: toggle-prov should be registered")
	}

	for _, want := range []bool{true, false} {
		w := putProviderJSON(srv, "toggle-prov", map[string]interface{}{"disabled": want})
		if w.Code != http.StatusOK {
			t.Fatalf("PUT disabled=%v: got %d %s", want, w.Code, w.Body.String())
		}
		var resp struct {
			Status   string `json:"status"`
			Provider string `json:"provider"`
			BaseURL  string `json:"base_url"`
			Disabled bool   `json:"disabled"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v (body: %s)", err, w.Body.String())
		}
		if resp.Status != "ok" || resp.Provider != "toggle-prov" || resp.Disabled != want {
			t.Fatalf("response = %+v, want status=ok provider=toggle-prov disabled=%v", resp, want)
		}
		if resp.BaseURL != "https://toggle.example.com/v1" {
			t.Errorf("disabled toggle clobbered base_url: %q", resp.BaseURL)
		}
		prov := loadProviderFromPath(t, cfgPath, "toggle-prov")
		if prov == nil || prov.Disabled != want {
			t.Fatalf("persisted provider = %+v, want disabled=%v", prov, want)
		}
		_, registered := r.GetProvider("toggle-prov")
		if want && registered {
			t.Errorf("disabled provider still registered after toggle")
		}
		if !want && !registered {
			t.Errorf("re-enabled provider not registered after toggle")
		}
	}
}

func TestTopologyIncludesProviderDisabledState(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	seed := &config.Config{
		Providers: []config.ProviderConfig{
			{ID: "topo-disabled", Type: "openai", BaseURL: "https://a.example.com/v1", APIKey: "sk-a", Disabled: true},
			{ID: "topo-enabled", Type: "openai", BaseURL: "https://b.example.com/v1", APIKey: "sk-b"},
		},
	}
	if err := seed.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))

	req := httptest.NewRequest(http.MethodGet, "/api/topology", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/topology = %d %s", rec.Code, rec.Body.String())
	}
	var topo struct {
		Nodes []struct {
			ID      string                 `json:"id"`
			Type    string                 `json:"type"`
			Status  string                 `json:"status"`
			Details map[string]interface{} `json:"details"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &topo); err != nil {
		t.Fatalf("decode topology: %v", err)
	}
	seen := 0
	for _, n := range topo.Nodes {
		if n.Type != "provider" {
			continue
		}
		switch n.ID {
		case "topo-disabled":
			seen++
			if n.Status != "disabled" {
				t.Errorf("topo-disabled status = %q, want disabled", n.Status)
			}
			if d, ok := n.Details["disabled"].(bool); !ok || !d {
				t.Errorf("topo-disabled details.disabled = %v, want true", n.Details["disabled"])
			}
		case "topo-enabled":
			seen++
			if n.Status != "active" {
				t.Errorf("topo-enabled status = %q, want active", n.Status)
			}
			if d, ok := n.Details["disabled"].(bool); !ok || d {
				t.Errorf("topo-enabled details.disabled = %v, want false", n.Details["disabled"])
			}
		}
	}
	if seen != 2 {
		t.Fatalf("topology provider nodes seen = %d, want 2", seen)
	}
}

// A disabled account's key must not even be present in the rotation slice:
// with the only configured API key on a disabled account, the provider must
// dial with no Authorization header instead of falling back to the disabled key.
func TestReloadExcludesDisabledKeyEvenWhenOnlyKeyConfigured(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer upstream.Close()

	const provID = "disabled-only-key"
	_, r := newReloadTestServer(t, config.ProviderConfig{
		ID:      provID,
		Type:    "openai",
		BaseURL: upstream.URL,
		Accounts: []config.AccountConfig{
			{ID: provID + "-disabled", Pool: "pool1", APIKey: "sk-disabled-only", Weight: 1.0, Disabled: true},
			{ID: provID + "-keyless-enabled", Pool: "pool1", Weight: 1.0},
		},
	})
	prov, ok := r.GetProvider(provID)
	if !ok {
		t.Fatal("Reload did not register the provider with its enabled account")
	}
	body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "gpt-4o",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion error: %v", err)
	}
	body.Close()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auths) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(auths))
	}
	if auths[0] != "" {
		t.Fatalf("Authorization = %q, want empty (disabled account key must not be used)", auths[0])
	}
}
