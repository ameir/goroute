package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ziuus/goroute/pkg/pool"
	"github.com/ziuus/goroute/pkg/providers"
)

func TestOpenAIProviderChatCompletion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":"chatcmpl-123","choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
	}))
	defer server.Close()

	prov := NewProvider("test-provider", server.URL, "test-secret", nil)

	req := &providers.ChatRequest{
		Model: "gpt-4o",
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "hi"},
		},
	}

	body, isStream, statusCode, err := prov.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer body.Close()

	if statusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", statusCode)
	}
	if isStream {
		t.Errorf("expected isStream false")
	}

	respBytes, _ := io.ReadAll(body)
	if len(respBytes) == 0 {
		t.Errorf("expected non-empty response")
	}
}

// TestChatSessionIDHeader pins that every provider path stamps x-session-id,
// the header OpenCode itself uses (upstreams ignore unknown headers). It is
// resolved from an explicitly configured p.headers value first (never
// overwritten), else the inbound OpenCode session id, else a stable derived
// hash — never per-request random. Command Code additionally sends only
// x-session-id on /provider/v1/chat/completions (GOAT/Pro/Max reject requests
// without a session ID with 400 session_id_required); the official CLI 1.100.0
// never sends CommandCode-Session-Id (zero matches in cli.mjs), so every case
// also pins its absence. See
// https://commandcode.ai/docs/provider#headers-accepted.
func TestChatSessionIDHeader(t *testing.T) {
	const inbound = "opencode-session-abc"
	const configured = "configured-session-xyz"

	cases := []struct {
		name        string
		providerID  string
		inboundSid  string
		headers     map[string]string
		commandCode bool
		want        string
		derived     bool
	}{
		{"commandcode forwards inbound", "commandcode", inbound, nil, true, inbound, false},
		{"commandcode derives when inbound absent", "commandcode", "", nil, true, "", true},
		{"commandcode keeps configured x-session-id", "commandcode", inbound, map[string]string{"x-session-id": configured}, true, configured, false},
		{"command-code alias forwards inbound", "command-code", inbound, nil, true, inbound, false},
		{"cmd alias forwards inbound", "cmd", inbound, nil, true, inbound, false},
		{"non-commandcode forwards inbound", "test-provider", inbound, nil, false, inbound, false},
		{"non-commandcode derives when inbound absent", "test-provider", "", nil, false, "", true},
		{"non-commandcode keeps configured x-session-id", "test-provider", inbound, map[string]string{"x-session-id": configured}, false, configured, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chat := func() string {
				var gotHeaders http.Header
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotHeaders = r.Header.Clone()
					w.Header().Set("Content-Type", "application/json")
					w.Write([]byte(`{"id":"chatcmpl-1","choices":[]}`))
				}))
				defer server.Close()

				prov := NewProvider(tc.providerID, server.URL, "cc_key", tc.headers)
				req := &providers.ChatRequest{
					Model:    "m",
					Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
				}
				if tc.inboundSid != "" {
					req.CaptureInboundHeaders(http.Header{"X-Session-Id": []string{tc.inboundSid}})
				}

				body, _, _, err := prov.ChatCompletion(context.Background(), req)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				body.Close()

				// Regression pin: the official CLI sends only x-session-id,
				// never CommandCode-Session-Id, on any path.
				if v := gotHeaders.Get("CommandCode-Session-Id"); v != "" {
					t.Fatalf("CommandCode-Session-Id=%q, want absent (official CLI never sends it)", v)
				}
				if tc.commandCode {
					if v := gotHeaders.Get("x-co-flag"); v != "" {
						t.Fatalf("x-co-flag=%q, want absent", v)
					}
				}
				return gotHeaders.Get("x-session-id")
			}

			ocSid := chat()
			if ocSid == "" {
				t.Fatal("x-session-id must be present")
			}
			if tc.derived {
				// A derived value must be stable for the same conversation,
				// not a fresh random id per request.
				if again := chat(); again != ocSid {
					t.Fatalf("derived x-session-id not stable: %q then %q", ocSid, again)
				}
			}
			if tc.want != "" && ocSid != tc.want {
				t.Fatalf("x-session-id=%q, want %q", ocSid, tc.want)
			}
		})
	}
}

// Registering every key of a provider as disabled makes nextKey return empty
// and ChatCompletion answer a clean 503 without calling upstream.
func TestDisabledKeysReturn503AndSkipUpstream(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-1","choices":[]}`))
	}))
	defer server.Close()

	const provID = "openai-all-disabled-test"
	keys := []string{"sk-disabled-1", "sk-disabled-2"}
	// nextKey selects from the pool keyed by provider ID using key strings as
	// candidate IDs; seed that pool with both keys disabled.
	for _, k := range keys {
		pool.GlobalPool.RegisterAccount(provID, provID, k, 1.0)
		pool.GlobalPool.SetAccountDisabled(k, true)
	}
	prov := NewProviderWithKeys(provID, server.URL, keys, nil)
	if got := prov.nextKey(); got != "" {
		t.Fatalf("nextKey(all disabled) = %q, want empty", got)
	}
	body, isStream, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "gpt-4o",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion error = %v, want HTTP-passthrough 503 body", err)
	}
	if isStream {
		t.Fatalf("isStream = true, want false")
	}
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", status)
	}
	if body == nil {
		t.Fatal("expected JSON error body, got nil")
	}
	raw, readErr := io.ReadAll(body)
	body.Close()
	if readErr != nil {
		t.Fatalf("read body: %v", readErr)
	}
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	if jErr := json.Unmarshal(raw, &payload); jErr != nil {
		t.Fatalf("503 body %q is not JSON: %v", raw, jErr)
	}
	if !strings.Contains(payload.Error.Message, "no enabled accounts") || !strings.Contains(payload.Error.Message, provID) {
		t.Fatalf("error.message = %q, want no enabled accounts for %s", payload.Error.Message, provID)
	}
	if payload.Error.Code != http.StatusServiceUnavailable {
		t.Fatalf("error.code = %d, want 503", payload.Error.Code)
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("upstream hits = %d, want 0", got)
	}
}

// With no pool registrations at all, round-robin over configured keys still
// works as it did before the disabled-account guard.
func TestNoPoolRegistrationKeepsRoundRobin(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-1","choices":[]}`))
	}))
	defer server.Close()

	const provID = "openai-round-robin-no-pool-test"
	prov := NewProviderWithKeys(provID, server.URL, []string{"sk-a", "sk-b"}, nil)
	prov.SetStrategy("round_robin")
	if got := prov.nextKey(); got != "sk-a" {
		t.Fatalf("first nextKey = %q, want sk-a", got)
	}
	if got := prov.nextKey(); got != "sk-b" {
		t.Fatalf("second nextKey = %q, want sk-b", got)
	}
	if got := prov.nextKey(); got != "sk-a" {
		t.Fatalf("third nextKey = %q, want sk-a", got)
	}
	body, _, status, err := prov.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "gpt-4o",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion error: %v", err)
	}
	defer body.Close()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if got := atomic.LoadInt32(&hits); got == 0 {
		t.Fatal("expected upstream to be called")
	}
}
