package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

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

// TestCommandCodeChatSessionIDHeader pins that the documented
// /provider/v1/chat/completions path sends CommandCode-Session-Id on every
// Command Code request (Command Code rejects GOAT/Pro/Max requests without a
// session ID with 400 session_id_required). CommandCode-Session-Id is Command
// Code's own header and is checked first
// (see https://commandcode.ai/docs/provider#headers-accepted). Non-Command
// Code providers keep forwarding x-session-id. Non-vacuity: on HEAD without
// the header set in ChatCompletion, every case below sees an empty header and
// fails.
func TestCommandCodeChatSessionIDHeader(t *testing.T) {
	const inbound = "opencode-session-abc"
	const configured = "configured-session-xyz"

	cases := []struct {
		name        string
		providerID  string
		inboundSid  string
		headers     map[string]string
		header      string // header under test
		want        string
		wantPresent bool
	}{
		{"commandcode forwards inbound", "commandcode", inbound, nil, "CommandCode-Session-Id", inbound, true},
		{"commandcode derives when inbound absent", "commandcode", "", nil, "CommandCode-Session-Id", "", true},
		{"commandcode keeps configured header", "commandcode", inbound, map[string]string{"CommandCode-Session-Id": configured}, "CommandCode-Session-Id", configured, true},
		{"command-code alias forwards inbound", "command-code", inbound, nil, "CommandCode-Session-Id", inbound, true},
		{"cmd alias forwards inbound", "cmd", inbound, nil, "CommandCode-Session-Id", inbound, true},
		{"non-commandcode keeps x-session-id", "test-provider", inbound, nil, "x-session-id", inbound, true},
		{"non-commandcode has no CommandCode-Session-Id", "test-provider", inbound, nil, "CommandCode-Session-Id", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			var present bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				vals := r.Header[http.CanonicalHeaderKey(tc.header)]
				present = len(vals) > 0
				if present {
					got = vals[0]
				}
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

			if !tc.wantPresent {
				if present {
					t.Fatalf("%s unexpectedly set to %q", tc.header, got)
				}
				return
			}
			if !present || got == "" {
				t.Fatalf("chat request missing %s", tc.header)
			}
			// For derived cases the value must be non-empty; for inbound/configured
			// cases it must match exactly (no overwrite of explicit values).
			if tc.want != "" && got != tc.want {
				t.Fatalf("%s=%q, want %q", tc.header, got, tc.want)
			}
		})
	}
}
