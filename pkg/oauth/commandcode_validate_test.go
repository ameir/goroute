package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCommandCodeValidateChatOK: a 2xx on the documented chat endpoint passes.
func TestCommandCodeValidateChatOK(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := CommandCodeValidate(context.Background(), srv.URL, "cc_key", nil); err != nil {
		t.Fatalf("expected valid, got %v", err)
	}
	if gotPath != "/provider/v1/chat/completions" {
		t.Errorf("probed %q, want the chat endpoint", gotPath)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") {
		t.Errorf("missing bearer auth: %q", gotAuth)
	}
}

// TestCommandCodeValidateChat401: a 401 on chat is an invalid key.
func TestCommandCodeValidateChat401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	if err := CommandCodeValidate(context.Background(), srv.URL, "bad", nil); err == nil {
		t.Fatal("expected invalid key error")
	}
}

// TestCommandCodeValidateAlphaFallback: a 403 on chat (Go plan) falls back to
// /alpha/generate with CLI headers + session id; 200 there passes.
func TestCommandCodeValidateAlphaFallback(t *testing.T) {
	var alphaPath string
	var alphaHeaders http.Header
	var alphaBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/provider/v1/chat/completions":
			w.WriteHeader(http.StatusForbidden) // Go plan: no provider API access
		case "/alpha/generate":
			alphaPath = r.URL.Path
			alphaHeaders = r.Header.Clone()
			json.NewDecoder(r.Body).Decode(&alphaBody)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := CommandCodeValidate(context.Background(), srv.URL, "cc_key", nil); err != nil {
		t.Fatalf("expected valid via alpha fallback, got %v", err)
	}
	if alphaPath != "/alpha/generate" {
		t.Errorf("did not fall back to /alpha/generate")
	}
	alphaAuth := alphaHeaders.Get("Authorization")
	alphaVer := alphaHeaders.Get("x-command-code-version")
	if alphaVer == "" || !strings.HasPrefix(alphaAuth, "Bearer ") {
		t.Errorf("missing CLI headers: auth=%q ver=%q", alphaAuth, alphaVer)
	}
	// CLI 1.100.0 fingerprint: x-session-id (the CLI's literal SESSION_ID
	// constant) is present and matches the envelope threadId.
	// CommandCode-Session-Id is absent: the official CLI never sends it
	// (zero matches in its cli.mjs).
	ocSid := alphaHeaders.Get("x-session-id")
	if ocSid == "" {
		t.Errorf("alpha x-session-id must be present")
	}
	if v := alphaHeaders.Get("CommandCode-Session-Id"); v != "" {
		t.Errorf("alpha CommandCode-Session-Id=%q, want absent (official CLI never sends it)", v)
	}
	if alphaVer != CommandCodeVersion {
		t.Errorf("alpha x-command-code-version=%q, want %q", alphaVer, CommandCodeVersion)
	}
	if v := alphaHeaders.Get("User-Agent"); v != "cli" {
		t.Errorf("alpha User-Agent=%q, want %q", v, "cli")
	}
	// Pin the rest of the CLI header set here too, so drift between this
	// helper and openai.ccCLIHeaders is caught (both should emit the same
	// CLI 1.100.0 fingerprint on the alpha/probe paths).
	if v := alphaHeaders.Get("x-cli-environment"); v != "production" {
		t.Errorf("alpha x-cli-environment=%q, want %q", v, "production")
	}
	if v := alphaHeaders.Get("x-cli-surface"); v != "cli" {
		t.Errorf("alpha x-cli-surface=%q, want %q", v, "cli")
	}
	if v := alphaHeaders.Get("x-project-slug"); v != "pi-cc" {
		t.Errorf("alpha x-project-slug=%q, want %q", v, "pi-cc")
	}
	if v := alphaHeaders.Get("x-taste-learning"); v != "false" {
		t.Errorf("alpha x-taste-learning=%q, want %q", v, "false")
	}
	if v := alphaHeaders.Get("x-co-flag"); v != "" {
		t.Errorf("alpha x-co-flag=%q, want absent", v)
	}
	if v := alphaHeaders.Get("x-cli-surface-version"); v != "" {
		t.Errorf("alpha x-cli-surface-version=%q, want absent for surface cli", v)
	}
	if tid, _ := alphaBody["threadId"].(string); tid != ocSid {
		t.Errorf("envelope threadId %q != x-session-id %q", tid, ocSid)
	}
}

// TestCommandCodeValidateAlpha429Valid: 429 on the alpha fallback means the key
// is authentic (rate limited), so validation passes.
func TestCommandCodeValidateAlpha429Valid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/alpha/generate" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	if err := CommandCodeValidate(context.Background(), srv.URL, "cc_key", nil); err != nil {
		t.Fatalf("expected 429 on alpha to be treated as valid, got %v", err)
	}
}

// TestCommandCodeValidateAlpha401: 401 on the alpha fallback is an invalid key.
func TestCommandCodeValidateAlpha401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/alpha/generate" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	if err := CommandCodeValidate(context.Background(), srv.URL, "bad", nil); err == nil {
		t.Fatal("expected invalid key error from alpha 401")
	}
}

// TestCommandCodeProviderHeadersVersion: the documented provider API path
// stamps the same CLI version as the alpha/probe paths (single source of
// truth), and no longer uses the old 1.54.2 surface version.
func TestCommandCodeProviderHeadersVersion(t *testing.T) {
	h := CommandCodeProviderHeaders()
	if v := h["x-command-code-version"]; v != CommandCodeVersion {
		t.Errorf("provider x-command-code-version=%q, want %q", v, CommandCodeVersion)
	}
	if v := h["x-cli-environment"]; v != "production" {
		t.Errorf("provider x-cli-environment=%q, want %q", v, "production")
	}
	if v := h["User-Agent"]; v != "cli" {
		t.Errorf("provider User-Agent=%q, want %q", v, "cli")
	}
}

// TestCommandCodeSessionIDStable: same conversation ⇒ same id; different ⇒ different.
func TestCommandCodeSessionIDStable(t *testing.T) {
	msgs := []interface{}{map[string]interface{}{"role": "user", "content": "hello"}}
	a := CommandCodeSessionID("tenant", "sys", msgs)
	b := CommandCodeSessionID("tenant", "sys", msgs)
	if a != b {
		t.Errorf("session id not stable: %q vs %q", a, b)
	}
	c := CommandCodeSessionID("tenant", "sys", []interface{}{map[string]interface{}{"role": "user", "content": "different"}})
	if a == c {
		t.Errorf("session id should differ for a different conversation")
	}
	if len(a) != 36 || strings.Count(a, "-") != 4 {
		t.Errorf("session id not UUID-shaped: %q", a)
	}
}

// TestCommandCodeSessionIDGolden pins the exact derived UUID for a fixed
// input. This is the oauth half of the cross-package golden vector shared with
// pkg/providers/openai (see TestCCSessionIDGolden there): the openai
// ccSessionID wrapper delegates to this function, so both packages must
// produce this literal and cannot drift. The value was computed from the
// pre-dedupe openai.ccSessionID implementation and is unchanged by making it
// delegate here.
func TestCommandCodeSessionIDGolden(t *testing.T) {
	msgs := []interface{}{map[string]interface{}{"role": "user", "content": "hello"}}
	const want = "a19e69f8-007e-4259-9834-a7dba0179125"
	if got := CommandCodeSessionID("tenant", "sys", msgs); got != want {
		t.Fatalf("session id golden drift: got %q, want %q", got, want)
	}
}
