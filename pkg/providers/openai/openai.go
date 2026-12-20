package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/netx"
	"github.com/ziuus/goroute/pkg/pool"
	"github.com/ziuus/goroute/pkg/providers"
)

type Provider struct {
	id          string
	baseURL     string
	apiKeys     []string
	accountKeys map[string]string
	strategy    string
	counter     uint64
	headers     map[string]string
	client      *http.Client
	mu          sync.RWMutex
}

func (p *Provider) SetStrategy(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.strategy = s
}

func (p *Provider) SetAccountKey(accID, apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.accountKeys == nil {
		p.accountKeys = make(map[string]string)
	}
	p.accountKeys[accID] = apiKey
}

// ValidateBaseURL checks against SSRF vulnerabilities (e.g. cloud metadata IMDS)
func ValidateBaseURL(rawURL string) error {
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid baseURL URL: %w", err)
	}
	host := strings.ToLower(u.Hostname())
	if host == "169.254.169.254" || strings.HasPrefix(host, "169.254.") || host == "metadata.google.internal" || host == "100.100.100.200" {
		return fmt.Errorf("SSRF protection: cloud metadata endpoint %s is blocked", host)
	}
	return nil
}

func NewProvider(id, baseURL, apiKey string, headers map[string]string) *Provider {
	var keys []string
	if apiKey != "" {
		keys = append(keys, apiKey)
	}
	return NewProviderWithKeys(id, baseURL, keys, headers)
}

func NewProviderWithKeys(id, baseURL string, apiKeys []string, headers map[string]string) *Provider {
	baseURL = strings.TrimSuffix(baseURL, "/")
	if headers == nil {
		headers = make(map[string]string)
	}
	if id == "agentrouter" {
		if _, ok := headers["User-Agent"]; !ok {
			headers["User-Agent"] = "codex_cli_rs/0.156.1"
		}
		if _, ok := headers["originator"]; !ok {
			headers["originator"] = "codex_cli_rs"
		}
	}
	return &Provider{
		id:          id,
		baseURL:     baseURL,
		apiKeys:     apiKeys,
		accountKeys: make(map[string]string),
		headers:     headers,
		client: &http.Client{
			// netx applies the configured proxy (global or per-provider) so a
			// SOCKS5 egress hop needs no per-provider plumbing.
			Transport: netx.NewTransport(netx.TransportOptions{
				ProviderID:            id,
				ResponseHeaderTimeout: 300 * time.Second,
				IdleConnTimeout:       120 * time.Second,
			}),
			Timeout: 0,
		},
	}
}

func (p *Provider) nextKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.apiKeys) == 0 {
		return ""
	}
	strat := p.strategy
	if strat == "" {
		strat = "priority"
	}
	pl := pool.GlobalPool.GetOrCreatePool(p.id, strat)
	bestKey := pl.SelectBestAccount(p.apiKeys)
	if bestKey != "" {
		return bestKey
	}
	// When every candidate is registered as disabled, do not fall back to
	// round-robin over a disabled key. Pools with no registrations keep the
	// legacy fallback (AllDisabled returns false for unregistered accounts).
	if pl.AllDisabled(p.apiKeys) {
		return ""
	}
	k := p.apiKeys[p.counter%uint64(len(p.apiKeys))]
	p.counter++
	return k
}

// noEnabledAccounts reports whether this provider has configured keys but none
// of them are eligible to serve because all are disabled in the pool. Keyless
// providers and pools with no registration return false so their existing
// round-robin/fallback behavior is preserved.
func (p *Provider) noEnabledAccounts() bool {
	p.mu.RLock()
	keys := append([]string(nil), p.apiKeys...)
	strat := p.strategy
	p.mu.RUnlock()

	if len(keys) == 0 {
		return false
	}
	if strat == "" {
		strat = "priority"
	}
	pl := pool.GlobalPool.GetOrCreatePool(p.id, strat)
	return pl.AllDisabled(keys)
}

// noEnabledAccountsResponse returns a clean 503 JSON error body (isStream false,
// err nil: the caller passes the response through as it does any upstream HTTP
// error) without dialing upstream.
func (p *Provider) noEnabledAccountsResponse() (io.ReadCloser, bool, int, error) {
	body, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{
			"message": fmt.Sprintf("no enabled accounts for provider %s", p.id),
			"type":    "service_unavailable",
			"code":    http.StatusServiceUnavailable,
		},
	})
	return io.NopCloser(bytes.NewReader(body)), false, http.StatusServiceUnavailable, nil
}

func (p *Provider) ID() string {
	return p.id
}

func (p *Provider) Type() string {
	return "openai"
}

func (p *Provider) IsHealthy() bool {
	return true
}

func (p *Provider) TestConnection(ctx context.Context) error {
	p.mu.RLock()
	var key string
	if len(p.apiKeys) > 0 {
		key = p.apiKeys[0]
	}
	headers := p.headers
	baseURL := p.baseURL
	p.mu.RUnlock()

	return TestAPIKey(ctx, baseURL, key, headers)
}

func (p *Provider) TestAccount(ctx context.Context, accID string) error {
	p.mu.RLock()
	var key string
	if p.accountKeys != nil {
		key = p.accountKeys[accID]
	}
	if key == "" && len(p.apiKeys) > 0 {
		key = p.apiKeys[0]
	}
	headers := p.headers
	baseURL := p.baseURL
	p.mu.RUnlock()

	return TestAPIKey(ctx, baseURL, key, headers)
}

// TestAPIKey checks if an API key / endpoint is reachable and authenticates.
func TestAPIKey(ctx context.Context, baseURL, apiKey string, headers map[string]string) error {
	if err := ValidateBaseURL(baseURL); err != nil {
		return err
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	modelsURL := baseURL + "/models"

	req, err := http.NewRequestWithContext(ctx, "GET", modelsURL, nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("x-api-key", apiKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connection error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return nil
	}

	// If models returned 404 or 405, fall back to chat completions ping
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		chatURL := baseURL + "/chat/completions"
		pingBody := []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"ping"}],"max_tokens":1}`)
		pingReq, pErr := http.NewRequestWithContext(ctx, "POST", chatURL, bytes.NewReader(pingBody))
		if pErr == nil {
			pingReq.Header.Set("Content-Type", "application/json")
			if apiKey != "" {
				pingReq.Header.Set("Authorization", "Bearer "+apiKey)
				pingReq.Header.Set("x-api-key", apiKey)
			}
			for k, v := range headers {
				pingReq.Header.Set(k, v)
			}
			pingResp, pingErr := client.Do(pingReq)
			if pingErr == nil {
				defer pingResp.Body.Close()
				if pingResp.StatusCode == http.StatusOK || pingResp.StatusCode == http.StatusBadRequest {
					return nil
				}
				if pingResp.StatusCode == http.StatusUnauthorized || pingResp.StatusCode == http.StatusForbidden {
					return fmt.Errorf("authentication failed: HTTP %d", pingResp.StatusCode)
				}
			}
		}
	}

	body, _ := io.ReadAll(resp.Body)
	errMsg := strings.TrimSpace(string(body))
	if len(errMsg) > 200 {
		errMsg = errMsg[:200] + "..."
	}
	if errMsg == "" {
		errMsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("%s", errMsg)
}

// FetchModelsDirect retrieves model IDs directly from /models.
func FetchModelsDirect(ctx context.Context, baseURL, apiKey string, headers map[string]string) ([]string, error) {
	if err := ValidateBaseURL(baseURL); err != nil {
		return nil, err
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	modelsURL := baseURL + "/models"

	req, err := http.NewRequestWithContext(ctx, "GET", modelsURL, nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("x-api-key", apiKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var data struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}

	var models []string
	for _, m := range data.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	return models, nil
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	if p.noEnabledAccounts() {
		return p.noEnabledAccountsResponse()
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal request: %w", err)
	}

	url := p.baseURL + "/chat/completions"

	p.mu.RLock()
	keyCount := len(p.apiKeys)
	p.mu.RUnlock()

	attempts := keyCount
	if attempts <= 0 {
		attempts = 1
	}

	var lastErr error
	var lastStatusCode int

	for i := 0; i < attempts; i++ {
		key := p.nextKey()
		httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
		if err != nil {
			return nil, false, 0, fmt.Errorf("create request: %w", err)
		}

		httpReq.Header.Set("Content-Type", "application/json")
		if key != "" {
			httpReq.Header.Set("Authorization", "Bearer "+key)
		}
		for k, v := range p.headers {
			httpReq.Header.Set(k, v)
		}

		// Every provider path stamps x-session-id, the header OpenCode itself
		// uses: upstreams ignore unknown headers, so one global step keeps
		// conversation identity consistent. Command Code additionally requires
		// a session id on /provider/v1/chat/completions (GOAT/Pro/Max reject
		// requests without one with 400 session_id_required). Resolve it from
		// an explicitly configured p.headers x-session-id first (never
		// overwrite it), else the inbound OpenCode session id, else a stable
		// derived value. The official Command Code CLI 1.100.0 sends only
		// x-session-id — never CommandCode-Session-Id (zero matches in
		// cli.mjs) — so we do not send that header either. See
		// https://commandcode.ai/docs/provider#headers-accepted.
		if httpReq.Header.Get("x-session-id") == "" {
			if sid := chatSessionID(key, req); sid != "" {
				httpReq.Header.Set("x-session-id", sid)
			}
		}

		resp, err := p.client.Do(httpReq)
		if err != nil {
			lastErr = fmt.Errorf("upstream call failed: %w", err)
			lastStatusCode = http.StatusBadGateway
			continue
		}

		if resp.StatusCode == 429 || resp.StatusCode == 402 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode >= 500 {
			// Command Code Go-plan accounts (and CLI-only models) answer 403/404
			// on the documented chat endpoint; fall back to the /alpha/generate
			// CLI endpoint which serves them.
			if (resp.StatusCode == 403 || resp.StatusCode == 404) && isCommandCodeProvider(p.id) && key != "" {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
				resp.Body.Close()
				return p.commandCodeAlpha(ctx, req, key, p.baseURL)
			}
			if attempts > 1 && i+1 < attempts {
				log.Printf("[openai] Provider %s key hit %d, failing over to next key (%d/%d)", p.id, resp.StatusCode, i+1, attempts)
				resp.Body.Close()
				continue
			}
		}

		isStream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
		return resp.Body, isStream, resp.StatusCode, nil
	}

	return nil, false, lastStatusCode, lastErr
}

func (p *Provider) SupportsAnthropic() bool {
	return p.id == "agentrouter" || strings.Contains(p.baseURL, "agentrouter.org")
}

// chatSessionID resolves the x-session-id value for the OpenAI-compatible
// chat path. A genuine OpenCode CLI request carries its own session id inbound
// (captured on ChatRequest.SessionID by CaptureInboundHeaders); forward it
// unchanged so upstreams see the same conversation identity. When no inbound
// id exists, fall back to the conversation-stable hash the Command Code
// /alpha/generate path uses (tenant key + system text + messages), so the
// header is always present and stable per conversation. These ids are UUID
// hashes, not the CLI's random sess_<16hex> shape; that deviation is
// deliberate so one conversation keeps a single identity across retries.
// This does not redesign the alpha path's hash semantics.
func chatSessionID(apiKey string, req *providers.ChatRequest) string {
	if sid := strings.TrimSpace(req.SessionID); sid != "" {
		return sid
	}
	var systemParts []string
	msgs := make([]interface{}, 0, len(req.Messages))
	for _, m := range chatMessagesAsMaps(req.Messages) {
		switch m["role"] {
		case "system", "developer":
			if t := ccContentText(m["content"]); t != "" {
				systemParts = append(systemParts, t)
			}
		default:
			msgs = append(msgs, m)
		}
	}
	return ccSessionID(apiKey, strings.Join(systemParts, "\n\n"), msgs)
}

// isCommandCodeProvider reports whether the provider id is Command Code, whose
// Go-plan/CLI-only requests need the /alpha/generate fallback.
func isCommandCodeProvider(id string) bool {
	return id == "commandcode" || id == "command-code" || id == "cmd"
}

func (p *Provider) AnthropicMessages(ctx context.Context, body []byte, incomingHeaders http.Header) (io.ReadCloser, bool, int, error) {
	if p.noEnabledAccounts() {
		return p.noEnabledAccountsResponse()
	}
	url := p.baseURL + "/messages"

	p.mu.RLock()
	keyCount := len(p.apiKeys)
	p.mu.RUnlock()

	attempts := keyCount
	if attempts <= 0 {
		attempts = 1
	}

	var lastErr error
	var lastStatusCode int

	for i := 0; i < attempts; i++ {
		key := p.nextKey()
		httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
		if err != nil {
			return nil, false, 0, fmt.Errorf("create request: %w", err)
		}

		httpReq.Header.Set("Content-Type", "application/json")
		if key != "" {
			httpReq.Header.Set("Authorization", "Bearer "+key)
		}
		for k, v := range p.headers {
			httpReq.Header.Set(k, v)
		}
		if v := incomingHeaders.Get("anthropic-version"); v != "" {
			httpReq.Header.Set("anthropic-version", v)
		} else {
			httpReq.Header.Set("anthropic-version", "2023-06-01")
		}
		if v := incomingHeaders.Get("anthropic-beta"); v != "" {
			httpReq.Header.Set("anthropic-beta", v)
		}

		resp, err := p.client.Do(httpReq)
		if err != nil {
			lastErr = fmt.Errorf("upstream call failed: %w", err)
			lastStatusCode = http.StatusBadGateway
			continue
		}

		if resp.StatusCode == 429 || resp.StatusCode == 402 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode >= 500 {
			if attempts > 1 && i+1 < attempts {
				log.Printf("[openai] Provider %s key hit %d on AnthropicMessages, failing over to next key (%d/%d)", p.id, resp.StatusCode, i+1, attempts)
				resp.Body.Close()
				continue
			}
		}

		isStream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
		return resp.Body, isStream, resp.StatusCode, nil
	}

	return nil, false, lastStatusCode, lastErr
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	if p.noEnabledAccounts() {
		return nil, fmt.Errorf("no enabled accounts for provider %s", p.id)
	}
	url := p.baseURL + "/models"
	httpReq, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	if key := p.nextKey(); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range p.headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch models, status: %d", resp.StatusCode)
	}

	var data struct {
		Data []providers.ModelInfo `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}

	return data.Data, nil
}

func (p *Provider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	if p.noEnabledAccounts() {
		return nil, fmt.Errorf("no enabled accounts for provider %s", p.id)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal embedding request: %w", err)
	}

	url := p.baseURL + "/embeddings"
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create embedding request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	if key := p.nextKey(); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute embedding request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("upstream embeddings error (%d): %s", resp.StatusCode, string(errBody))
	}

	var embResp providers.EmbeddingResponse
	if err := json.NewDecoder(resp.Body).Decode(&embResp); err != nil {
		return nil, fmt.Errorf("decode embedding response: %w", err)
	}

	return &embResp, nil
}
