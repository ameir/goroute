package opencodecli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// Provider talks to a local OpenCode (v2) background service's session API and
// translates OpenAI Chat Completions to/from it. It is intentionally separate
// from any hosted "opencode go" provider.
//
// When constructed with the legacy default URL (or blank), the provider runs
// in fully automatic local mode: it discovers the service via the CLI's
// registration file, reads the current password, and starts the service via
// `opencode service start` when the CLI is installed but nothing is running.
// No user input is required. An explicit non-legacy URL pins the endpoint
// (password still auto-resolved unless a key is configured).
type Provider struct {
	id          string
	explicitURL string
	explicitKey string
	headers     map[string]string
	client      *http.Client

	mu       sync.Mutex
	cliOK    bool
	disabled bool
	regSeen  bool
	healthy  bool
}

// New creates the provider. baseURL/key may be blank (auto mode) or the
// legacy default (also auto mode); anything else pins the endpoint.
func New(id, baseURL, apiKey string, headers map[string]string) *Provider {
	baseURL = strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	apiKey = strings.TrimSpace(apiKey)
	h := map[string]string{}
	for k, v := range headers {
		h[k] = v
	}
	p := &Provider{
		id:      id,
		headers: h,
		client:  &http.Client{Timeout: 10 * time.Minute},
		healthy: true,
	}
	if baseURL != "" && baseURL != LegacyDefaultURL {
		p.explicitURL = baseURL
		p.explicitKey = apiKey
	}
	p.refreshAvailability()
	return p
}

func (p *Provider) ID() string   { return p.id }
func (p *Provider) Type() string { return "opencode-cli" }

// IsHealthy reports whether this provider can serve requests. In auto mode
// that means: the CLI is installed (so the service can be started on demand)
// or a service registration exists. A `disabled: true` service config with
// no registration is unhealthy. Health is a cached snapshot refreshed on
// construction and on every endpoint resolution.
func (p *Provider) IsHealthy() bool {
	if p.explicitURL != "" {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled && !p.regSeen {
		return false
	}
	return p.cliOK || p.regSeen
}

// SetStrategy is a no-op (single local endpoint); present for interface parity.
func (p *Provider) SetStrategy(string) {}

func basicAuthHeader(apiKey string) string {
	if apiKey == "" {
		return ""
	}
	user, pass := "opencode", apiKey
	if i := strings.Index(apiKey, ":"); i > 0 {
		user, pass = apiKey[:i], apiKey[i+1:]
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func (p *Provider) do(ctx context.Context, method, path string, body interface{}, out interface{}) (int, error) {
	baseURL, apiKey, err := p.endpoint(ctx)
	if err != nil {
		return 0, err
	}
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, rdr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range p.headers {
		req.Header.Set(k, v)
	}
	if h := basicAuthHeader(apiKey); h != "" {
		req.Header.Set("Authorization", h)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("opencode %s %s: status %d: %s", method, path, resp.StatusCode, string(data))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode opencode response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// unwrap returns the inner "data" object if the response is wrapped as {location,data}.
func unwrap(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) == nil {
		if d, ok := m["data"]; ok && len(d) > 0 && d[0] == '{' {
			return d
		}
	}
	return raw
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	var resp struct {
		Data []struct {
			ProviderID string `json:"providerID"`
			ModelID    string `json:"modelID"`
		} `json:"data"`
	}
	if code, err := p.do(ctx, http.MethodGet, "/api/model", nil, &resp); err == nil && code == http.StatusOK {
		var out []providers.ModelInfo
		for _, m := range resp.Data {
			id := m.ModelID
			if m.ProviderID != "" {
				id = m.ProviderID + "/" + m.ModelID
			}
			if id != "" {
				out = append(out, providers.ModelInfo{ID: id, Object: "model", OwnedBy: m.ProviderID})
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	} else if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("opencode: no models found")
}

func parseModels(raw json.RawMessage) []providers.ModelInfo {
	raw = unwrap(raw)
	var out []providers.ModelInfo
	// Array of provider descriptors, each possibly with a "models" map/array.
	var arr []map[string]interface{}
	if json.Unmarshal(raw, &arr) == nil {
		for _, item := range arr {
			if id, ok := item["id"].(string); ok && id != "" {
				out = append(out, providers.ModelInfo{ID: id, Object: "model"})
			}
			switch mm := item["models"].(type) {
			case map[string]interface{}:
				for mid := range mm {
					out = append(out, providers.ModelInfo{ID: mid, Object: "model"})
				}
			case []interface{}:
				for _, e := range mm {
					if em, ok := e.(map[string]interface{}); ok {
						if mid, ok := em["id"].(string); ok && mid != "" {
							out = append(out, providers.ModelInfo{ID: mid, Object: "model"})
						}
					}
				}
			}
		}
		return dedupe(out)
	}
	// {providers:[...]} form.
	var obj map[string]interface{}
	if json.Unmarshal(raw, &obj) == nil {
		if provs, ok := obj["providers"].([]interface{}); ok {
			for _, e := range provs {
				if em, ok := e.(map[string]interface{}); ok {
					if mid, ok := em["modelID"].(string); ok && mid != "" {
						out = append(out, providers.ModelInfo{ID: mid, Object: "model"})
					}
					if mm, ok := em["models"].(map[string]interface{}); ok {
						for mid := range mm {
							out = append(out, providers.ModelInfo{ID: mid, Object: "model"})
						}
					}
				}
			}
		}
	}
	return dedupe(out)
}

func dedupe(in []providers.ModelInfo) []providers.ModelInfo {
	seen := map[string]bool{}
	var out []providers.ModelInfo
	for _, m := range in {
		if m.ID != "" && !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	return out
}

func contentToString(c interface{}) string {
	switch v := c.(type) {
	case string:
		return v
	case []interface{}:
		var b strings.Builder
		for _, e := range v {
			if em, ok := e.(map[string]interface{}); ok {
				if t, ok := em["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

// pollInterval is the delay between message polls while the assistant row
// lags /wait. A var seam so tests can shrink it.
var pollInterval = 300 * time.Millisecond

// abortSession best-effort interrupts a session's agent loop on the local
// service (POST /api/session/{id}/interrupt). It runs on a fresh context
// derived from context.WithoutCancel because the caller's context is
// typically the thing that just timed out or was cancelled; cancelling the
// interrupt along with it would leave the service generating into a session
// nobody is reading. Bounded to a few seconds so a blackholed service
// cannot stall failover.
func (p *Provider) abortSession(sessionID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 3*time.Second)
	defer cancel()
	if code, err := p.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil); err != nil {
		log.Printf("[opencode-cli] interrupt session %s: status=%d err=%v", sessionID, code, err)
	}
}

// deleteSession best-effort deletes a session from the local service
// (DELETE /api/session/{id}) so finished sessions do not accumulate in
// its DB forever. It is the final cleanup in ChatCompletion (deferred
// once a session id exists, so it runs exactly once on success,
// assistant-error, and expiry/cancel paths, after any interrupt). It
// runs on a fresh context.WithoutCancel context capped at 3s because
// the caller's context may already be expired, and it never returns an
// error, so it cannot mask the real status/error returned to the
// caller. A 404 (already-gone session) is success. On other failures
// it logs at most one line, without the session id or the request path
// (both embedded in do's error), to avoid leaking ids into the log.
func (p *Provider) deleteSession(sessionID string) {
	if sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 3*time.Second)
	defer cancel()
	if code, err := p.do(ctx, http.MethodDelete, "/api/session/"+url.PathEscape(sessionID), nil, nil); err != nil && code != http.StatusNotFound {
		log.Printf("[opencode-cli] delete session: status=%d", code)
	}
}

// generationTimeoutError is the single error shape for generation-budget
// expiry, wherever in ChatCompletion it fires (session create, model
// select, prompt, /wait, poll). It wraps context.DeadlineExceeded and is
// returned with 504: the router's own timeout path maps a timed-out
// target to 504, ClassifyFailure treats 504/"timed out" as a retryable
// timeout, and isTransientStatus makes the router retry in place and
// then fail over — the treatment a hung cli generation needs.
func generationTimeoutError(budget time.Duration) error {
	return fmt.Errorf("opencode: generation timed out after %s: %w", budget, context.DeadlineExceeded)
}

// generationCtxError reports whether ctx or the parent has expired and,
// if so, the (status, error) to surface. Budget expiry yields the
// unified 504/DeadlineExceeded shape above, and so does a parent
// *deadline* (504 wrapping the parent's DeadlineExceeded): both are
// timeouts the router should retry/fail over. Parent cancellation
// instead keeps the wrapped parent error at 502 so the router can
// still recognise context.Canceled and stop the cascade instead of
// failing over a client that has gone away. Interrupting the session
// is the caller's job (abortSession), so every expiry path fires it
// exactly once.
func generationCtxError(parentCtx, ctx context.Context, budget time.Duration, deadline time.Time) (int, error, bool) {
	if err := parentCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return http.StatusGatewayTimeout, fmt.Errorf("opencode: %w", err), true
		}
		return http.StatusBadGateway, fmt.Errorf("opencode: %w", err), true
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || !time.Now().Before(deadline) {
		return http.StatusGatewayTimeout, generationTimeoutError(budget), true
	}
	return 0, nil, false
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	// One shared generation budget bounds the whole call end to end —
	// session create, model selection, prompt, /wait and the message
	// poll — not just the poll. The router enforces the same budget on
	// its cascade paths, but the prefixed direct path has no router
	// timeout, so without this context a hung /wait (or prompt) would
	// run until the 10-minute http.Client timeout instead of failing
	// over within the budget. OpenCodeCLIGenerationTimeout resolves the
	// cli-only GOROUTE_OPENCODE_CLI_TIMEOUT_MS override when set and
	// otherwise the global slow-response budget, exactly as the router's
	// targetTimeout does for this provider type. parentCtx is retained to tell a caller
	// cancellation apart from budget expiry below; abortSession runs
	// on a WithoutCancel context, so interrupting the session still
	// works (bounded to 3s) after either fires.
	parentCtx := ctx
	budget := providers.OpenCodeCLIGenerationTimeout()
	ctx, cancel := context.WithTimeout(parentCtx, budget)
	defer cancel()
	deadline := time.Now().Add(budget)

	// 1. Create a session.
	var sessRaw json.RawMessage
	if code, err := p.do(ctx, http.MethodPost, "/api/session", map[string]interface{}{}, &sessRaw); err != nil || code >= 300 {
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			// No session id yet, so there is nothing to interrupt.
			return nil, false, status, exp
		}
		return nil, false, codeOr(code, http.StatusBadGateway), fmt.Errorf("opencode: create session failed: %v", err)
	}
	sessionID := jsonField(sessRaw, "id")
	if sessionID == "" {
		return nil, false, http.StatusBadGateway, fmt.Errorf("opencode: session id missing")
	}
	// Final cleanup: delete the service session exactly once when the
	// request finishes (success, assistant error, or expiry/cancel —
	// after any abortSession interrupt above). On success this runs
	// after the reply body below is assembled in memory, and the 3s
	// cap in deleteSession bounds any added latency before returning.
	defer p.deleteSession(sessionID)

	// 2. Select the model (providerID/id split on first slash). The router
	// passes the full client model spec through for this provider type, so
	// strip our own routing prefix first: "opencode-cli/opencode/<id>"
	// must select provider "opencode" with id "<id>", not provider
	// "opencode-cli" with id "opencode/<id>" (which the service accepts
	// with 204 but then fails every prompt with provider.no-route).
	modelSpec := req.Model
	for _, pre := range []string{p.id + "/", "opencode-cli/"} {
		if pre == "/" {
			continue
		}
		if strings.HasPrefix(modelSpec, pre) {
			modelSpec = strings.TrimPrefix(modelSpec, pre)
			break
		}
	}
	providerID, modelID := splitModel(modelSpec)
	// Synthesized responses echo the bare model id, matching the direct
	// opencode provider, not the full routed spec passed through by the router.
	respModel := modelID
	if respModel == "" {
		respModel = req.Model
	}
	if providerID != "" && modelID != "" {
		_, _ = p.do(ctx, http.MethodPost, "/api/session/"+sessionID+"/model",
			map[string]interface{}{"model": map[string]interface{}{"providerID": providerID, "id": modelID}}, nil)
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			p.abortSession(sessionID)
			return nil, false, status, exp
		}
	}

	// 3. Build prompt text (system prepended).
	var system string
	var b strings.Builder
	for _, m := range req.Messages {
		text := contentToString(m.Content)
		if m.Role == "system" || m.Role == "developer" {
			if text != "" {
				system = text
			}
			continue
		}
		if text != "" {
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(text)
		}
	}
	prompt := b.String()
	if system != "" {
		if prompt != "" {
			prompt = system + "\n\n" + prompt
		} else {
			prompt = system
		}
	}

	// 4. Send prompt and wait for the agent loop to finish. The prompt
	// response may be empty/streamed, so don't JSON-decode it; a fresh session
	// means we can read the assistant reply from the message list afterward.
	if code, err := p.do(ctx, http.MethodPost, "/api/session/"+sessionID+"/prompt", map[string]interface{}{"text": prompt}, nil); err != nil || code >= 300 {
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			p.abortSession(sessionID)
			return nil, false, status, exp
		}
		return nil, false, codeOr(code, http.StatusBadGateway), fmt.Errorf("opencode: prompt failed: %v", err)
	}
	after := int64(0)
	var waitRaw json.RawMessage
	waitCode, _ := p.do(ctx, http.MethodPost, "/api/experimental/session/"+sessionID+"/wait", map[string]interface{}{}, &waitRaw)
	if waitCode >= 400 {
		log.Printf("[opencode-cli] /wait for %s: status=%d body=%s", req.Model, waitCode, string(waitRaw))
	}
	if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
		// Budget expiry or caller cancellation while /wait was in
		// flight: the request above returned because the context
		// fired, so fail here (interrupting the session) instead of
		// falling through to a poll that can only fail the same way.
		p.abortSession(sessionID)
		return nil, false, status, exp
	}
	if st, emsg := extractError(waitRaw); st != 0 {
		p.abortSession(sessionID)
		return nil, false, st, fmt.Errorf("opencode: %s", emsg)
	}

	// 5. Read messages; surface an assistant error as a non-2xx so the router
	// fails over. The assistant row may lag /wait briefly, so poll for a
	// non-empty reply or an error instead of emitting an empty 200. The
	// deadline is the shared opencode-cli generation bound measured from
	// the start of the call: prompt and /wait consume the same budget,
	// so the poll only gets whatever remains of it, and the budget
	// context above bounds every preceding call too. A hung session
	// therefore still fails finitely, within the one budget.
	var text string
	pollCount := 0
	for {
		var msgRaw json.RawMessage
		msgCode, _ := p.do(ctx, http.MethodGet, "/api/session/"+sessionID+"/message?order=asc&limit=200", nil, &msgRaw)
		pollCount++
		if pollCount == 1 || pollCount%10 == 0 {
			log.Printf("[opencode-cli] poll %d for %s: status=%d", pollCount, req.Model, msgCode)
		}
		if st, emsg := extractError(msgRaw); st != 0 {
			p.abortSession(sessionID)
			return nil, false, st, fmt.Errorf("opencode: %s", emsg)
		}
		text = extractReply(msgRaw, after)
		if text != "" {
			break
		}
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			p.abortSession(sessionID)
			return nil, false, status, exp
		}
		select {
		case <-ctx.Done():
			p.abortSession(sessionID)
			if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
				return nil, false, status, exp
			}
			return nil, false, http.StatusGatewayTimeout, generationTimeoutError(budget)
		case <-time.After(pollInterval):
		}
	}

	created0 := int(time.Now().Unix())
	if req.Stream {
		chunk := map[string]interface{}{
			"id": fmt.Sprintf("chatcmpl-%d", created0), "object": "chat.completion.chunk", "created": created0, "model": respModel,
			"choices": []map[string]interface{}{{"index": 0, "delta": map[string]interface{}{"role": "assistant", "content": text}, "finish_reason": nil}},
		}
		final := map[string]interface{}{
			"id": fmt.Sprintf("chatcmpl-%d", created0), "object": "chat.completion.chunk", "created": created0, "model": respModel,
			"choices": []map[string]interface{}{{"index": 0, "delta": map[string]interface{}{}, "finish_reason": "stop"}},
		}
		var buf bytes.Buffer
		for _, c := range []map[string]interface{}{chunk, final} {
			eb, _ := json.Marshal(c)
			buf.WriteString("data: ")
			buf.Write(eb)
			buf.WriteString("\n\n")
		}
		buf.WriteString("data: [DONE]\n\n")
		return io.NopCloser(&buf), true, http.StatusOK, nil
	}

	resp := map[string]interface{}{
		"id": fmt.Sprintf("chatcmpl-%d", created0), "object": "chat.completion", "created": created0, "model": respModel,
		"choices": []map[string]interface{}{{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": text}, "finish_reason": "stop"}},
	}
	eb, _ := json.Marshal(resp)
	return io.NopCloser(bytes.NewReader(eb)), false, http.StatusOK, nil
}

// splitModel splits "provider/model" on the first slash.
func splitModel(spec string) (string, string) {
	if i := strings.Index(spec, "/"); i >= 0 {
		return spec[:i], spec[i+1:]
	}
	return "", spec
}

// jsonField returns a top-level string field, also looking inside "data".
func jsonField(raw json.RawMessage, field string) string {
	raw = unwrap(raw)
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	if v, ok := m[field].(string); ok {
		return v
	}
	return ""
}

// jsonTime returns data.time.created (float ms) as int64.
func jsonTime(raw json.RawMessage) int64 {
	raw = unwrap(raw)
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil {
		return 0
	}
	t, _ := m["time"].(map[string]interface{})
	if t == nil {
		return 0
	}
	if f, ok := t["created"].(float64); ok {
		return int64(f)
	}
	return 0
}

// extractError returns (status, message) of the first error found in messages, or (0,"").
// It checks multiple message types and error field structures for compatibility.
func extractError(raw json.RawMessage) (int, string) {
	raw = unwrap(raw)
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil {
		return 0, ""
	}
	arr, _ := m["data"].([]interface{})
	if arr == nil {
		if json.Unmarshal(raw, &arr) != nil {
			return 0, ""
		}
	}
	for _, e := range arr {
		em, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		// Check multiple message types that might contain errors. "idle"
		// carries session-level failures (e.g. provider.no-route when the
		// selected model is unavailable) with no assistant message at all.
		msgType, _ := em["type"].(string)
		if msgType != "assistant" && msgType != "system" && msgType != "error" && msgType != "idle" {
			continue
		}
		// Try standard error field
		if errObj, ok := em["error"].(map[string]interface{}); ok {
			st := 502
			msg, _ := errObj["message"].(string)
			if f, ok := errObj["status"].(float64); ok && int(f) >= 400 {
				st = int(f)
			} else {
				// No explicit status: map well-known error types.
				etype, _ := errObj["type"].(string)
				lower := strings.ToLower(etype + " " + msg)
				switch {
				case strings.Contains(lower, "free-limit") || strings.Contains(lower, "free usage limit") || strings.Contains(lower, "freeusagelimit"):
					st = 429
				case strings.Contains(lower, "no-route") || strings.Contains(lower, "model unavailable"):
					st = 404
				}
			}
			if msg == "" {
				msg = "assistant turn failed"
			}
			return st, msg
		}
		// Try alternative error structures
		if errMsg, ok := em["error"].(string); ok && errMsg != "" {
			return 502, errMsg
		}
		// Check for error in content (some providers put errors in content)
		if content, ok := em["content"].([]interface{}); ok {
			for _, c := range content {
				if cm, ok := c.(map[string]interface{}); ok {
					if errText, ok := cm["text"].(string); ok && errText != "" {
						// Look for rate limit / free limit indicators
						lower := strings.ToLower(errText)
						if strings.Contains(lower, "rate limit") || strings.Contains(lower, "free limit") || strings.Contains(lower, "quota") || strings.Contains(lower, "429") {
							return 429, errText
						}
					}
				}
			}
		}
	}
	return 0, ""
}

// extractReply joins assistant text parts created at/after `after`.
func extractReply(raw json.RawMessage, after int64) string {
	raw = unwrap(raw)
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	arr, _ := m["data"].([]interface{})
	if arr == nil {
		// already an array
		if json.Unmarshal(raw, &arr) != nil {
			return ""
		}
	}
	var b strings.Builder
	for _, e := range arr {
		em, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := em["type"].(string); t != "assistant" {
			continue
		}
		if tm, ok := em["time"].(map[string]interface{}); ok {
			if f, ok := tm["created"].(float64); ok && int64(f) < after {
				continue
			}
		}
		content, _ := em["content"].([]interface{})
		for _, c := range content {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			if t, _ := cm["type"].(string); t == "text" {
				if txt, ok := cm["text"].(string); ok {
					b.WriteString(txt)
				}
			}
		}
	}
	return b.String()
}

func codeOr(code, def int) int {
	if code != 0 {
		return code
	}
	return def
}

func extractText(raw json.RawMessage) string {
	raw = unwrap(raw)
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	partsRaw, ok := m["parts"]
	if !ok {
		return ""
	}
	var parts []map[string]interface{}
	if json.Unmarshal(partsRaw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if t, ok := p["type"].(string); ok && (t == "text" || t == "") {
			if txt, ok := p["text"].(string); ok {
				b.WriteString(txt)
			}
		}
	}
	return b.String()
}

func (p *Provider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("opencode-cli: embeddings not supported")
}
