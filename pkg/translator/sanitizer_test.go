package translator

import (
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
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
