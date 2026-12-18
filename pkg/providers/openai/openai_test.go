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
// /provider/v1/chat/completions path sends both CommandCode-Session-Id and
// x-session-id with the same value on every Command Code request (Command Code
// rejects GOAT/Pro/Max requests without a session ID with 400
// session_id_required). CommandCode-Session-Id is Command Code's docs-preferred
// header, checked first; x-session-id is the literal SESSION_ID constant the
// real 1.100.0 CLI sends (see https://commandcode.ai/docs/provider#headers-accepted).
// Non-Command Code providers keep forwarding only x-session-id. Non-vacuity: on
// HEAD without the header logic in ChatCompletion, every case below fails.
func TestCommandCodeChatSessionIDHeader(t *testing.T) {
	const inbound = "opencode-session-abc"
	const configured = "configured-session-xyz"

	cases := []struct {
		name        string
		providerID  string
		inboundSid  string
		headers     map[string]string
		commandCode bool
		want        string
	}{
		{"commandcode forwards inbound", "commandcode", inbound, nil, true, inbound},
		{"commandcode derives when inbound absent", "commandcode", "", nil, true, ""},
		{"commandcode keeps configured header", "commandcode", inbound, map[string]string{"CommandCode-Session-Id": configured}, true, configured},
		{"command-code alias forwards inbound", "command-code", inbound, nil, true, inbound},
		{"cmd alias forwards inbound", "cmd", inbound, nil, true, inbound},
		{"non-commandcode keeps x-session-id", "test-provider", inbound, nil, false, inbound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

			ccSid, ocSid := gotHeaders.Get("CommandCode-Session-Id"), gotHeaders.Get("x-session-id")
			if tc.commandCode {
				if ccSid == "" || ocSid == "" || ccSid != ocSid {
					t.Fatalf("both session headers must be present and equal: CommandCode-Session-Id=%q x-session-id=%q", ccSid, ocSid)
				}
				if v := gotHeaders.Get("x-co-flag"); v != "" {
					t.Fatalf("x-co-flag=%q, want absent", v)
				}
				// For derived cases the value must be non-empty; for inbound/configured
				// cases it must match exactly (no overwrite of explicit values).
				if tc.want != "" && ccSid != tc.want {
					t.Fatalf("CommandCode-Session-Id=%q, want %q", ccSid, tc.want)
				}
				return
			}
			// Non-Command Code: only x-session-id, no CommandCode-Session-Id.
			if ocSid != tc.want {
				t.Fatalf("x-session-id=%q, want %q", ocSid, tc.want)
			}
			if ccSid != "" {
				t.Fatalf("CommandCode-Session-Id=%q, want absent for non-commandcode", ccSid)
			}
		})
	}
}
