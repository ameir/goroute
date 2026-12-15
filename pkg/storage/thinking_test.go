package storage

import "testing"

// TestApplyThinkingBudgetReasoningEffortClientDriven pins the contract that
// ApplyThinkingBudget never synthesizes or overwrites reasoning_effort from
// the thinking-budget config: an empty effort stays empty and a client-sent
// effort is left for the translator to normalize. The budget caps that are
// the actual purpose of the adaptive/custom modes are retained.
func TestApplyThinkingBudgetReasoningEffortClientDriven(t *testing.T) {
	prev := GetThinkingBudgetConfig()
	defer func() { _ = SetThinkingBudgetConfig(nil, prev) }()

	cases := []struct {
		name       string
		cfg        ThinkingBudgetConfig
		effortIn   string
		wantEffort string
	}{
		{
			name:       "adaptive empty stays empty",
			cfg:        ThinkingBudgetConfig{Mode: "adaptive", CustomBudget: 4000, EffortLevel: "medium"},
			effortIn:   "",
			wantEffort: "",
		},
		{
			name:       "adaptive client-sent preserved",
			cfg:        ThinkingBudgetConfig{Mode: "adaptive", CustomBudget: 4000, EffortLevel: "medium"},
			effortIn:   "high",
			wantEffort: "high",
		},
		{
			name:       "custom empty stays empty",
			cfg:        ThinkingBudgetConfig{Mode: "custom", CustomBudget: 2048, EffortLevel: "medium"},
			effortIn:   "",
			wantEffort: "",
		},
		{
			name:       "custom client-sent not overwritten",
			cfg:        ThinkingBudgetConfig{Mode: "custom", CustomBudget: 2048, EffortLevel: "medium"},
			effortIn:   "high",
			wantEffort: "high",
		},
		{
			name:       "auto strips client-sent",
			cfg:        ThinkingBudgetConfig{Mode: "auto", CustomBudget: 4000, EffortLevel: "medium"},
			effortIn:   "high",
			wantEffort: "",
		},
		{
			name:       "passthrough empty stays empty",
			cfg:        ThinkingBudgetConfig{Mode: "passthrough"},
			effortIn:   "",
			wantEffort: "",
		},
		{
			name:       "passthrough client-sent preserved",
			cfg:        ThinkingBudgetConfig{Mode: "passthrough"},
			effortIn:   "low",
			wantEffort: "low",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := SetThinkingBudgetConfig(nil, tc.cfg); err != nil {
				t.Fatalf("SetThinkingBudgetConfig: %v", err)
			}
			effort := tc.effortIn
			var thinking interface{} = map[string]interface{}{"type": "enabled", "budget_tokens": 100}
			ApplyThinkingBudget(&effort, nil, &thinking)
			if effort != tc.wantEffort {
				t.Errorf("reasoningEffort = %q, want %q", effort, tc.wantEffort)
			}
		})
	}
}

func TestApplyThinkingBudgetAutoStripsThinking(t *testing.T) {
	prev := GetThinkingBudgetConfig()
	defer func() { _ = SetThinkingBudgetConfig(nil, prev) }()

	if err := SetThinkingBudgetConfig(nil, ThinkingBudgetConfig{Mode: "auto", EffortLevel: "medium"}); err != nil {
		t.Fatalf("SetThinkingBudgetConfig: %v", err)
	}
	effort := "high"
	var thinking interface{} = map[string]interface{}{"type": "enabled", "budget_tokens": 4096}
	ApplyThinkingBudget(&effort, nil, &thinking)
	if effort != "" {
		t.Errorf("auto: reasoningEffort = %q, want stripped to \"\"", effort)
	}
	if thinking != nil {
		t.Errorf("auto: thinking = %v, want nil", thinking)
	}
}

func TestApplyThinkingBudgetPassthroughUnchanged(t *testing.T) {
	prev := GetThinkingBudgetConfig()
	defer func() { _ = SetThinkingBudgetConfig(nil, prev) }()

	if err := SetThinkingBudgetConfig(nil, ThinkingBudgetConfig{Mode: "passthrough", CustomBudget: 4000, EffortLevel: "medium"}); err != nil {
		t.Fatalf("SetThinkingBudgetConfig: %v", err)
	}
	effort := "high"
	maxTokens := 999999
	var thinking interface{} = map[string]interface{}{"type": "enabled", "budget_tokens": 64000}
	ApplyThinkingBudget(&effort, &maxTokens, &thinking)
	if effort != "high" {
		t.Errorf("passthrough: reasoningEffort = %q, want \"high\"", effort)
	}
	if maxTokens != 999999 {
		t.Errorf("passthrough: maxTokens = %d, want 999999", maxTokens)
	}
	thMap, ok := thinking.(map[string]interface{})
	if !ok || thMap["budget_tokens"] != 64000 {
		t.Errorf("passthrough: thinking = %v, want budget_tokens 64000 unchanged", thinking)
	}
}

// TestApplyThinkingBudgetCustomClampsMaxTokens: custom mode's remaining
// purpose after the reasoning_effort change is the maxTokens cap; that
// clamping is retained deliberately (owner direction concerned
// reasoning_effort specifically).
func TestApplyThinkingBudgetCustomClampsMaxTokens(t *testing.T) {
	prev := GetThinkingBudgetConfig()
	defer func() { _ = SetThinkingBudgetConfig(nil, prev) }()

	if err := SetThinkingBudgetConfig(nil, ThinkingBudgetConfig{Mode: "custom", CustomBudget: 2048, EffortLevel: "medium"}); err != nil {
		t.Fatalf("SetThinkingBudgetConfig: %v", err)
	}
	for _, in := range []int{0, -5, 999999} {
		maxTokens := in
		effort := ""
		var thinking interface{}
		ApplyThinkingBudget(&effort, &maxTokens, &thinking)
		if maxTokens != 2048 {
			t.Errorf("custom: maxTokens in=%d got %d, want clamped to 2048", in, maxTokens)
		}
		if effort != "" {
			t.Errorf("custom: reasoningEffort = %q, want \"\" (not synthesized)", effort)
		}
	}
	// A budget under the cap is untouched.
	maxTokens := 1024
	effort := ""
	var thinking interface{}
	ApplyThinkingBudget(&effort, &maxTokens, &thinking)
	if maxTokens != 1024 {
		t.Errorf("custom: maxTokens under cap = %d, want 1024", maxTokens)
	}
}

// TestApplyThinkingBudgetAdaptiveCapsThinking: adaptive mode keeps its
// budget_tokens cap even though it no longer synthesizes reasoning_effort.
func TestApplyThinkingBudgetAdaptiveCapsThinking(t *testing.T) {
	prev := GetThinkingBudgetConfig()
	defer func() { _ = SetThinkingBudgetConfig(nil, prev) }()

	if err := SetThinkingBudgetConfig(nil, ThinkingBudgetConfig{Mode: "adaptive", CustomBudget: 4000, EffortLevel: "medium"}); err != nil {
		t.Fatalf("SetThinkingBudgetConfig: %v", err)
	}
	effort := ""
	var thinking interface{} = map[string]interface{}{"type": "enabled", "budget_tokens": 64000}
	ApplyThinkingBudget(&effort, nil, &thinking)
	thMap, ok := thinking.(map[string]interface{})
	if !ok {
		t.Fatalf("thinking = %T, want map", thinking)
	}
	if thMap["budget_tokens"] != 4000 {
		t.Errorf("adaptive: budget_tokens = %v, want capped at 4000", thMap["budget_tokens"])
	}
	if effort != "" {
		t.Errorf("adaptive: reasoningEffort = %q, want \"\" (not synthesized)", effort)
	}
}
