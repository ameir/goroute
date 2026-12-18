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
	// CLI 1.100.0 fingerprint: both session headers present, same value.
	ccSid, ocSid := alphaHeaders.Get("CommandCode-Session-Id"), alphaHeaders.Get("x-session-id")
	if ccSid == "" || ocSid == "" || ccSid != ocSid {
		t.Errorf("session headers must both be present and equal: CommandCode-Session-Id=%q x-session-id=%q", ccSid, ocSid)
	}
	if alphaVer != "1.100.0" {
		t.Errorf("alpha x-command-code-version=%q, want 1.100.0", alphaVer)
	}
	if v := alphaHeaders.Get("User-Agent"); v != "cli" {
		t.Errorf("alpha User-Agent=%q, want %q", v, "cli")
	}
	if v := alphaHeaders.Get("x-co-flag"); v != "" {
		t.Errorf("alpha x-co-flag=%q, want absent", v)
	}
	if tid, _ := alphaBody["threadId"].(string); tid != ccSid {
		t.Errorf("envelope threadId %q != CommandCode-Session-Id %q", tid, ccSid)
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
