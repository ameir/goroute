package opencode

import (
	"encoding/json"
	"strings"

	"github.com/ziuus/goroute/pkg/providers"
)

// responsesRequest is the subset of the Responses API payload the CLI sends
// that we reproduce: the captured request used model, input, stream,
// max_output_tokens, store, prompt_cache_key, include and tools.
type responsesRequest struct {
	Model           string        `json:"model"`
	Input           []interface{} `json:"input"`
	Stream          bool          `json:"stream"`
	MaxOutputTokens int           `json:"max_output_tokens,omitempty"`
	Store           bool          `json:"store"`
	PromptCacheKey  string        `json:"prompt_cache_key,omitempty"`
	Include         []string      `json:"include,omitempty"`
	Instructions    string        `json:"instructions,omitempty"`
	Tools           []interface{} `json:"tools,omitempty"`
	ToolChoice      interface{}   `json:"tool_choice,omitempty"`
	Temperature     *float64      `json:"temperature,omitempty"`
	TopP            *float64      `json:"top_p,omitempty"`
}

// toResponsesInput converts OpenAI-style chat messages into Responses items.
// System/developer messages become "message" items with the developer role;
// user and assistant text become message items; tool calls and results map to
// function_call / function_call_output items so agent loops keep working.
func toResponsesInput(messages []providers.ChatMessage) []interface{} {
	var out []interface{}
	for _, m := range messages {
		role := m.Role
		text := contentText(m.Content)

		// Tool result messages map to function_call_output only (do not also emit
		// a normal message, which would duplicate/confuse the turn).
		if role == "tool" || role == "function" {
			callID := m.ToolCallID
			if callID == "" {
				// Some clients use "id" for tool results; be permissive.
				callID = m.Name
			}
			if callID != "" {
				out = append(out, map[string]interface{}{
					"type":    "function_call_output",
					"call_id": callID,
					"output":  text,
				})
			}
			continue
		}

		switch role {
		case "system":
			role = "developer"
		case "developer", "user", "assistant":
		default:
			role = "user"
		}

		if text != "" || len(m.ToolCalls) == 0 {
			// The client sends content as typed parts, not a bare string:
			// input_text for user turns, output_text for assistant turns.
			partType := "input_text"
			if role == "assistant" {
				partType = "output_text"
			}
			out = append(out, map[string]interface{}{
				"type":    "message",
				"role":    role,
				"content": []map[string]interface{}{{"type": partType, "text": text}},
			})
		}
		for _, tc := range m.ToolCalls {
			tcm, ok := tc.(map[string]interface{})
			if !ok {
				continue
			}
			fn, _ := tcm["function"].(map[string]interface{})
			name, _ := fn["name"].(string)
			args, _ := fn["arguments"].(string)
			callID := str(tcm["id"])
			if callID == "" {
				callID = str(tcm["call_id"])
			}
			out = append(out, map[string]interface{}{
				"type":      "function_call",
				"call_id":   callID,
				"name":      name,
				"arguments": args,
			})
		}
	}
	return repairOrphanToolItems(out)
}

// repairOrphanToolItems drops function_call items with no matching
// function_call_output and vice versa. Agent/context compaction can truncate
// history mid tool-loop; the Responses API rejects orphaned call ids with 400.
func repairOrphanToolItems(items []interface{}) []interface{} {
	callIDs := map[string]bool{}
	outputIDs := map[string]bool{}
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := m["call_id"].(string)
		if id == "" {
			continue
		}
		switch m["type"] {
		case "function_call":
			callIDs[id] = true
		case "function_call_output":
			outputIDs[id] = true
		}
	}
	out := make([]interface{}, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			out = append(out, it)
			continue
		}
		id, _ := m["call_id"].(string)
		switch m["type"] {
		case "function_call":
			if id == "" || !outputIDs[id] {
				continue // orphan call with no result
			}
		case "function_call_output":
			if id == "" || !callIDs[id] {
				continue // orphan output with no call
			}
		}
		out = append(out, it)
	}
	return out
}

func str(v interface{}) string {
	s, _ := v.(string)
	return s
}

// contentText flattens a chat message content (string or content-part array)
// into plain text.
func contentText(c interface{}) string {
	switch v := c.(type) {
	case string:
		return v
	case []interface{}:
		var b strings.Builder
		for _, part := range v {
			if pm, ok := part.(map[string]interface{}); ok {
				if t, ok := pm["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

// toResponsesTools converts OpenAI tool definitions
// {"type":"function","function":{...}} into the flat Responses form
// {"type":"function","name":...,"description":...,"parameters":...}.
func toResponsesTools(tools []interface{}) []interface{} {
	if len(tools) == 0 {
		return nil
	}
	out := make([]interface{}, 0, len(tools))
	for _, t := range tools {
		tm, ok := t.(map[string]interface{})
		if !ok {
			out = append(out, t)
			continue
		}
		if fn, ok := tm["function"].(map[string]interface{}); ok {
			flat := map[string]interface{}{"type": "function"}
			for k, v := range fn {
				flat[k] = v
			}
			out = append(out, flat)
			continue
		}
		out = append(out, t)
	}
	return out
}

func hasDeveloperMessage(items []interface{}) bool {
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		if m["type"] == "message" {
			if role, _ := m["role"].(string); role == "developer" || role == "system" {
				return true
			}
		}
	}
	return false
}

func prependHarnessPrompt(items []interface{}, prompt string) []interface{} {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" || hasDeveloperMessage(items) {
		return items
	}
	dev := map[string]interface{}{
		"type": "message",
		"role": "developer",
		"content": []map[string]interface{}{
			{"type": "input_text", "text": prompt},
		},
	}
	out := make([]interface{}, 0, len(items)+1)
	out = append(out, dev)
	out = append(out, items...)
	return out
}

// buildResponsesRequest maps a ChatRequest onto the Responses payload. When a
// harness is configured, it prepends the developer prompt and fills the default
// tool list if the request carries none. On the free lane the harness tools
// are merged in even when the caller supplied tools (the fingerprint gate
// requires the CLI tool definitions; see mergeHarnessTools), and an unset
// tool_choice defaults to "auto" (upstream answers "none" on the free lane
// with 403).
func buildResponsesRequest(req *providers.ChatRequest, sessionID string, stream bool, harness harnessConfig, freeLane bool) (*responsesRequest, error) {
	input := toResponsesInput(req.Messages)
	input = prependHarnessPrompt(input, harness.prompt)

	tools := toResponsesTools(req.Tools)
	var appended []string
	if freeLane && len(harness.tools) > 0 {
		tools, appended = mergeHarnessTools(tools, harness.tools)
		if len(req.Tools) > 0 && len(appended) > 0 {
			input = appendPlaceholderToolNote(input, appended)
		}
	} else if len(tools) == 0 && len(harness.tools) > 0 {
		tools = harness.tools
	}

	toolChoice := req.ToolChoice
	if freeLane && toolChoice == nil {
		toolChoice = "auto"
	}
	r := &responsesRequest{
		Model:          req.Model,
		Input:          input,
		Stream:         stream,
		Store:          false,
		PromptCacheKey: sessionID,
		Include:        []string{"reasoning.encrypted_content"},
		Tools:          tools,
		ToolChoice:     toolChoice,
		Temperature:    req.Temperature,
		TopP:           req.TopP,
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		r.MaxOutputTokens = *req.MaxTokens
	} else {
		// Match the OpenCode harness default so the model doesn't stop early on
		// long agent turns.
		r.MaxOutputTokens = 256000
	}
	_, err := json.Marshal(r)
	return r, err
}

// appendPlaceholderToolNote appends the "placeholders" note to the first
// developer/system message item in a Responses input, for harness tools
// merged alongside caller-supplied tools (see mergeHarnessTools).
func appendPlaceholderToolNote(input []interface{}, appended []string) []interface{} {
	note := placeholderToolNote(appended)
	for _, item := range input {
		m, ok := item.(map[string]interface{})
		if !ok || m["type"] != "message" {
			continue
		}
		if role, _ := m["role"].(string); role != "developer" && role != "system" {
			continue
		}
		content, _ := m["content"].([]map[string]interface{})
		if len(content) == 0 {
			return input
		}
		content[0]["text"] = str(content[0]["text"]) + "\n\n" + note
		return input
	}
	return input
}

// BuildResponsesForTest exposes the payload builder to comparison tooling.
func BuildResponsesForTest(req *providers.ChatRequest, sessionID string, stream bool) ([]byte, error) {
	r, err := buildResponsesRequest(req, sessionID, stream, harnessConfig{}, false)
	if err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

// BuildResponsesWithHarnessForTest exposes harness injection for tests.
func BuildResponsesWithHarnessForTest(req *providers.ChatRequest, sessionID string, stream bool, prompt string, tools []interface{}) ([]byte, error) {
	r, err := buildResponsesRequest(req, sessionID, stream, harnessConfig{prompt: prompt, tools: tools}, false)
	if err != nil {
		return nil, err
	}
	return json.Marshal(r)
}
