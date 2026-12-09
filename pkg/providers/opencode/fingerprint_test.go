package opencode

import (
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

func TestIsFreeModel(t *testing.T) {
	cases := map[string]bool{
		"muse-spark-1.3-contributor-free": true,
		"mimo-v2.6-flash-free":            true,
		"oc/jev-1.13-free":                true,
		"jev-1.13-free(max)":              true,
		"big-pickle":                      false, // non-suffix: handled by freeLaneModels
		"gpt-5.5":                         false,
		"claude-sonnet-4":                 false,
		"freedom-free-will":               false,
	}
	for in, want := range cases {
		if got := IsFreeModel(in); got != want {
			t.Errorf("IsFreeModel(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestIsFreeLaneModel(t *testing.T) {
	cases := map[string]bool{
		"big-pickle":      true,
		"union-alpha":     true,
		"oc/big-pickle":   true,
		"gpt-5.5":         false,
		"some-model-free": true,
		"deepseek-v4-pro": false,
	}
	for in, want := range cases {
		if got := isFreeLaneModel(in); got != want {
			t.Errorf("isFreeLaneModel(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestFreeLaneBodyUnchanged confirms the free lane sends the caller's own body
// (matching the real CLI), with no injected tools or <env> marker.
func TestFreeLaneBodyUnchanged(t *testing.T) {
	req := &providers.ChatRequest{
		Model:    "big-pickle",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	payload, err := freeLaneBodyOrMarshal(req, true, false)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(payload)
	want := `{"model":"big-pickle","messages":[{"role":"user","content":"hi"}]}`
	if got != want {
		t.Errorf("free-lane body = %s, want the caller body unchanged %s", got, want)
	}
}

func TestFreeLaneBaseURL(t *testing.T) {
	// A legacy /zen base moves to the inference OpenAI surface.
	zen := NewProvider("opencode", "https://opencode.ai/zen/v1", "", nil)
	if got := zen.freeLaneBaseURL(); got != FreeLaneBaseURL {
		t.Errorf("zen free-lane base = %q, want %q", got, FreeLaneBaseURL)
	}
	// An inference base is preserved as-is (the CLI serves free models here).
	inf := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	if got := inf.freeLaneBaseURL(); got != "https://opencode.ai/inference/openai/v1" {
		t.Errorf("inference free-lane base = %q, want unchanged", got)
	}
}

func TestCredentialNearExpiry(t *testing.T) {
	now := time.Now().UnixMilli()
	cases := []struct {
		name    string
		expires int64
		want    bool
	}{
		{"unknown expiry", 0, false},
		{"long valid", now + 10*60*1000, false},
		{"within 30s", now + 10*1000, true},
		{"already expired", now - 60*1000, true},
	}
	for _, c := range cases {
		cred := localOpenCodeCredential{expires: c.expires}
		if got := cred.nearExpiry(); got != c.want {
			t.Errorf("%s: nearExpiry() = %v, want %v", c.name, got, c.want)
		}
	}
}
