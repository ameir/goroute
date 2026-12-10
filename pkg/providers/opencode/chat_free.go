package opencode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// The chat-completions free tier is gated on the request shape the real
// OpenCode CLI sends: a harness system prompt, the harness tool list, and an
// upstream stream. The Responses surface already reproduces this (see
// doResponses); these helpers mirror that behavior for free chat models so a
// bare caller body does not trip FreeUsageLimitError (HTTP 429).

// harnessPromptPresent reports whether any existing system/developer message
// already carries the harness prompt (e.g. a caller forwarding a real CLI body),
// so we don't inject it twice.
func harnessPromptPresent(messages []providers.ChatMessage, prompt string) bool {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return false
	}
	head := prompt
	if len(head) > 200 {
		head = head[:200]
	}
	for _, m := range messages {
		switch strings.ToLower(m.Role) {
		case "system", "developer":
			if text := contentText(m.Content); strings.Contains(text, head) {
				return true
			}
		}
	}
	return false
}

// toChatTools converts harness tool definitions into chat-completions form
// {"type":"function","function":{"name","description","parameters"}}. The
// harness stores tools in the flat Responses form ({"type":"function",
// "name":...}); definitions already in chat form are passed through unchanged.
func toChatTools(tools []interface{}) []interface{} {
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
		if _, ok := tm["function"].(map[string]interface{}); ok {
			out = append(out, t)
			continue
		}
		fn := map[string]interface{}{}
		if name, ok := tm["name"]; ok {
			fn["name"] = name
		}
		if desc, ok := tm["description"]; ok {
			fn["description"] = desc
		}
		if params, ok := tm["parameters"]; ok {
			fn["parameters"] = params
		}
		out = append(out, map[string]interface{}{"type": "function", "function": fn})
	}
	return out
}

// buildFreeLaneChatRequest returns a copy of req shaped for the free-tier gate:
// the harness system prompt prepended (unless a forwarded body already carries
// it; caller system messages are preserved after it), harness tools filled when
// the caller sent none, and stream forced true upstream (the caller's
// non-streaming intent is honored later by collapsing the SSE stream).
func buildFreeLaneChatRequest(req *providers.ChatRequest, harness harnessConfig) *providers.ChatRequest {
	out := *req
	out.Messages = append([]providers.ChatMessage(nil), req.Messages...)

	// The free-tier gate requires the CLI harness prompt on every request, even
	// when the caller supplied its own system message. Prepend it unless a
	// forwarded body already carries it; the caller's own system message is kept.
	if prompt := strings.TrimSpace(harness.prompt); prompt != "" && !harnessPromptPresent(out.Messages, prompt) {
		out.Messages = append([]providers.ChatMessage{{Role: "system", Content: prompt}}, out.Messages...)
	}
	if len(out.Tools) == 0 && len(harness.tools) > 0 {
		out.Tools = toChatTools(harness.tools)
	}
	out.Stream = true
	return &out
}

// freeLaneChatPayload marshals the gate-shaped body for a free chat request.
func freeLaneChatPayload(req *providers.ChatRequest, harness harnessConfig) ([]byte, error) {
	return json.Marshal(buildFreeLaneChatRequest(req, harness))
}

// chatToolCall accumulates streamed tool-call fragments by output index.
type chatToolCall struct {
	id        string
	name      string
	arguments strings.Builder
}

// chatCompletionFromSSE collects a chat-completions SSE stream into a single
// chat.completion JSON object, so a non-streaming caller sees a normal response
// while upstream still receives stream=true (the free-tier gate).
func chatCompletionFromSSE(r io.Reader, model string) ([]byte, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var (
		content   strings.Builder
		reasoning strings.Builder
		finish    string
		chunkID   string
		created   int
		usage     map[string]interface{}
		byIndex   = map[int]*chatToolCall{}
	)

	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if data != "" && data != "[DONE]" {
				var ev map[string]interface{}
				if json.Unmarshal([]byte(data), &ev) == nil {
					if id, ok := ev["id"].(string); ok && id != "" {
						chunkID = id
					}
					if c, ok := ev["created"].(float64); ok && c > 0 {
						created = int(c)
					}
					if u, ok := ev["usage"].(map[string]interface{}); ok && len(u) > 0 {
						usage = u
					}
					if choices, ok := ev["choices"].([]interface{}); ok && len(choices) > 0 {
						if ch, ok := choices[0].(map[string]interface{}); ok {
							if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
								finish = fr
							}
							if d, ok := ch["delta"].(map[string]interface{}); ok {
								collectChatDelta(d, &content, &reasoning, byIndex)
							}
						}
					}
				}
			}
		}
		if len(line) == 0 && err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if err != nil {
			break
		}
	}

	if created == 0 {
		created = int(time.Now().Unix())
	}
	if chunkID == "" {
		chunkID = fmt.Sprintf("chatcmpl-%d", created)
	}
	if finish == "" {
		if len(byIndex) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}

	message := map[string]interface{}{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(byIndex) > 0 {
		idxs := make([]int, 0, len(byIndex))
		for idx := range byIndex {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		tcs := make([]map[string]interface{}, 0, len(idxs))
		for _, idx := range idxs {
			c := byIndex[idx]
			tcs = append(tcs, map[string]interface{}{
				"id":   c.id,
				"type": "function",
				"function": map[string]interface{}{
					"name":      c.name,
					"arguments": c.arguments.String(),
				},
			})
		}
		message["tool_calls"] = tcs
	}

	out := map[string]interface{}{
		"id":      chunkID,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []map[string]interface{}{{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
	}
	if usage != nil {
		out["usage"] = usage
	}
	return json.Marshal(out)
}

// collectChatDelta folds one streamed chunk delta into the accumulated
// content/reasoning/tool calls.
func collectChatDelta(delta map[string]interface{}, content, reasoning *strings.Builder, byIndex map[int]*chatToolCall) {
	if c, ok := delta["content"].(string); ok {
		content.WriteString(c)
	}
	if r, ok := delta["reasoning_content"].(string); ok {
		reasoning.WriteString(r)
	}
	tcs, ok := delta["tool_calls"].([]interface{})
	if !ok {
		return
	}
	for _, raw := range tcs {
		tc, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		idx := len(byIndex)
		if v, ok := tc["index"].(float64); ok {
			idx = int(v)
		}
		call, ok := byIndex[idx]
		if !ok {
			call = &chatToolCall{}
			byIndex[idx] = call
		}
		if id, ok := tc["id"].(string); ok && id != "" {
			call.id = id
		}
		if fn, ok := tc["function"].(map[string]interface{}); ok {
			if name, ok := fn["name"].(string); ok && name != "" {
				call.name = name
			}
			if args, ok := fn["arguments"].(string); ok {
				call.arguments.WriteString(args)
			}
		}
	}
}
