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

func newAccountActionServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	seed := &config.Config{
		Providers: []config.ProviderConfig{
			{
				ID:      "keyonly",
				Type:    "openai",
				BaseURL: "https://keyonly.example.com/v1",
				APIKey:  "sk-provider-only",
			},
			{
				ID:      "acctprov",
				Type:    "openai",
				BaseURL: "https://acct.example.com/v1",
				Accounts: []config.AccountConfig{
					{ID: "acctprov-acc-1", Pool: "pool1", APIKey: "sk-1", Weight: 1.0},
				},
			},
		},
	}
	if err := seed.Save(cfgPath); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "vault.json"))
	return srv, cfgPath
}

func accountActionRequest(srv *Server, method, path, body string) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body == "" {
		rdr = bytes.NewReader(nil)
	} else {
		rdr = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func decodeJSONError(t *testing.T, w *httptest.ResponseRecorder, wantStatus int, wantSubstr string) {
	t.Helper()
	if w.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body: %s)", w.Code, wantStatus, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("body is not valid JSON: %v (body: %q)", err, w.Body.String())
	}
	if resp["status"] != "error" {
		t.Errorf("status field = %v, want error (body: %s)", resp["status"], w.Body.String())
	}
	msg, _ := resp["error"].(string)
	if wantSubstr != "" && !strings.Contains(msg, wantSubstr) {
		t.Errorf("error = %q, want it to contain %q", msg, wantSubstr)
	}
}

// TestToggleMigratedKeyAccount covers the canonical shape: a provider seeded
// with a provider-level key normalizes to a <id>-primary account, and that
// account toggles like any other.
func TestToggleMigratedKeyAccount(t *testing.T) {
	srv, cfgPath := newAccountActionServer(t)

	for _, wantDisabled := range []bool{true, false} {
		w := accountActionRequest(srv, http.MethodPost, "/api/providers/keyonly/accounts/keyonly-primary/toggle", "")
		if w.Code != http.StatusOK {
			t.Fatalf("toggle failed: %d %s", w.Code, w.Body.String())
		}
		var resp struct {
			Status   string `json:"status"`
			Account  string `json:"account"`
			Disabled bool   `json:"disabled"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("toggle response not JSON: %v (body: %s)", err, w.Body.String())
		}
		if resp.Status != "ok" || resp.Account != "keyonly-primary" || resp.Disabled != wantDisabled {
			t.Fatalf("toggle response = %+v, want status=ok account=keyonly-primary disabled=%v", resp, wantDisabled)
		}

		prov := loadProviderFromPath(t, cfgPath, "keyonly")
		if prov == nil || len(prov.Accounts) != 1 {
			t.Fatalf("keyonly missing or malformed in config: %+v", prov)
		}
		if prov.Accounts[0].Disabled != wantDisabled {
			t.Errorf("persisted disabled = %v, want %v", prov.Accounts[0].Disabled, wantDisabled)
		}
	}
}

func TestToggleUnknownAccountReturnsJSON404(t *testing.T) {
	srv, _ := newAccountActionServer(t)

	w := accountActionRequest(srv, http.MethodPost, "/api/providers/acctprov/accounts/no-such-account/toggle", "")
	decodeJSONError(t, w, http.StatusNotFound, "account not found")

	w = accountActionRequest(srv, http.MethodPost, "/api/providers/no-such-provider/accounts/x/toggle", "")
	decodeJSONError(t, w, http.StatusNotFound, "account not found")
}

func TestToggleRealAccountFlipsDisabled(t *testing.T) {
	srv, cfgPath := newAccountActionServer(t)

	for _, wantDisabled := range []bool{true, false} {
		w := accountActionRequest(srv, http.MethodPost, "/api/providers/acctprov/accounts/acctprov-acc-1/toggle", "")
		if w.Code != http.StatusOK {
			t.Fatalf("toggle failed: %d %s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		var resp struct {
			Status   string `json:"status"`
			Account  string `json:"account"`
			Disabled bool   `json:"disabled"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("toggle response not JSON: %v (body: %s)", err, w.Body.String())
		}
		if resp.Status != "ok" || resp.Account != "acctprov-acc-1" || resp.Disabled != wantDisabled {
			t.Fatalf("toggle response = %+v, want status=ok account=acctprov-acc-1 disabled=%v", resp, wantDisabled)
		}
		prov := loadProviderFromPath(t, cfgPath, "acctprov")
		if prov == nil || len(prov.Accounts) != 1 {
			t.Fatalf("acctprov missing or malformed in config: %+v", prov)
		}
		if prov.Accounts[0].Disabled != wantDisabled {
			t.Errorf("persisted disabled = %v, want %v", prov.Accounts[0].Disabled, wantDisabled)
		}
	}
}

func TestDeleteAccountJSONErrorsAndSuccess(t *testing.T) {
	srv, cfgPath := newAccountActionServer(t)

	// The old synthetic "<id>-key" row no longer exists, so this is simply an
	// unknown account.
	w := accountActionRequest(srv, http.MethodDelete, "/api/providers/keyonly/accounts/keyonly-key", "")
	decodeJSONError(t, w, http.StatusNotFound, "account not found")

	w = accountActionRequest(srv, http.MethodDelete, "/api/providers/acctprov/accounts/missing", "")
	decodeJSONError(t, w, http.StatusNotFound, "account not found")

	w = accountActionRequest(srv, http.MethodDelete, "/api/providers/acctprov/accounts/acctprov-acc-1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("delete response not JSON: %v", err)
	}
	if resp["status"] != "ok" || resp["deleted_account"] != "acctprov-acc-1" {
		t.Errorf("delete response = %+v", resp)
	}
	prov := loadProviderFromPath(t, cfgPath, "acctprov")
	if prov == nil || len(prov.Accounts) != 0 {
		t.Errorf("account not removed from config: %+v", prov)
	}
}

func TestUpdateAccountJSONErrors(t *testing.T) {
	srv, _ := newAccountActionServer(t)

	// Same as above: the synthetic row is gone, so this is an unknown account.
	w := accountActionRequest(srv, http.MethodPut, "/api/providers/keyonly/accounts/keyonly-key", `{"email":"x@example.com"}`)
	decodeJSONError(t, w, http.StatusNotFound, "account not found")

	w = accountActionRequest(srv, http.MethodPut, "/api/providers/acctprov/accounts/missing", `{"email":"x@example.com"}`)
	decodeJSONError(t, w, http.StatusNotFound, "account not found")

	// The migrated primary account is editable like any other.
	w = accountActionRequest(srv, http.MethodPut, "/api/providers/keyonly/accounts/keyonly-primary", `{"email":"x@example.com"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("editing the migrated primary failed: %d %s", w.Code, w.Body.String())
	}
}

func TestTestAccountUnknownProviderReturnsJSON(t *testing.T) {
	srv, _ := newAccountActionServer(t)

	w := accountActionRequest(srv, http.MethodPost, "/api/providers/no-such-provider/accounts/x/test", "")
	decodeJSONError(t, w, http.StatusNotFound, "not found")
}
