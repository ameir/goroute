package opencode

import (
	"encoding/json"
	"fmt"
	"strings"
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

// TestFreeLaneChatHarnessInjection confirms free chat models get the
// CLI-shaped gate body: harness system prompt first, harness tools filled,
// and upstream stream forced true, while caller system/tools are preserved.
func TestFreeLaneChatHarnessInjection(t *testing.T) {
	harness := harnessConfig{
		prompt: "HARNESS_PROMPT",
		tools: []interface{}{
			map[string]interface{}{
				"type":        "function",
				"name":        "edit",
				"description": "Edit a file",
				"parameters":  map[string]interface{}{"type": "object"},
			},
		},
	}

	t.Run("bare user request is shaped", func(t *testing.T) {
		req := &providers.ChatRequest{
			Model:    "hy4-flash-free",
			Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		}
		got := buildFreeLaneChatRequest(req, harness, false)
		if !got.Stream {
			t.Errorf("upstream stream must be forced true for the free-tier gate")
		}
		if len(got.Messages) != 2 {
			t.Fatalf("messages len = %d, want 2 (harness + user)", len(got.Messages))
		}
		if got.Messages[0].Role != "system" || got.Messages[0].Content != "HARNESS_PROMPT" {
			t.Errorf("first message = %+v, want harness system prompt", got.Messages[0])
		}
		if got.Messages[1].Role != "user" {
			t.Errorf("second message role = %q, want user", got.Messages[1].Role)
		}
		if len(got.Tools) != 1 {
			t.Fatalf("tools len = %d, want 1", len(got.Tools))
		}
		tm := got.Tools[0].(map[string]interface{})
		fn, _ := tm["function"].(map[string]interface{})
		if tm["type"] != "function" || fn["name"] != "edit" || fn["description"] != "Edit a file" {
			t.Errorf("tool not converted to chat form: %#v", tm)
		}
		// Original request must not be mutated.
		if req.Stream || len(req.Messages) != 1 || len(req.Tools) != 0 {
			t.Errorf("buildFreeLaneChatRequest mutated the caller request: %+v", req)
		}
	})

	t.Run("caller system and tools are preserved", func(t *testing.T) {
		callerTools := []interface{}{
			map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name": "mine", "description": "caller tool",
				},
			},
		}
		req := &providers.ChatRequest{
			Model: "big-pickle",
			Messages: []providers.ChatMessage{
				{Role: "system", Content: "MY SYSTEM"},
				{Role: "user", Content: "hi"},
			},
			Tools: callerTools,
		}
		got := buildFreeLaneChatRequest(req, harness, false)
		// The gate requires the harness prompt even with a caller system message,
		// so it is prepended and the caller's message kept right after it.
		if len(got.Messages) != 3 {
			t.Fatalf("messages len = %d, want 3 (harness + caller system + user)", len(got.Messages))
		}
		if got.Messages[0].Role != "system" || !strings.HasPrefix(fmt.Sprint(got.Messages[0].Content), "HARNESS_PROMPT") {
			t.Errorf("first message = %+v, want harness system prompt (placeholder note may follow)", got.Messages[0])
		}
		if got.Messages[1].Content != "MY SYSTEM" {
			t.Errorf("caller system message must be preserved, got %+v", got.Messages)
		}
		// Caller tools are preserved AND the harness fingerprint tools are
		// merged in alongside them (free-lane gate), caller tool first.
		if len(got.Tools) != 2 {
			t.Fatalf("tools len = %d, want caller tool + merged harness tool", len(got.Tools))
		}
		fn := got.Tools[0].(map[string]interface{})["function"].(map[string]interface{})
		if fn["name"] != "mine" {
			t.Errorf("caller tool must be preserved first, got %v", fn["name"])
		}
		hfn := got.Tools[1].(map[string]interface{})["function"].(map[string]interface{})
		if hfn["name"] != "edit" {
			t.Errorf("harness fingerprint tool must be merged in, got %v", hfn["name"])
		}
		// The merged-in placeholder gets the do-not-call note on the
		// harness system message.
		if sysText, _ := got.Messages[0].Content.(string); !strings.Contains(sysText, "placeholder") {
			t.Errorf("harness system message must carry the placeholder note, got %q", sysText)
		}
	})

	t.Run("forwarded harness prompt is not duplicated", func(t *testing.T) {
		req := &providers.ChatRequest{
			Model: "hy4-flash-free",
			Messages: []providers.ChatMessage{
				{Role: "system", Content: "HARNESS_PROMPT"},
				{Role: "user", Content: "hi"},
			},
		}
		got := buildFreeLaneChatRequest(req, harness, false)
		if len(got.Messages) != 2 || got.Messages[0].Content != "HARNESS_PROMPT" {
			t.Errorf("harness prompt already present must not be prepended again: %+v", got.Messages)
		}
	})

	t.Run("empty harness is a stream-only copy", func(t *testing.T) {
		req := &providers.ChatRequest{
			Model:    "hy4-flash-free",
			Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		}
		got := buildFreeLaneChatRequest(req, harnessConfig{}, false)
		if !got.Stream || len(got.Messages) != 1 || len(got.Tools) != 0 {
			t.Errorf("unexpected shaping with empty harness: %+v", got)
		}
	})
}

// TestFreeLaneChatPayloadMarshal verifies the marshaled upstream body carries
// the harness system message, chat-format tools and stream=true.
func TestFreeLaneChatPayloadMarshal(t *testing.T) {
	harness := harnessConfig{
		prompt: "P",
		tools: []interface{}{
			map[string]interface{}{"type": "function", "name": "shell", "parameters": map[string]interface{}{}},
		},
	}
	req := &providers.ChatRequest{
		Model:    "opencode/hy4-flash-free",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	payload, err := freeLaneChatPayload(req, harness, false)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("payload not valid JSON: %v", err)
	}
	if body["stream"] != true {
		t.Errorf("stream = %v, want true", body["stream"])
	}
	msgs := body["messages"].([]interface{})
	first := msgs[0].(map[string]interface{})
	if first["role"] != "system" || first["content"] != "P" {
		t.Errorf("first message = %v, want harness system", first)
	}
	tools := body["tools"].([]interface{})
	tm := tools[0].(map[string]interface{})
	if tm["type"] != "function" {
		t.Errorf("tool type = %v, want function", tm["type"])
	}
	fn := tm["function"].(map[string]interface{})
	if fn["name"] != "shell" {
		t.Errorf("tool name = %v, want shell", fn["name"])
	}
}

// TestNonFreeChatRequestNotShaped documents that injection is free-lane only:
// the ChatCompletion path marshals the original request for paid models.
func TestNonFreeChatRequestNotShaped(t *testing.T) {
	if isFreeLaneModel("gpt-5.5") {
		t.Fatal("gpt-5.5 must not be classified free lane")
	}
	req := &providers.ChatRequest{
		Model:    "gpt-5.5",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}]}`
	if string(payload) != want {
		t.Errorf("paid body = %s, want unchanged %s", payload, want)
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
