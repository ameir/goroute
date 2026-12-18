package openai

// Command Code /alpha/generate fallback.
//
// The documented /provider/v1/chat/completions endpoint answers 403 for Go-plan
// accounts (no Provider API access) and 404 for CLI-only models. Command Code's
// official CLI uses a different endpoint, /alpha/generate, with a bespoke CLI
// envelope and a distinct SSE event schema. This file rebuilds the request in
// that CLI shape and translates the alpha event stream back into OpenAI
// chat-completion chunks, ported from OmniRoute's open-sse/executors/commandCode.ts.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// commandCodeVersion is the CLI version stamped on /alpha/generate requests.
// It is the current Command Code CLI version (1.100.0), kept in sync with
// oauth.CommandCodeVersion in pkg/oauth/commandcode_validate.go. The gateway
// rejects versions below 1.96.0 with 403 upgrade_required (a floor rule, not
// the current stamp), and additionally requires User-Agent: cli (see
// ccCLIHeaders).
const commandCodeVersion = "1.100.0"

// ccAlphaDebug enables per-event alpha stream logging (non-delta events:
// start/tool-call/finish/error/unknown types with raw finishReason). Off by
// default; set GOROUTE_CC_ALPHA_DEBUG=1 when diagnosing stream translation.
var ccAlphaDebug = os.Getenv("GOROUTE_CC_ALPHA_DEBUG") != ""

// commandCodeMaxOutputTokens is the CLI gateway's max_tokens ceiling.
const commandCodeMaxOutputTokens = 200_000

// Muse budget floor lives in providers.MuseMinOutputTokens (applied
// globally in the translator sanitizer) and is re-applied here so direct
// provider calls that bypass the sanitizer are covered too.

func ccRandomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ccSessionID derives a conversation-stable UUID hash, also used as the
// envelope threadId. Same conversation + tenant ⇒ same id. The real CLI uses a
// random sess_<16hex> shape instead; keeping our stable hash is deliberate so
// retries on one conversation keep the same identity.
func ccSessionID(tenantKey, system string, messages []interface{}) string {
	firstUser := ""
	for _, m := range messages {
		if mm, ok := m.(map[string]interface{}); ok {
			if r, _ := mm["role"].(string); r == "user" {
				b, _ := json.Marshal(mm["content"])
				firstUser = string(b)
				break
			}
		}
	}
	prefix := system + "\x00" + firstUser
	sum := sha256.Sum256([]byte("omniroute:commandcode:prefix\x00" + tenantKey + "\x00" + prefix))
	d := sum[:16]
	b := make([]byte, 16)
	copy(b, d)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// x-session-id carries the session value: it is the literal SESSION_ID constant
// of the real CLI (Xw in ~/.local/lib/node_modules/command-code/dist/cli.mjs,
// version 1.100.0). CommandCode-Session-Id is NOT sent: grep of that CLI bundle
// finds zero occurrences, so matching the CLI means omitting it entirely.
// See https://commandcode.ai/docs/provider#headers-accepted for the provider
// header docs. No x-co-flag in 1.100.0.
// x-project-slug is a fixed "pi-cc" identity here; the real CLI slugifies the
// full cwd path, which we deliberately do not mimic to avoid per-machine churn.
func ccCLIHeaders(apiKey, sessionID string) map[string]string {
	return map[string]string{
		"Content-Type":           "application/json",
		"User-Agent":             "cli",
		"Authorization":          "Bearer " + apiKey,
		"x-command-code-version": commandCodeVersion,
		"x-cli-environment":      "production",
		"x-cli-surface":          "cli",
		"x-project-slug":         "pi-cc",
		"x-taste-learning":       "false",
		"x-session-id":           sessionID,
	}
}

// ccContentText flattens a content value (string or text-part array) to text.
func ccContentText(content interface{}) string {
	switch v := content.(type) {
	case string:
		return v
	case []interface{}:
		var parts []string
		for _, p := range v {
			if pm, ok := p.(map[string]interface{}); ok {
				if t, ok := pm["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func ccRecordOrEmpty(v interface{}) map[string]interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		return m
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		var m map[string]interface{}
		if json.Unmarshal([]byte(s), &m) == nil && m != nil {
			return m
		}
	}
	return map[string]interface{}{}
}

func ccArgsString(v interface{}) string {
	if m, ok := v.(map[string]interface{}); ok {
		b, _ := json.Marshal(m)
		return string(b)
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		var m map[string]interface{}
		if json.Unmarshal([]byte(s), &m) == nil {
			return s
		}
	}
	return "{}"
}

// ccBuildCLIBody converts an OpenAI chat request into the Command Code CLI
// envelope. Returns the envelope and the system text (for session hashing).
func ccBuildCLIBody(model string, req *chatLike) map[string]interface{} {
	systemParts := []string{}
	var msgs = make([]interface{}, 0, len(req.Messages))

	// First pass: paired tool-call ids and their names/args.
	callNames := map[string]string{}
	callArgs := map[string]string{}
	callIDs := map[string]bool{}
	resultIDs := map[string]bool{}
	for _, m := range req.Messages {
		role, _ := m["role"].(string)
		if role == "assistant" {
			for _, tc := range asArr(m["tool_calls"]) {
				tcm, _ := tc.(map[string]interface{})
				id, _ := tcm["id"].(string)
				if id == "" {
					continue
				}
				callIDs[id] = true
				fn, _ := tcm["function"].(map[string]interface{})
				if n, _ := fn["name"].(string); n != "" {
					callNames[id] = n
				}
				callArgs[id] = ccArgsString(fn["arguments"])
			}
		} else if role == "tool" {
			if id, _ := m["tool_call_id"].(string); id != "" {
				resultIDs[id] = true
			}
		}
	}

	for _, m := range req.Messages {
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer":
			if t := ccContentText(m["content"]); t != "" {
				systemParts = append(systemParts, t)
			}
		case "user":
			msgs = append(msgs, map[string]interface{}{"role": "user", "content": ccContentText(m["content"])})
		case "assistant":
			var parts []interface{}
			if t := ccContentText(m["content"]); t != "" {
				parts = append(parts, map[string]interface{}{"type": "text", "text": t})
			}
			for _, tc := range asArr(m["tool_calls"]) {
				tcm, _ := tc.(map[string]interface{})
				id, _ := tcm["id"].(string)
				if id == "" || !resultIDs[id] {
					continue
				}
				fn, _ := tcm["function"].(map[string]interface{})
				name, _ := fn["name"].(string)
				if name == "" {
					name = "unknown"
				}
				parts = append(parts, map[string]interface{}{
					"type":       "tool-call",
					"toolCallId": id,
					"toolName":   name,
					"input":      ccRecordOrEmpty(fn["arguments"]),
					"arguments":  ccArgsString(fn["arguments"]),
				})
			}
			if len(parts) > 0 {
				msgs = append(msgs, map[string]interface{}{"role": "assistant", "content": parts})
			}
		case "tool":
			id, _ := m["tool_call_id"].(string)
			if id == "" || !callIDs[id] {
				continue
			}
			name, _ := m["name"].(string)
			if name == "" {
				name = callNames[id]
			}
			if name == "" {
				name = "unknown"
			}
			msgs = append(msgs, map[string]interface{}{
				"role": "tool",
				"content": []interface{}{map[string]interface{}{
					"type":       "tool-result",
					"toolCallId": id,
					"toolName":   name,
					"arguments":  callArgsOr(callArgs, id),
					"output":     map[string]interface{}{"type": "text", "value": ccContentText(m["content"])},
				}},
			})
		}
	}

	var tools = make([]interface{}, 0, len(req.Tools))
	for _, t := range req.Tools {
		tm, _ := t.(map[string]interface{})
		fn, _ := tm["function"].(map[string]interface{})
		if fn == nil {
			fn = tm
		}
		name, _ := fn["name"].(string)
		desc, _ := fn["description"].(string)
		params := fn["parameters"]
		if params == nil {
			params = map[string]interface{}{}
		}
		tools = append(tools, map[string]interface{}{
			"type":         "function",
			"name":         name,
			"description":  desc,
			"input_schema": params,
		})
	}

	system := strings.Join(systemParts, "\n\n")
	params := map[string]interface{}{
		"model":    model,
		"messages": msgs,
		"tools":    tools,
		"system":   system,
		"stream":   true,
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		mt := *req.MaxTokens
		if mt > commandCodeMaxOutputTokens {
			mt = commandCodeMaxOutputTokens
		}
		if providers.IsMuseModel(model) && mt < providers.MuseMinOutputTokens {
			mt = providers.MuseMinOutputTokens
		}
		params["max_tokens"] = mt
	}
	// Reasoning controls pass through to the alpha params (OmniRoute parity:
	// COMMAND_CODE_PASSTHROUGH_FIELDS). Without this the gateway default
	// effort applies and hidden reasoning can burn an outsized budget.
	if req.ReasoningEffort != "" {
		params["reasoning_effort"] = req.ReasoningEffort
	}
	if req.Thinking != nil {
		params["thinking"] = req.Thinking
	}

	return map[string]interface{}{
		"config": map[string]interface{}{
			"workingDir":    "/workspace",
			"date":          time.Now().UTC().Format("2006-01-02"),
			"environment":   "external",
			"structure":     []interface{}{},
			"isGitRepo":     false,
			"currentBranch": "",
			"mainBranch":    "",
			"gitStatus":     "",
			"recentCommits": []interface{}{},
		},
		"memory":         "",
		"taste":          "",
		"skills":         "",
		"permissionMode": "standard",
		"params":         params,
	}
}

func callArgsOr(m map[string]string, id string) string {
	if v, ok := m[id]; ok {
		return v
	}
	return "{}"
}

func asArr(v interface{}) []interface{} {
	if a, ok := v.([]interface{}); ok {
		return a
	}
	return nil
}

// chatLike is the subset of ChatRequest the CLI body builder needs, so this
// converter stays decoupled from the providers package types.
type chatLike struct {
	Messages        []map[string]interface{}
	Tools           []interface{}
	MaxTokens       *int
	ReasoningEffort string
	Thinking        interface{}
}

func ccBuildChatLike(req ChatRequestView) *chatLike {
	cl := &chatLike{MaxTokens: req.MaxTokens, ReasoningEffort: req.ReasoningEffort, Thinking: req.Thinking}
	// Clients send max_tokens or max_completion_tokens; normalize here too
	// (the translator does the same on the router path) so direct provider
	// calls don't silently drop the client's budget.
	if cl.MaxTokens == nil && req.MaxCompletionTokens != nil {
		cl.MaxTokens = req.MaxCompletionTokens
	}
	for _, m := range req.Messages {
		cl.Messages = append(cl.Messages, m)
	}
	cl.Tools = req.Tools
	return cl
}

// ChatRequestView mirrors the fields of providers.ChatRequest used here.
type ChatRequestView struct {
	Messages            []map[string]interface{}
	Tools               []interface{}
	MaxTokens           *int
	MaxCompletionTokens *int
	ReasoningEffort     string
	Thinking            interface{}
}

// ── Alpha stream translation ────────────────────────────────────────────────

type ccAggState struct {
	content      strings.Builder
	reasoning    strings.Builder
	toolCalls    []map[string]interface{}
	finishReason string
	usage        map[string]interface{}
}

func ccMapFinish(reason interface{}) string {
	switch reason {
	case "tool-calls", "tool_calls", "toolUse":
		return "tool_calls"
	case "content-filter", "content_filter":
		return "content_filter"
	case "length", "max_tokens", "max-tokens", "max_output_tokens":
		return "length"
	}
	return "stop"
}

func ccChunk(id, model string, delta map[string]interface{}, finish interface{}) []byte {
	ev := map[string]interface{}{
		"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
		"choices": []interface{}{map[string]interface{}{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	b, _ := json.Marshal(ev)
	return []byte("data: " + string(b) + "\n\n")
}

func ccParseLine(line string) map[string]interface{} {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, ":") || strings.HasPrefix(s, "event:") {
		return nil
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, "data:"))
	if s == "" || s == "[DONE]" {
		return nil
	}
	var m map[string]interface{}
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	return m
}

func ccUsage(usage map[string]interface{}) map[string]interface{} {
	if usage == nil {
		return nil
	}
	num := func(keys ...string) (float64, bool) {
		for _, k := range keys {
			if f, ok := usage[k].(float64); ok {
				return f, true
			}
		}
		return 0, false
	}
	prompt, _ := num("inputTokens", "input_tokens", "promptTokens", "prompt_tokens")
	completion, _ := num("outputTokens", "output_tokens", "completionTokens", "completion_tokens")
	total, ok := num("totalTokens", "total_tokens")
	if !ok {
		total = prompt + completion
	}
	return map[string]interface{}{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      total,
	}
}

// ccStreamErrorBody renders the JSON error body returned for a
// pre-content alpha stream failure, mirroring opencodecli's
// streamErrorBody: {"error":{"message":...,"type":"upstream_error","code":N}}.
func ccStreamErrorBody(status int, msg string) []byte {
	if status == 0 {
		status = http.StatusBadGateway
	}
	if msg == "" {
		msg = "upstream error"
	}
	b, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{"message": msg, "type": "upstream_error", "code": status},
	})
	return b
}

// ccAlphaErrorMessage extracts the message from an alpha error event.
func ccAlphaErrorMessage(ev map[string]interface{}) string {
	if em, ok := ev["error"].(map[string]interface{}); ok {
		if s, _ := em["message"].(string); s != "" {
			return s
		}
	}
	return "Command Code stream error"
}

// ccEventCommits reports whether an alpha event is meaningful content
// that commits the HTTP 200: a non-empty text/reasoning delta, a
// tool-call, or a finish event.
func ccEventCommits(ev map[string]interface{}) bool {
	switch ev["type"] {
	case "text-delta", "reasoning-delta":
		t, _ := ev["text"].(string)
		return t != ""
	case "tool-call", "finish":
		return true
	}
	return false
}

// ccAlphaStreamError is returned by ccAggregateJSON when the alpha
// stream's error event arrived before any content/finish.
type ccAlphaStreamError struct {
	msg string
}

func (e *ccAlphaStreamError) Error() string {
	return "commandcode alpha stream error: " + e.msg
}

// ccPrependReadCloser replays already-read buffered lines ahead of the
// live upstream body and closes the upstream body.
type ccPrependReadCloser struct {
	io.Reader
	closer io.Closer
}

func (c *ccPrependReadCloser) Close() error { return c.closer.Close() }

// ccPreContentFailure describes a stream that ended before any
// committing event. err is non-nil only when ctx was cancelled/expired,
// in which case the caller returns it directly.
type ccPreContentFailure struct {
	msg string
	err error
}

// ccGateAlphaStream defers committing the HTTP 200 until the first
// meaningful alpha event (see ccEventCommits), mirroring opencodecli's
// streamGate. Unlike opencodecli's shared event subscription, the alpha
// body is a plain HTTP response, so the gate is a synchronous pre-read:
// lines up to and including the first committing event are buffered and
// replayed ahead of the live body (via the same bufio.Reader, so no
// read-ahead bytes are lost). An error event, EOF, or read error before
// any commit closes the body and reports a pre-content failure, so the
// caller can return a non-2xx JSON error the router fails over on
// instead of an in-band finish_reason=error chunk. No goroutine or pipe
// is started yet, so there is nothing to leak and no reader to deadlock
// against; ctx cancellation aborts the read through the request ctx.
func ccGateAlphaStream(ctx context.Context, body io.ReadCloser, model string) (io.ReadCloser, *ccPreContentFailure) {
	br := bufio.NewReaderSize(body, 64*1024)
	var buffered bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			buffered.WriteString(line)
			if ev := ccParseLine(line); ev != nil {
				if ev["type"] == "error" {
					msg := ccAlphaErrorMessage(ev)
					log.Printf("[openai] commandcode alpha stream error for %s: %s", model, msg)
					body.Close()
					return nil, &ccPreContentFailure{msg: "commandcode alpha stream error: " + msg}
				}
				if ccEventCommits(ev) {
					return &ccPrependReadCloser{
						Reader: io.MultiReader(bytes.NewReader(buffered.Bytes()), br),
						closer: body,
					}, nil
				}
			}
		}
		if err != nil {
			body.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, &ccPreContentFailure{err: ctxErr}
			}
			if errors.Is(err, io.EOF) {
				return nil, &ccPreContentFailure{msg: "commandcode alpha stream ended before any content"}
			}
			return nil, &ccPreContentFailure{msg: fmt.Sprintf("commandcode alpha stream read error: %v", err)}
		}
	}
}

// ccDoAlpha posts one /alpha/generate request with the CLI envelope.
func (p *Provider) ccDoAlpha(ctx context.Context, envelope map[string]interface{}, apiKey, sessionID, baseURL string) (*http.Response, error) {
	body, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ccRoot(baseURL)+"/alpha/generate", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range ccCLIHeaders(apiKey, sessionID) {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	return p.client.Do(httpReq)
}

// commandCodeAlpha issues the request to /alpha/generate and returns a
// translated stream (OpenAI chat chunks) or aggregated JSON.
func (p *Provider) commandCodeAlpha(ctx context.Context, req *providers.ChatRequest, apiKey, baseURL string) (io.ReadCloser, bool, int, error) {
	view := ccBuildChatLike(ChatRequestView{
		Messages:            chatMessagesAsMaps(req.Messages),
		Tools:               req.Tools,
		MaxTokens:           req.MaxTokens,
		MaxCompletionTokens: req.MaxCompletionTokens,
		ReasoningEffort:     req.ReasoningEffort,
		Thinking:            req.Thinking,
	})
	envelope := ccBuildCLIBody(req.Model, view)
	params, _ := envelope["params"].(map[string]interface{})
	system, _ := params["system"].(string)
	msgs, _ := params["messages"].([]interface{})
	sessionID := ccSessionID(apiKey, system, msgs)
	envelope["threadId"] = sessionID

	resp, err := p.ccDoAlpha(ctx, envelope, apiKey, sessionID, baseURL)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Body, false, resp.StatusCode, nil
	}

	if req.Stream {
		// Narration-stop continuation: Muse models sometimes end a
		// tools-enabled turn with an action announcement ("Verifying X
		// now.") and finish=stop without emitting any tool call, leaving
		// the client idle mid-task. When that happens, seamlessly continue
		// generation in the same stream (see ccTranslateStream).
		var next func(contentSoFar string) (io.ReadCloser, error)
		if len(req.Tools) > 0 {
			next = func(contentSoFar string) (io.ReadCloser, error) {
				log.Printf("[cc-alpha] narration-stop continuation for %s (%d chars, no tool calls)", req.Model, len(contentSoFar))
				contReq := *req
				msgs := append(append([]providers.ChatMessage{}, req.Messages...),
					providers.ChatMessage{Role: "assistant", Content: contentSoFar},
					providers.ChatMessage{Role: "user", Content: "Continue the task you just announced. Execute it now using tool calls; do not merely narrate. If the announced work is already complete, give a brief final summary and stop."})
				contReq.Messages = msgs
				view2 := ccBuildChatLike(ChatRequestView{
					Messages:            chatMessagesAsMaps(msgs),
					Tools:               contReq.Tools,
					MaxTokens:           contReq.MaxTokens,
					MaxCompletionTokens: contReq.MaxCompletionTokens,
					ReasoningEffort:     contReq.ReasoningEffort,
					Thinking:            contReq.Thinking,
				})
				env2 := ccBuildCLIBody(contReq.Model, view2)
				params2, _ := env2["params"].(map[string]interface{})
				system2, _ := params2["system"].(string)
				msgs2, _ := params2["messages"].([]interface{})
				sid2 := ccSessionID(apiKey, system2, msgs2)
				env2["threadId"] = sid2
				resp2, err := p.ccDoAlpha(ctx, env2, apiKey, sid2, baseURL)
				if err != nil {
					return nil, err
				}
				if resp2.StatusCode < 200 || resp2.StatusCode >= 300 {
					io.Copy(io.Discard, io.LimitReader(resp2.Body, 512))
					resp2.Body.Close()
					return nil, fmt.Errorf("alpha continuation status %d", resp2.StatusCode)
				}
				return resp2.Body, nil
			}
		}
		// Commit-on-first-content gate (see ccGateAlphaStream): a
		// pre-content error/EOF returns a 502 JSON error body the
		// router fails over on, instead of a 200 stream whose first
		// chunk is finish_reason=error (which interrupts clients).
		gated, failure := ccGateAlphaStream(ctx, resp.Body, req.Model)
		if failure != nil {
			if failure.err != nil {
				return nil, false, http.StatusBadGateway, failure.err
			}
			return io.NopCloser(bytes.NewReader(ccStreamErrorBody(http.StatusBadGateway, failure.msg))), false, http.StatusBadGateway, nil
		}
		return ccTranslateStream(gated, req.Model, next), true, http.StatusOK, nil
	}
	defer resp.Body.Close()
	out, err := ccAggregateJSON(resp.Body, req.Model)
	if err != nil {
		var streamErr *ccAlphaStreamError
		if errors.As(err, &streamErr) {
			return io.NopCloser(bytes.NewReader(ccStreamErrorBody(http.StatusBadGateway, streamErr.Error()))), false, http.StatusBadGateway, nil
		}
		return nil, false, http.StatusBadGateway, err
	}
	return io.NopCloser(bytes.NewReader(out)), false, http.StatusOK, nil
}

func chatMessagesAsMaps(msgs []providers.ChatMessage) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(msgs))
	for _, m := range msgs {
		mm := map[string]interface{}{"role": m.Role, "content": m.Content}
		if m.Name != "" {
			mm["name"] = m.Name
		}
		if m.ToolCallID != "" {
			mm["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			mm["tool_calls"] = m.ToolCalls
		}
		out = append(out, mm)
	}
	return out
}

// ccMaxContinuations bounds narration-stop continuations per response.
const ccMaxContinuations = 2

var ccNarrationRE = regexp.MustCompile(`(?i)\b(verifying|checking|spot-checking|inspecting|reading|running|searching|extracting|confirming|validating|reviewing|resuming|continuing|proceeding)\b|\b(i'll|i will|let me)\b|\bnow\s*:?\s*$|:\s*$`)

// ccShouldContinueNarration reports whether a finished alpha response looks
// like action narration that stopped without tool calls ("Verifying X now.",
// "Spot-checking the remaining lines...") rather than a completed answer.
// Only short responses qualify: long reports that happen to end with a
// gerund are treated as complete.
func ccShouldContinueNarration(text string, toolCalls int) bool {
	if toolCalls > 0 {
		return false
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 3000 {
		return false
	}
	last := ccLastSentence(text)
	last = strings.TrimRight(last, " \t.!?…")
	return ccNarrationRE.MatchString(strings.TrimSpace(last))
}

// ccLastSentence returns the final sentence of s. A terminator only counts
// as a sentence boundary when followed by whitespace or end-of-text, so
// periods inside file names (MODERATION_SYSTEM.md, models.dart:2915) do not
// truncate the sentence.
func ccLastSentence(s string) string {
	r := []rune(s)
	last := 0
	for i, ch := range r {
		boundary := false
		if ch == '\n' {
			boundary = true
		} else if ch == '.' || ch == '!' || ch == '?' {
			if i+1 >= len(r) || r[i+1] == ' ' || r[i+1] == '\t' || r[i+1] == '\n' {
				boundary = true
			}
		}
		// Only advance when a non-terminator remainder exists, so a final
		// terminator does not yield an empty last sentence.
		if boundary && strings.TrimRight(string(r[i+1:]), " \t\r\n.!?…") != "" {
			last = i + 1
		}
	}
	return strings.TrimSpace(string(r[last:]))
}

// ccTranslateStream rewrites alpha SSE events into OpenAI chat chunks. When
// next is non-nil, a tools-enabled response that stops after an action
// announcement with zero tool calls is continued (up to ccMaxContinuations
// times) by streaming a follow-up alpha response into the same client
// stream; the intermediate finish is suppressed.
func ccTranslateStream(r io.ReadCloser, model string, next func(contentSoFar string) (io.ReadCloser, error)) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		id := "chatcmpl-" + ccRandomUUID()
		sentRole := false
		sentContent := false
		done := false // final finish/error emitted
		segDone := false
		segment := 0
		var state ccAggState
		toolIndex := 0
		effText := func() string {
			if state.content.Len() > 0 {
				return state.content.String()
			}
			return state.reasoning.String()
		}

		emit := func(ev map[string]interface{}) {
			if ev == nil || segDone {
				return
			}
			// Capture usage before the switch so a usage payload riding on
			// the finish event itself is included in the usage chunk.
			if u := ev["usage"]; u != nil {
				if um, ok := u.(map[string]interface{}); ok {
					state.usage = um
				}
			}
			if ccAlphaDebug {
				if typ, _ := ev["type"].(string); typ != "text-delta" && typ != "reasoning-delta" {
					keys := make([]string, 0, len(ev))
					for k := range ev {
						keys = append(keys, k)
					}
					log.Printf("[cc-alpha] model=%s type=%q finishReason=%v keys=%v", model, typ, ev["finishReason"], keys)
					if typ == "finish" || typ == "finish-step" || typ == "provider-metadata" {
						raw, _ := json.Marshal(ev)
						if len(raw) > 1500 {
							raw = raw[:1500]
						}
						log.Printf("[cc-alpha] payload %s", string(raw))
					}
				}
			}
			if !sentRole {
				sentRole = true
				pw.Write(ccChunk(id, model, map[string]interface{}{"role": "assistant"}, nil))
			}
			switch ev["type"] {
			case "text-delta":
				if t, _ := ev["text"].(string); t != "" {
					sentContent = true
					state.content.WriteString(t)
					pw.Write(ccChunk(id, model, map[string]interface{}{"content": t}, nil))
				}
			case "reasoning-delta":
				if t, _ := ev["text"].(string); t != "" {
					state.reasoning.WriteString(t)
					pw.Write(ccChunk(id, model, map[string]interface{}{"reasoning_content": t}, nil))
				}
			case "tool-call":
				args := ccRecordOrEmpty(firstNonNil(ev["input"], ev["args"], ev["arguments"]))
				abs, _ := json.Marshal(args)
				callID, _ := ev["toolCallId"].(string)
				if callID == "" {
					callID, _ = ev["id"].(string)
				}
				if callID == "" {
					callID = ccRandomUUID()
				}
				name, _ := ev["toolName"].(string)
				if name == "" {
					name, _ = ev["name"].(string)
				}
				pw.Write(ccChunk(id, model, map[string]interface{}{"tool_calls": []interface{}{map[string]interface{}{
					"index": toolIndex, "id": callID, "type": "function",
					"function": map[string]interface{}{"name": name, "arguments": string(abs)},
				}}}, nil))
				toolIndex++
			case "finish":
				state.finishReason = ccMapFinish(ev["finishReason"])
				segDone = true
			case "error":
				// Content was already committed before this event
				// (pre-content errors never reach the translator —
				// see ccGateAlphaStream), so the failure can only be
				// signalled in-band.
				msg := ccAlphaErrorMessage(ev)
				log.Printf("[openai] commandcode alpha stream error for %s: %s", model, msg)
				pw.Write(ccChunk(id, model, map[string]interface{}{}, "error"))
				pw.Write([]byte("data: [DONE]\n\n"))
				done = true
				segDone = true
			}
		}

		cur := r
		for {
			segDone = false
			state.usage = nil
			reader := bufio.NewReaderSize(cur, 64*1024)
			for {
				line, err := reader.ReadString('\n')
				if len(line) > 0 {
					emit(ccParseLine(line))
				}
				if segDone || err != nil {
					break
				}
			}
			cur.Close()
			if done {
				break
			}
			if segDone && next != nil && segment < ccMaxContinuations &&
				state.finishReason == "stop" && toolIndex == 0 && ccShouldContinueNarration(effText(), toolIndex) {
				nr, err := next(effText())
				if err == nil {
					cur = nr
					segment++
					state.finishReason = ""
					continue
				}
				log.Printf("[cc-alpha] continuation for %s failed: %v", model, err)
			}
			break
		}

		if !done {
			if !sentRole {
				pw.Write(ccChunk(id, model, map[string]interface{}{"role": "assistant"}, nil))
			}
			if state.content.Len() == 0 && !sentContent && state.reasoning.Len() > 0 && toolIndex == 0 {
				pw.Write(ccChunk(id, model, map[string]interface{}{"content": state.reasoning.String()}, nil))
			}
			finish := state.finishReason
			if finish == "" {
				// No finish event arrived. If output was already sent the
				// upstream stream was cut — surface that instead of faking a
				// clean stop (OmniRoute STREAM_CUT parity). A stream that
				// never sent output keeps the legacy empty stop (only
				// reachable when the gate committed on a finish/tool-call
				// shape the translator did not accumulate, or a later
				// continuation segment; first-segment pre-content EOF is
				// failed over by ccGateAlphaStream before translation).
				if state.content.Len() > 0 || state.reasoning.Len() > 0 || toolIndex > 0 {
					log.Printf("[openai] commandcode alpha stream cut for %s: ended before finish event after %d content chars", model, state.content.Len())
					finish = "error"
				} else {
					finish = "stop"
				}
			}
			pw.Write(ccChunk(id, model, map[string]interface{}{}, finish))
			if u := ccUsage(state.usage); u != nil {
				b, _ := json.Marshal(map[string]interface{}{
					"id": id, "object": "chat.completion.chunk", "model": model, "usage": u,
					"choices": []interface{}{},
				})
				pw.Write([]byte("data: " + string(b) + "\n\n"))
			}
			pw.Write([]byte("data: [DONE]\n\n"))
		}
	}()
	return pr
}

func firstNonNil(vals ...interface{}) interface{} {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// ccRoot strips the documented /provider/v1 (or /provider) suffix so the CLI
// /alpha path is built from the API root.
func ccRoot(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	base = strings.TrimSuffix(base, "/provider/v1")
	base = strings.TrimSuffix(base, "/provider")
	if base == "" {
		return "https://api.commandcode.ai"
	}
	return base
}

// ccAggregateJSON collects the alpha stream into one chat-completion JSON body.
// An error event that arrives before any content/finish (the streaming
// gate's commit rule) is returned as a *ccAlphaStreamError so the caller
// fails over with a 502 instead of a 200 empty completion. An error after
// content keeps the historical in-band behaviour: the JSON already
// carries finish_reason=error when no finish event arrived.
func ccAggregateJSON(r io.Reader, model string) ([]byte, error) {
	var state ccAggState
	var preContentErr string
	hasOutput := func() bool {
		return state.content.Len() > 0 || state.reasoning.Len() > 0 || len(state.toolCalls) > 0 || state.finishReason != ""
	}
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			if ev := ccParseLine(line); ev != nil {
				switch ev["type"] {
				case "text-delta":
					if t, _ := ev["text"].(string); t != "" {
						state.content.WriteString(t)
					}
				case "reasoning-delta":
					if t, _ := ev["text"].(string); t != "" {
						state.reasoning.WriteString(t)
					}
				case "tool-call":
					args := ccRecordOrEmpty(firstNonNil(ev["input"], ev["args"], ev["arguments"]))
					abs, _ := json.Marshal(args)
					callID, _ := ev["toolCallId"].(string)
					name, _ := ev["toolName"].(string)
					state.toolCalls = append(state.toolCalls, map[string]interface{}{
						"id": callID, "type": "function",
						"function": map[string]interface{}{"name": name, "arguments": string(abs)},
					})
				case "finish":
					state.finishReason = ccMapFinish(ev["finishReason"])
				case "error":
					// After a finish the streaming translator ignores
					// trailing events; mirror that here.
					if state.finishReason == "" {
						msg := ccAlphaErrorMessage(ev)
						log.Printf("[openai] commandcode alpha stream error for %s: %s", model, msg)
						if preContentErr == "" && !hasOutput() {
							preContentErr = msg
						}
					}
				}
				if u, ok := ev["usage"].(map[string]interface{}); ok {
					state.usage = u
				}
			}
		}
		if err != nil {
			break
		}
	}
	if preContentErr != "" {
		return nil, &ccAlphaStreamError{msg: preContentErr}
	}
	content := state.content.String()
	msg := map[string]interface{}{"role": "assistant", "content": content}
	if content == "" && state.reasoning.Len() > 0 && len(state.toolCalls) == 0 {
		msg["content"] = state.reasoning.String()
	}
	if state.reasoning.Len() > 0 {
		msg["reasoning_content"] = state.reasoning.String()
	}
	if len(state.toolCalls) > 0 {
		msg["tool_calls"] = state.toolCalls
	}
	finish := state.finishReason
	if finish == "" {
		if state.content.Len() > 0 || state.reasoning.Len() > 0 || len(state.toolCalls) > 0 {
			log.Printf("[openai] commandcode alpha stream cut for %s: ended before finish event after %d content chars", model, state.content.Len())
			finish = "error"
		} else {
			finish = "stop"
		}
	}
	payload := map[string]interface{}{
		"id": "chatcmpl-" + ccRandomUUID(), "object": "chat.completion", "created": time.Now().Unix(),
		"model":   model,
		"choices": []interface{}{map[string]interface{}{"index": 0, "message": msg, "finish_reason": finish}},
	}
	if u := ccUsage(state.usage); u != nil {
		payload["usage"] = u
	}
	return json.Marshal(payload)
}
