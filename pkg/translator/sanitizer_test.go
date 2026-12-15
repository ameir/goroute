package translator

import (
	"encoding/json"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/storage"
)

func sanIntPtr(v int) *int { return &v }

// TestSanitizeMuseBudgetFloorGlobal: the Muse output-budget floor applies
// on every provider (sanitizer runs for all router paths), raises only
// explicit positive budgets below the floor, and synthesizes nothing when
// the caller sent no budget.
func TestSanitizeMuseBudgetFloorGlobal(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		model    string
		in       *int
		want     *int // nil means expect nil
	}{
		{"muse-ember small budget floored (commandcode)", "commandcode", "meta/muse-ember-1.1:free", sanIntPtr(1024), sanIntPtr(providers.MuseMinOutputTokens)},
		{"muse-ember small budget floored (opencode free)", "opencode", "muse-ember-1.1-free", sanIntPtr(512), sanIntPtr(providers.MuseMinOutputTokens)},
		{"muse-spark floored (any provider)", "custom-openai", "muse-spark-1.3-contributor", sanIntPtr(64), sanIntPtr(providers.MuseMinOutputTokens)},
		{"muse above floor untouched", "commandcode", "meta/muse-ember-1.1:free", sanIntPtr(20000), sanIntPtr(20000)},
		{"muse no budget stays absent", "commandcode", "meta/muse-ember-1.1:free", nil, nil},
		{"non-muse small budget untouched", "commandcode", "deepseek/deepseek-v4-flash", sanIntPtr(1024), sanIntPtr(1024)},
		{"non-muse no budget stays absent", "openai", "gpt-4o-mini", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &providers.ChatRequest{Model: tc.model, MaxTokens: tc.in}
			SanitizeChatRequest(tc.provider, "openai", req)
			if tc.want == nil {
				if req.MaxTokens != nil {
					t.Fatalf("MaxTokens=%d, want nil (no synthesized budget)", *req.MaxTokens)
				}
				return
			}
			if req.MaxTokens == nil || *req.MaxTokens != *tc.want {
				got := -1
				if req.MaxTokens != nil {
					got = *req.MaxTokens
				}
				t.Fatalf("MaxTokens=%d, want %d", got, *tc.want)
			}
		})
	}
}

// TestSanitizeMaxCompletionTokensNormalization: max_completion_tokens is
// folded into MaxTokens (and cleared) so downstream payloads carry the
// widely-accepted max_tokens spelling; the Muse floor then applies to the
// normalized value too.
func TestSanitizeMaxCompletionTokensNormalization(t *testing.T) {
	req := &providers.ChatRequest{Model: "deepseek/deepseek-v4-flash", MaxCompletionTokens: sanIntPtr(2048)}
	SanitizeChatRequest("commandcode", "openai", req)
	if req.MaxTokens == nil || *req.MaxTokens != 2048 {
		t.Fatalf("MaxTokens=%v, want 2048", req.MaxTokens)
	}
	if req.MaxCompletionTokens != nil {
		t.Fatalf("MaxCompletionTokens not cleared: %d", *req.MaxCompletionTokens)
	}

	muse := &providers.ChatRequest{Model: "meta/muse-ember-1.1:free", MaxCompletionTokens: sanIntPtr(1024)}
	SanitizeChatRequest("opencode", "opencode", muse)
	if muse.MaxTokens == nil || *muse.MaxTokens != providers.MuseMinOutputTokens {
		t.Fatalf("muse MaxTokens=%v, want floored %d", muse.MaxTokens, providers.MuseMinOutputTokens)
	}
}

// TestSanitizeNoSynthesizedReasoningEffort: a client request sent without
// reasoning_effort must marshal without a reasoning_effort field after
// sanitizing (even under the default adaptive config whose EffortLevel is
// "medium"), and a client-sent reasoning_effort must survive. Hermetic
// regression test for upstreams that reject a synthesized
// "reasoning_effort":"medium" they never received from the client; no live
// upstream is contacted.
func TestSanitizeNoSynthesizedReasoningEffort(t *testing.T) {
	prev := storage.GetThinkingBudgetConfig()
	defer func() { _ = storage.SetThinkingBudgetConfig(nil, prev) }()
	if err := storage.SetThinkingBudgetConfig(nil, storage.ThinkingBudgetConfig{
		Mode:         "adaptive",
		CustomBudget: 4000,
		EffortLevel:  "medium",
	}); err != nil {
		t.Fatalf("SetThinkingBudgetConfig: %v", err)
	}

	marshalMap := func(t *testing.T, req *providers.ChatRequest) map[string]interface{} {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal sanitized request: %v", err)
		}
		var m map[string]interface{}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal sanitized request %s: %v", raw, err)
		}
		return m
	}

	// Client sent no reasoning_effort (the NVIDIA/Qwen streaming-with-tools
	// shape that broke): none may be synthesized.
	req := &providers.ChatRequest{
		Model:    "nvidia/qwen/qwen4-35b-a3b",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
		Stream:   true,
		Tools: []interface{}{
			map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "lookup", "parameters": map[string]interface{}{"type": "object"}}},
		},
	}
	SanitizeChatRequest("nvidia", "nvidia", req)
	if req.ReasoningEffort != "" {
		t.Fatalf("ReasoningEffort = %q, want \"\" (client sent none)", req.ReasoningEffort)
	}
	m := marshalMap(t, req)
	if v, present := m["reasoning_effort"]; present {
		t.Fatalf("marshaled request carries reasoning_effort=%v, want field absent", v)
	}

	// Client-sent reasoning_effort is preserved (normalized) through sanitize.
	sent := &providers.ChatRequest{
		Model:           "nvidia/qwen/qwen4-35b-a3b",
		Messages:        []providers.ChatMessage{{Role: "user", Content: "hi"}},
		ReasoningEffort: "high",
	}
	SanitizeChatRequest("nvidia", "nvidia", sent)
	if m := marshalMap(t, sent); m["reasoning_effort"] != "high" {
		t.Fatalf("client-sent reasoning_effort marshaled as %v, want \"high\"", m["reasoning_effort"])
	}
}

// TestSanitizeStreamOptionsScopedToOpenCode: ChatRequest.StreamOptions
// exists for the opencode lane's synthesis, so a caller-supplied
// stream_options is preserved only for provider type "opencode" and
// stripped for every other provider (restoring the pre-field drop
// behavior outside that lane).
func TestSanitizeStreamOptionsScopedToOpenCode(t *testing.T) {
	so := map[string]interface{}{"include_usage": true}
	cases := []struct {
		name         string
		providerID   string
		providerType string
		wantKept     bool
	}{
		{"opencode lane keeps caller stream_options", "opencode", "opencode", true},
		{"openai strips", "custom-openai", "openai", false},
		{"codex strips", "codex", "codex", false},
		{"antigravity strips", "antigravity", "antigravity", false},
		{"opencode-cli strips (does not marshal ChatRequest)", "opencode-cli", "opencode-cli", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &providers.ChatRequest{
				Model:         "some-model",
				Messages:      []providers.ChatMessage{{Role: "user", Content: "hi"}},
				StreamOptions: so,
			}
			SanitizeChatRequest(tc.providerID, tc.providerType, req)
			if tc.wantKept && req.StreamOptions == nil {
				t.Fatalf("StreamOptions stripped for %s, want kept", tc.providerType)
			}
			if !tc.wantKept && req.StreamOptions != nil {
				t.Fatalf("StreamOptions = %v for %s, want stripped", req.StreamOptions, tc.providerType)
			}
		})
	}
}
