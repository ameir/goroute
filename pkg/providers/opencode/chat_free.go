package opencode

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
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
// {"type":"function","function":{"name","description","parameters","strict"}}.
// The harness stores tools in the flat Responses form ({"type":"function",
// "name":...}); definitions already in chat form are passed through unchanged.
// Standard function fields are preserved when present (including an explicit
// "strict":false, which the captured CLI tools carry).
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
		if strict, ok := tm["strict"]; ok {
			fn["strict"] = strict
		}
		typ := "function"
		if tv, ok := tm["type"].(string); ok && tv != "" {
			typ = tv
		}
		out = append(out, map[string]interface{}{"type": typ, "function": fn})
	}
	return out
}

// toolNameOf reads a tool's name from either the flat Responses form
// ({name}) or the chat form ({function:{name}}).
func toolNameOf(t interface{}) string {
	tm, ok := t.(map[string]interface{})
	if !ok {
		return ""
	}
	if fn, ok := tm["function"].(map[string]interface{}); ok {
		if name, _ := fn["name"].(string); strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name)
		}
	}
	if name, _ := tm["name"].(string); strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return ""
}

// mergeHarnessTools merges harness tool definitions into the caller's
// tool list on the free lane. The free-tier gate requires the CLI's
// own tool definitions (read/shell/glob/grep/... in our harness) to be
// present even when the caller supplied its own tools — keeping only
// caller tools trips the gate. Caller tools keep their position; a
// harness tool with the same name replaces the caller's definition in
// place so the wire carries exactly one gate-satisfying definition of
// that name; harness tools the caller did not declare are appended.
// Returns the merged list and the appended tool names (for the
// placeholder note in appendPlaceholderToolNote).
func mergeHarnessTools(caller, harness []interface{}) ([]interface{}, []string) {
	if len(harness) == 0 {
		return caller, nil
	}
	out := append([]interface{}(nil), caller...)
	index := make(map[string]int, len(out))
	for i, t := range out {
		if name := toolNameOf(t); name != "" {
			if _, dup := index[name]; !dup {
				index[name] = i
			}
		}
	}
	var appended []string
	for _, ht := range harness {
		name := toolNameOf(ht)
		if name == "" {
			out = append(out, ht)
			continue
		}
		if idx, dup := index[name]; dup {
			out[idx] = ht
			continue
		}
		index[name] = len(out)
		out = append(out, ht)
		appended = append(appended, name)
	}
	return out, appended
}

// placeholderToolNote mirrors 9router's unavailable-tools note: harness
// tools merged alongside caller tools are declarations for the gate,
// not tools the downstream caller executes. Wording matters (9router
// live probes): "not available" made models also refuse the caller's
// own tools; "placeholders ... use the other tools" kept them working.
func placeholderToolNote(appended []string) string {
	quoted := make([]string, len(appended))
	for i, name := range appended {
		quoted[i] = "`" + name + "`"
	}
	if len(quoted) == 1 {
		return "Do not call the " + quoted[0] + " tool; it is a placeholder that does nothing. Use the other tools you have been given instead."
	}
	return "Do not call the " + strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1] + " tools; they are placeholders that do nothing. Use the other tools you have been given instead."
}

// mergeAnonymousStreamOptions preserves caller-supplied stream_options
// keys on the anonymous lane, defaulting include_usage to true only
// when the caller did not specify it — an explicit caller false wins,
// mirroring how caller output budgets beat the anonymous synthesis. The
// caller's map is copied, never mutated. A present-but-null
// include_usage counts as unspecified, and a non-object caller value
// (array, string, number, ...) is treated as unspecified too: both
// get the synthesized {include_usage:true} instead of forwarding an
// invalid stream_options upstream.
func mergeAnonymousStreamOptions(v interface{}) interface{} {
	synthesized := func() interface{} {
		return map[string]interface{}{"include_usage": true}
	}
	if m, ok := v.(map[string]interface{}); ok {
		out := make(map[string]interface{}, len(m)+1)
		for k, val := range m {
			out[k] = val
		}
		if val, present := out["include_usage"]; !present || val == nil {
			out["include_usage"] = true
		}
		return out
	}
	if v == nil {
		return synthesized()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return synthesized()
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return synthesized()
	}
	if val, present := m["include_usage"]; !present || val == nil {
		m["include_usage"] = true
	}
	return m
}

// buildFreeLaneChatRequest returns a copy of req shaped for the free-tier gate:
// the harness system prompt prepended (unless a forwarded body already carries
// it; caller system messages are preserved after it), harness tools merged in
// (filled when the caller sent none; unioned with caller tools otherwise —
// see mergeHarnessTools), and stream forced true upstream (the caller's
// non-streaming intent is honored later by collapsing the SSE stream).
//
// When anonymous (Bearer public), the body also mirrors the genuine CLI's
// anonymous chat shape captured live: stream_options.include_usage, a
// default max_completion_tokens of 65536 (only when the caller set no
// output budget), and no reasoning_effort (the sanitizer's "medium"
// default is not part of the CLI's anonymous request). Caller-supplied
// stream_options keys are preserved (see mergeAnonymousStreamOptions):
// include_usage is defaulted true only when the caller did not specify
// it, mirroring how caller budgets win over the synthesis above.
// Authenticated requests are shaped exactly as before this lane existed.
func buildFreeLaneChatRequest(req *providers.ChatRequest, harness harnessConfig, anonymous bool) *providers.ChatRequest {
	out := *req
	out.Messages = append([]providers.ChatMessage(nil), req.Messages...)

	// The free-tier gate requires the CLI harness prompt on every request, even
	// when the caller supplied its own system message. Prepend it unless a
	// forwarded body already carries it; the caller's own system message is kept.
	if prompt := strings.TrimSpace(harness.prompt); prompt != "" && !harnessPromptPresent(out.Messages, prompt) {
		out.Messages = append([]providers.ChatMessage{{Role: "system", Content: prompt}}, out.Messages...)
	}
	if len(harness.tools) > 0 {
		merged, appended := mergeHarnessTools(out.Tools, toChatTools(harness.tools))
		out.Tools = merged
		// Harness tools appended alongside caller tools are gate
		// placeholders; tell the model so it calls the caller's real
		// tools instead. (With no caller tools the harness set is the
		// functional set and gets no note.)
		if len(req.Tools) > 0 && len(appended) > 0 {
			note := placeholderToolNote(appended)
			for i := range out.Messages {
				role := strings.ToLower(out.Messages[i].Role)
				if role != "system" && role != "developer" {
					continue
				}
				if text, ok := out.Messages[i].Content.(string); ok {
					out.Messages[i].Content = text + "\n\n" + note
				}
				break
			}
		}
	}
	out.Stream = true
	if anonymous {
		out.StreamOptions = mergeAnonymousStreamOptions(out.StreamOptions)
		if out.MaxTokens == nil && out.MaxCompletionTokens == nil {
			v := anonymousMaxCompletionTokens
			out.MaxCompletionTokens = &v
		}
		out.ReasoningEffort = ""
	}
	return &out
}

// freeLaneChatPayload marshals the gate-shaped body for a free chat request.
func freeLaneChatPayload(req *providers.ChatRequest, harness harnessConfig, anonymous bool) ([]byte, error) {
	return json.Marshal(buildFreeLaneChatRequest(req, harness, anonymous))
}

// chatToolCall accumulates streamed tool-call fragments by output index.
type chatToolCall struct {
	index     int
	id        string
	name      string
	arguments strings.Builder
	// dropLogged makes the undeliverable/duplicate drop log lines
	// fire once per call (see logDropOnce).
	dropLogged bool
}

// deliverable reports whether this call may be put on the wire: a
// strict OpenAI client requires id AND function name when creating
// a tool call, so a call missing either is dropped entirely rather
// than emitted as an invalid entry (mirrors the Responses lane).
func (c *chatToolCall) deliverable() bool {
	return c.id != "" && c.name != ""
}

// logDropOnce records (once per call) that this call is being
// dropped rather than emitted, with its id/name state and the
// reason — the only signal if the service keeps omitting names.
func (c *chatToolCall) logDropOnce(reason string) {
	if c.dropLogged {
		return
	}
	c.dropLogged = true
	log.Printf("[opencode] dropping tool call index=%d id=%q name=%q reason=%s", c.index, c.id, c.name, reason)
}

// assembledChatToolCalls renders the accumulated calls in index
// order, dropping undeliverable calls (empty id/name) entirely and
// never emitting one id twice (the lowest-index deliverable
// instance wins). Returns nil when nothing deliverable remains.
func assembledChatToolCalls(byIndex map[int]*chatToolCall) []map[string]interface{} {
	if len(byIndex) == 0 {
		return nil
	}
	idxs := make([]int, 0, len(byIndex))
	for idx := range byIndex {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	out := make([]map[string]interface{}, 0, len(idxs))
	seenIDs := make(map[string]bool, len(idxs))
	for _, idx := range idxs {
		c := byIndex[idx]
		if !c.deliverable() {
			c.logDropOnce("undeliverable in assembled result: empty id and/or name")
			continue
		}
		if seenIDs[c.id] {
			c.logDropOnce("duplicate id in assembled result")
			continue
		}
		seenIDs[c.id] = true
		out = append(out, map[string]interface{}{
			"id":   c.id,
			"type": "function",
			"function": map[string]interface{}{
				"name":      c.name,
				"arguments": c.arguments.String(),
			},
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// chatFinishReason derives the collapsed completion's finish_reason.
// A deliverable emitted call is the ONLY path to "tool_calls" (and
// it beats "length", mirroring the Responses/CLI lanes): a
// tool-family upstream string alone must not claim tool_calls when
// every call was dropped as undeliverable. With no deliverable
// call, "length" is preserved and any other upstream finish passes
// through unchanged.
func chatFinishReason(upstream string, hasDeliverableTool bool) string {
	if hasDeliverableTool {
		return "tool_calls"
	}
	switch strings.ToLower(strings.TrimSpace(upstream)) {
	case "length":
		return "length"
	case "", "tool_calls", "tool_call", "function_call", "function_calls":
		return "stop"
	}
	return upstream
}

// sseUpstreamError carries a mid-stream SSE error event from upstream. The
// collapse paths return it instead of synthesizing a fake successful
// completion, so non-streaming callers see the upstream failure.
type sseUpstreamError struct {
	// Status is the HTTP status carried by the error event, or 0 when the
	// event carries none (callers then default to 502).
	Status int
	// Body is the raw upstream error payload, used as the response body.
	Body []byte
	// Msg is the extracted upstream error message.
	Msg string
}

func (e *sseUpstreamError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("upstream SSE error (status %d): %s", e.Status, e.Msg)
	}
	return "upstream SSE error: " + e.Msg
}

// sseStatusValue extracts an HTTP error status (400-599) from a decoded JSON
// value, accepting numbers and numeric strings; anything else yields 0.
func sseStatusValue(v interface{}) int {
	var n int
	switch x := v.(type) {
	case float64:
		n = int(x)
	case int:
		n = x
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return 0
		}
		n = parsed
	default:
		return 0
	}
	if n >= 400 && n <= 599 {
		return n
	}
	return 0
}

// sseStatusFromStringCode maps well-known string upstream error codes to
// the HTTP status the router's retry/cooldown semantics expect. Rate-limit
// family codes (e.g. OpenAI's "rate_limit_exceeded", Anthropic-flavoured
// "rate_limit_error" types, and free-tier limit codes) are 429s; anything
// else stays unmapped so callers keep their 502 default.
func sseStatusFromStringCode(code string) int {
	c := strings.ToLower(strings.TrimSpace(code))
	switch {
	case strings.Contains(c, "rate_limit"), strings.Contains(c, "rate-limit"),
		strings.Contains(c, "ratelimit"), strings.Contains(c, "too_many_requests"),
		strings.Contains(c, "too-many-requests"), strings.Contains(c, "resource_exhausted"),
		strings.Contains(c, "quota_exceeded"), strings.Contains(c, "insufficient_quota"),
		strings.Contains(c, "freeusagelimit"), strings.Contains(c, "free_usage_limit"),
		strings.Contains(c, "free-limit"), strings.Contains(c, "free_limit"):
		return http.StatusTooManyRequests
	}
	return 0
}

// sseStatusFromMap looks for an HTTP status in m["status"/"status_code"/"code"]
// or in a nested m["error"] object carrying the same keys. Numeric statuses
// win; otherwise well-known string codes (see sseStatusFromStringCode) in
// the same locations map to a status.
func sseStatusFromMap(m map[string]interface{}) int {
	if m == nil {
		return 0
	}
	for _, k := range []string{"status", "status_code", "code", "error_code"} {
		if s := sseStatusValue(m[k]); s != 0 {
			return s
		}
	}
	if inner, ok := m["error"].(map[string]interface{}); ok {
		for _, k := range []string{"status", "status_code", "code", "error_code"} {
			if s := sseStatusValue(inner[k]); s != 0 {
				return s
			}
		}
	}
	// String codes: the map itself may be the error object (code/type), or
	// carry a nested error object (code/type).
	for _, v := range []interface{}{m["code"], m["error_code"]} {
		if s, _ := v.(string); s != "" {
			if st := sseStatusFromStringCode(s); st != 0 {
				return st
			}
		}
	}
	if inner, ok := m["error"].(map[string]interface{}); ok {
		for _, k := range []string{"code", "error_code", "type"} {
			if s, _ := inner[k].(string); s != "" {
				if st := sseStatusFromStringCode(s); st != 0 {
					return st
				}
			}
		}
	}
	return 0
}

func sseErrorMessage(errVal interface{}, ev map[string]interface{}) string {
	if m, ok := errVal.(map[string]interface{}); ok {
		if s, _ := m["message"].(string); s != "" {
			return s
		}
	}
	if s, ok := errVal.(string); ok && s != "" {
		return s
	}
	if s, _ := ev["message"].(string); s != "" {
		return s
	}
	return "upstream stream error"
}

// sseErrorFromEvent reports whether a decoded SSE payload is an upstream error
// event: a non-null top-level "error" field or a {"type":"error"} event.
func sseErrorFromEvent(ev map[string]interface{}, raw string) *sseUpstreamError {
	errVal, hasErr := ev["error"]
	typ, _ := ev["type"].(string)
	if !(hasErr && errVal != nil) && typ != "error" {
		return nil
	}
	return &sseUpstreamError{
		Status: sseStatusFromMap(ev),
		Body:   []byte(raw),
		Msg:    sseErrorMessage(errVal, ev),
	}
}

func sseErrorBody(msg string) []byte {
	if msg == "" {
		msg = "upstream stream error"
	}
	b, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{"message": msg, "type": "upstream_error"},
	})
	return b
}

// sseErrorResponse maps a typed SSE upstream error to the (body, status) pair
// a non-streaming caller should receive: the upstream status/body when the
// error event carried a status (numeric, or a mapped string code),
// otherwise 502 with the upstream detail.
func sseErrorResponse(err error) ([]byte, int, bool) {
	var se *sseUpstreamError
	if !errors.As(err, &se) {
		return nil, 0, false
	}
	status := se.Status
	if status == 0 && len(se.Body) > 0 {
		// Last chance: derive a status from a string code carried only in
		// the raw event body (e.g. response.failed wrapped error objects).
		var m map[string]interface{}
		if json.Unmarshal(se.Body, &m) == nil {
			status = sseStatusFromMap(m)
			if status == 0 {
				if resp, ok := m["response"].(map[string]interface{}); ok {
					status = sseStatusFromMap(resp)
				}
			}
		}
	}
	if status == 0 {
		status = http.StatusBadGateway
	}
	body := se.Body
	if len(body) == 0 {
		body = sseErrorBody(se.Msg)
	}
	return body, status, true
}

// chatCompletionFromSSE collects a chat-completions SSE stream into a single
// chat.completion JSON object, so a non-streaming caller sees a normal response
// while upstream still receives stream=true (the free-tier gate). A mid-stream
// upstream error event is returned as an *sseUpstreamError rather than being
// collapsed into a fake successful completion.
func chatCompletionFromSSE(r io.Reader, model string) ([]byte, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var (
		content      strings.Builder
		reasoning    strings.Builder
		finish       string
		chunkID      string
		created      int
		usage        map[string]interface{}
		byIndex      = map[int]*chatToolCall{}
		pendingEvent string
	)

	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trimmed, "event:") {
			pendingEvent = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
		}
		if strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if data != "" && data != "[DONE]" {
				var ev map[string]interface{}
				if json.Unmarshal([]byte(data), &ev) == nil {
					if serr := sseErrorFromEvent(ev, data); serr != nil {
						return nil, serr
					}
					if pendingEvent == "error" {
						return nil, &sseUpstreamError{
							Status: sseStatusFromMap(ev),
							Body:   []byte(data),
							Msg:    sseErrorMessage(ev["error"], ev),
						}
					}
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
				} else if pendingEvent == "error" {
					return nil, &sseUpstreamError{Body: sseErrorBody(data), Msg: data}
				}
			}
			pendingEvent = ""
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
	// Only deliverable calls (non-empty id+name, unique id) are
	// emitted, and only they may claim finish_reason=tool_calls.
	tcs := assembledChatToolCalls(byIndex)
	finish = chatFinishReason(finish, len(tcs) > 0)

	message := map[string]interface{}{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(tcs) > 0 {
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
			call = &chatToolCall{index: idx}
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
