package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// apiKind is the wire protocol a model exposes on opencode.ai.
type apiKind string

const (
	apiResponses       apiKind = "responses"
	apiChatCompletions apiKind = "chat-completions"
	apiMessages        apiKind = "messages"
	apiEmbeddings      apiKind = "embeddings"
)

// modelAPIs caches the per-model API list from the hosted /models endpoint, so
// dispatch uses the real metadata instead of guessing from model names.
type modelAPIs struct {
	byModel map[string][]apiKind
	fetched time.Time
}

const modelAPIsTTL = 10 * time.Minute

// fetchModelAPIs loads and caches the model→APIs mapping. On failure it
// returns nil and callers fall back to heuristics.
func (p *Provider) fetchModelAPIs() map[string][]apiKind {
	p.mu.RLock()
	c := p.apiCache
	p.mu.RUnlock()
	if c != nil && time.Since(c.fetched) < modelAPIsTTL {
		return c.byModel
	}

	httpReq, err := http.NewRequest(http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil
	}
	key, orgID := p.authForRequest()
	p.applyHeaders(httpReq, key, newSessionID(), orgID, p.resolveProject(""))
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var data struct {
		Data []struct {
			ID  string                     `json:"id"`
			API map[string]json.RawMessage `json:"api"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil
	}
	out := make(map[string][]apiKind, len(data.Data))
	for _, m := range data.Data {
		for name := range m.API {
			out[m.ID] = append(out[m.ID], apiKind(name))
		}
	}
	p.mu.Lock()
	p.apiCache = &modelAPIs{byModel: out, fetched: time.Now()}
	p.mu.Unlock()
	return out
}

// kindsFor returns the APIs a model exposes, falling back to name heuristics
// when the catalog is unavailable.
func (p *Provider) kindsFor(model string) []apiKind {
	if byModel := p.fetchModelAPIs(); byModel != nil {
		if kinds, ok := byModel[model]; ok && len(kinds) > 0 {
			return kinds
		}
	}
	return heuristicAPIs(model)
}

func heuristicAPIs(model string) []apiKind {
	id := strings.ToLower(model)
	switch {
	case strings.Contains(id, "claude"):
		return []apiKind{apiMessages}
	case strings.Contains(id, "embedding"):
		return []apiKind{apiEmbeddings}
	case strings.HasPrefix(id, "big-pickle"), strings.Contains(id, "mimo"), strings.Contains(id, "deepseek-v4.1-flash"):
		return []apiKind{apiChatCompletions}
	default:
		return []apiKind{apiResponses}
	}
}

func hasKind(kinds []apiKind, want apiKind) bool {
	for _, k := range kinds {
		if k == want {
			return true
		}
	}
	return false
}

// doResponses sends the Responses API payload and translates the SSE stream
// back into chat-completions chunks (or a single JSON completion when the
// caller did not ask to stream).
func (p *Provider) doResponses(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	harness := p.harnessConfig()
	freeLane := isFreeLaneModel(req.Model)
	project := p.resolveProject(req.ProjectID)
	firstRole, firstText := "", ""
	if len(req.Messages) > 0 {
		firstRole = req.Messages[0].Role
		firstText = contentText(req.Messages[0].Content)
	}
	sessionID, convKey := p.upstreamSessionID(req.Model, project, req.SessionID, firstRole, firstText)
	// Always request an upstream stream: the Responses surface streams, and we
	// can still collapse to a single JSON completion for non-streaming callers.
	payload, err := buildResponsesRequest(req, sessionID, true, harness, freeLane)
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal responses request: %w", err)
	}
	body, _ := json.Marshal(payload)

	key, orgID := p.authForRequest()
	if key == "" {
		key = PublicKey
	}
	anonymous := isAnonymousKey(key)
	gzipped := false
	if anonymous {
		gz, isGzipped, gerr := gzipPayload(body)
		if gerr != nil {
			return nil, false, 0, fmt.Errorf("gzip responses request: %w", gerr)
		}
		body = gz
		gzipped = isGzipped
	}
	base := p.baseURL
	if freeLane {
		base = p.freeLaneBaseURL()
	}
	build := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/responses", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if gzipped {
			httpReq.Header.Set("Content-Encoding", "gzip")
		}
		httpReq.Header.Set("Accept", "text/event-stream")
		p.applyHeaders(httpReq, key, sessionID, orgID, project)
		return httpReq, nil
	}

	resp, err := p.sendInference(ctx, freeLane, anonymous, convKey, build)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Body, false, resp.StatusCode, nil
	}

	if req.Stream {
		return translateResponsesStream(resp.Body, req.Model), true, http.StatusOK, nil
	}
	defer resp.Body.Close()
	text, finishReason, err := responsesTextFromSSE(resp.Body)
	if err != nil {
		// A failed Responses stream must surface as an error, not a fake
		// stop completion: pass through its status/body when carried, else
		// 502 with the upstream detail (Responses errors usually carry only
		// string codes, no HTTP status).
		if body, status, ok := sseErrorResponse(err); ok {
			return io.NopCloser(bytes.NewReader(body)), false, status, nil
		}
		return nil, false, http.StatusBadGateway, err
	}
	if finishReason == "" {
		finishReason = "stop"
	}
	created := int(time.Now().Unix())
	out, _ := json.Marshal(map[string]interface{}{
		"id":      fmt.Sprintf("chatcmpl-%d", created),
		"object":  "chat.completion",
		"created": created,
		"model":   req.Model,
		"choices": []map[string]interface{}{{
			"index":         0,
			"message":       map[string]interface{}{"role": "assistant", "content": text},
			"finish_reason": finishReason,
		}},
	})
	return io.NopCloser(bytes.NewReader(out)), false, http.StatusOK, nil
}

// translateResponsesStream rewrites Responses SSE events into chat-completions
// chunks as they arrive, so a client sees a normal OpenAI stream.
func translateResponsesStream(r io.ReadCloser, model string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer r.Close()
		defer pw.Close()
		created := int(time.Now().Unix())
		chunk := func(delta map[string]interface{}, finish interface{}) {
			ev := map[string]interface{}{
				"id": fmt.Sprintf("chatcmpl-%d", created), "object": "chat.completion.chunk",
				"created": created, "model": model,
				"choices": []map[string]interface{}{{"index": 0, "delta": delta, "finish_reason": finish}},
			}
			b, _ := json.Marshal(ev)
			fmt.Fprintf(pw, "data: %s\n\n", b)
		}
		toolIndex := map[string]int{} // output item id -> tool_call index
		nextTool := 0
		finishReason := "stop"

		chunk(map[string]interface{}{"role": "assistant"}, nil)

		reader := bufio.NewReaderSize(r, 64*1024)
		for {
			line, err := reader.ReadString('\n')
			if len(line) == 0 && err != nil {
				break
			}
			line = strings.TrimRight(line, "\r\n")
			if !strings.HasPrefix(line, "data:") {
				if err != nil {
					break
				}
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" || data == "[DONE]" {
				if err != nil {
					break
				}
				continue
			}
			var ev map[string]interface{}
			if json.Unmarshal([]byte(data), &ev) != nil {
				if err != nil {
					break
				}
				continue
			}
			switch ev["type"] {
			case "response.output_text.delta":
				if d, ok := ev["delta"].(string); ok && d != "" {
					chunk(map[string]interface{}{"content": d}, nil)
				}
			case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
				if d, ok := ev["delta"].(string); ok && d != "" {
					chunk(map[string]interface{}{"reasoning_content": d}, nil)
				}
			case "response.output_item.added":
				item, _ := ev["item"].(map[string]interface{})
				if item == nil {
					if err != nil {
						break
					}
					continue
				}
				if item["type"] == "function_call" {
					id, _ := item["id"].(string)
					callID, _ := item["call_id"].(string)
					if callID == "" {
						callID = id
					}
					name, _ := item["name"].(string)
					idx := nextTool
					if id != "" {
						toolIndex[id] = idx
					}
					if callID != "" {
						toolIndex[callID] = idx
					}
					nextTool++
					chunk(map[string]interface{}{
						"tool_calls": []map[string]interface{}{{
							"index": idx,
							"id":    callID,
							"type":  "function",
							"function": map[string]interface{}{
								"name":      name,
								"arguments": "",
							},
						}},
					}, nil)
					finishReason = "tool_calls"
				}
			case "response.function_call_arguments.delta":
				d, _ := ev["delta"].(string)
				if d == "" {
					if err != nil {
						break
					}
					continue
				}
				itemID, _ := ev["item_id"].(string)
				idx, ok := toolIndex[itemID]
				if !ok {
					// Fall back to output_index when present.
					if oi, ok2 := ev["output_index"].(float64); ok2 {
						idx = int(oi)
						ok = true
					}
				}
				if !ok {
					idx = 0
				}
				chunk(map[string]interface{}{
					"tool_calls": []map[string]interface{}{{
						"index": idx,
						"function": map[string]interface{}{
							"arguments": d,
						},
					}},
				}, nil)
				finishReason = "tool_calls"
			case "response.output_item.done":
				item, _ := ev["item"].(map[string]interface{})
				if item != nil && item["type"] == "function_call" {
					finishReason = "tool_calls"
					// Some backends only include full arguments at done.
					args, _ := item["arguments"].(string)
					id, _ := item["id"].(string)
					callID, _ := item["call_id"].(string)
					name, _ := item["name"].(string)
					if args != "" {
						idx, ok := toolIndex[id]
						if !ok {
							idx, ok = toolIndex[callID]
						}
						if !ok {
							idx = nextTool
							nextTool++
						}
						tc := map[string]interface{}{"index": idx, "function": map[string]interface{}{"arguments": args}}
						if callID != "" {
							tc["id"] = callID
							tc["type"] = "function"
							tc["function"].(map[string]interface{})["name"] = name
						}
						chunk(map[string]interface{}{"tool_calls": []map[string]interface{}{tc}}, nil)
					}
				}
			case "response.completed":
				// A completed response is a normal stop unless tool calls were emitted.
				if finishReason != "tool_calls" {
					finishReason = "stop"
				}
				chunk(map[string]interface{}{}, finishReason)
				fmt.Fprint(pw, "data: [DONE]\n\n")
				return
			case "response.incomplete":
				// Incomplete usually means max_output_tokens / content filter. Map
				// token-limit truncation to OpenAI's "length" so clients can tell a
				// short model answer apart from a hard cutoff.
				reason := responsesIncompleteReason(ev)
				mapped := "stop"
				if finishReason == "tool_calls" {
					mapped = finishReason
				} else if reason == "max_output_tokens" || reason == "max_tokens" {
					mapped = "length"
				}
				log.Printf("[opencode] model=%s response.incomplete reason=%q finish_reason=%s", model, reason, mapped)
				chunk(map[string]interface{}{}, mapped)
				fmt.Fprint(pw, "data: [DONE]\n\n")
				return
			case "response.failed":
				log.Printf("[opencode] model=%s response.failed: %s", model, responsesEventError(ev))
				chunk(map[string]interface{}{}, "error")
				fmt.Fprint(pw, "data: [DONE]\n\n")
				return
			}
			if err != nil {
				break
			}
		}
		// Upstream ended without a terminal event; close the stream cleanly.
		chunk(map[string]interface{}{}, finishReason)
		fmt.Fprint(pw, "data: [DONE]\n\n")
	}()
	return pr
}

// responsesTextFromSSE collects assistant text from a Responses SSE stream.
// We always request stream=true upstream (the free-tier gate requires it) and
// collapse to text for non-streaming callers. The returned finish reason
// mirrors the streaming translator (translateResponsesStream): "stop" for a
// completed response, "length" for a max_output_tokens/max_tokens
// truncation, and "tool_calls" when function calls were emitted.
func responsesTextFromSSE(r io.Reader) (string, string, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var b strings.Builder
	hasToolCalls := false
	finishNow := func() string {
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	}
	for {
		line, err := reader.ReadString('\n')
		if len(line) == 0 && err != nil {
			if err == io.EOF {
				return b.String(), finishNow(), nil
			}
			return b.String(), finishNow(), err
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "data:") {
			if err != nil {
				if err == io.EOF {
					return b.String(), finishNow(), nil
				}
				return b.String(), finishNow(), err
			}
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			if err != nil {
				if err == io.EOF {
					return b.String(), finishNow(), nil
				}
				return b.String(), finishNow(), err
			}
			continue
		}
		var ev map[string]interface{}
		if json.Unmarshal([]byte(data), &ev) != nil {
			if err != nil {
				if err == io.EOF {
					return b.String(), finishNow(), nil
				}
				return b.String(), finishNow(), err
			}
			continue
		}
		// Generic error events ({"type":"error",...} or a top-level "error")
		// are upstream failures, not completions.
		if serr := sseErrorFromEvent(ev, data); serr != nil {
			return "", "", serr
		}
		switch ev["type"] {
		case "response.output_text.delta":
			if d, ok := ev["delta"].(string); ok {
				b.WriteString(d)
			}
		case "response.failed":
			// Same fake-stop flaw as the chat collapse path: propagate the
			// upstream failure instead of returning partial text as success.
			status := 0
			if resp, ok := ev["response"].(map[string]interface{}); ok {
				status = sseStatusFromMap(resp)
			}
			return "", "", &sseUpstreamError{
				Status: status,
				Body:   []byte(data),
				Msg:    responsesEventError(ev),
			}
		case "response.output_item.added", "response.output_item.done":
			if item, _ := ev["item"].(map[string]interface{}); item != nil && item["type"] == "function_call" {
				hasToolCalls = true
			}
		case "response.function_call_arguments.delta":
			hasToolCalls = true
		case "response.completed":
			// A completed response is a normal stop unless tool calls were emitted.
			return b.String(), finishNow(), nil
		case "response.incomplete":
			// Incomplete is a truncation with usable partial text (the
			// streaming translator likewise ends it with length/stop, not
			// error), so it is not an upstream failure. Align the finish
			// reason with the streaming translator instead of always
			// reporting stop.
			mapped := finishNow()
			if reason := responsesIncompleteReason(ev); !hasToolCalls && (reason == "max_output_tokens" || reason == "max_tokens") {
				mapped = "length"
			}
			return b.String(), mapped, nil
		}
		if err != nil {
			if err == io.EOF {
				return b.String(), finishNow(), nil
			}
			return b.String(), finishNow(), err
		}
	}
}

// responsesEventError extracts an error message from a failed Responses event.
func responsesEventError(ev map[string]interface{}) string {
	if e, ok := ev["error"].(map[string]interface{}); ok {
		if m, _ := e["message"].(string); m != "" {
			return m
		}
	}
	if r, ok := ev["response"].(map[string]interface{}); ok {
		if e, ok := r["error"].(map[string]interface{}); ok {
			if m, _ := e["message"].(string); m != "" {
				return m
			}
		}
	}
	return "unknown error"
}

// responsesIncompleteReason extracts the truncation reason from a
// response.incomplete SSE event. The Responses API puts it at
// response.incomplete_details.reason (e.g. "max_output_tokens").
func responsesIncompleteReason(ev map[string]interface{}) string {
	resp, _ := ev["response"].(map[string]interface{})
	if resp == nil {
		return ""
	}
	if d, ok := resp["incomplete_details"].(map[string]interface{}); ok {
		if r, _ := d["reason"].(string); r != "" {
			return r
		}
	}
	if r, _ := resp["status"].(string); r == "incomplete" {
		// Some variants omit details; treat as length only if output was capped.
		if n, ok := resp["max_output_tokens"].(float64); ok && n > 0 {
			return "max_output_tokens"
		}
	}
	return ""
}
