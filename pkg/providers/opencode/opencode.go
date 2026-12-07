package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/netx"
	"github.com/ziuus/goroute/pkg/pool"
	"github.com/ziuus/goroute/pkg/providers"
)

// UserAgent is the value the OpenCode CLI sends (du(n) in the binary):
// "opencode/${channel}/${version}/${client}" with channel "latest",
// version 2.4.3 and client name "cli" (O1).
const UserAgent = "opencode/latest/2.4.3/cli"

// ClientName is the value of x-opencode-client (O1 = "cli").
const ClientName = "cli"

// ProjectGlobal is the project id the CLI uses when no project is resolved.
const ProjectGlobal = "global"

// idAlphabet is the character set the CLI's identifier generator samples from.
const idAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// generator state mirrors the CLI's Xj(e, n=Date.now()): the millisecond
// timestamp and a per-millisecond counter are packed into 48 bits, bit-inverted
// and rendered as 6 hex bytes, followed by random base62 characters.
var (
	genMu    sync.Mutex
	genLast  int64
	genCount int
)

func ascendingHex(now int64, count int) string {
	v := uint64(now)*0x1000 + uint64(count)
	inv := ^v
	buf := make([]byte, 6)
	for i := 0; i < 6; i++ {
		buf[i] = byte(inv >> (40 - 8*i))
	}
	return hex.EncodeToString(buf)
}

func randomBase62(n int) string {
	buf := make([]byte, n)
	out := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		for i := range out {
			out[i] = '0'
		}
		return string(out)
	}
	for i, b := range buf {
		out[i] = idAlphabet[int(b)%len(idAlphabet)]
	}
	return string(out)
}

// newSessionID returns an id shaped like the CLI's session ids:
// "ses_" + 12 ascending hex characters + 14 random base62 characters.
func newSessionID() string {
	genMu.Lock()
	defer genMu.Unlock()
	now := time.Now().UnixMilli()
	if now != genLast {
		genLast = now
		genCount = 0
	}
	genCount++
	return "ses_" + ascendingHex(now, genCount) + randomBase62(14)
}

// affinityKey is the prompt cache key: the CLI strips the "ses_" prefix.
func affinityKey(sessionID string) string {
	return strings.TrimPrefix(sessionID, "ses_")
}

// ProjectID returns a project id for a directory, shaped like the CLI's
// "prj_" + base62 identifiers.
//
// OpenCode itself resolves the id from the git repo (remote URL, an
// "opencode" marker file, or the root commit) or from a hash of the canonical
// directory, with the result cached in its SQLite database. The exact hash
// input is not published, and reverse-engineering it from the bundled binary
// was inconclusive, so this is a best-effort approximation: a stable SHA-256
// mapping of the canonical path. It is consistent per directory, which is what
// the x-opencode-project header needs, but it will not match the CLI's id for
// the same directory.
func ProjectID(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ProjectGlobal
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	sum := sha256.Sum256([]byte(dir))
	out := make([]byte, 56)
	for i := range out {
		out[i] = idAlphabet[int(sum[i%len(sum)])%len(idAlphabet)]
	}
	return "prj_" + string(out)
}

type Provider struct {
	id          string
	baseURL     string
	apiKeys     []string
	accountKeys map[string]string
	strategy    string
	counter     uint64
	projectID   string
	sessionID   string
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

func NewProvider(id, baseURL, apiKey string, headers map[string]string) *Provider {
	var keys []string
	if apiKey != "" {
		keys = append(keys, apiKey)
	}
	return NewProviderWithKeys(id, baseURL, keys, headers)
}

func NewProviderWithKeys(id, baseURL string, apiKeys []string, headers map[string]string) *Provider {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://opencode.ai/inference/openai/v1"
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	h := make(map[string]string)
	for k, v := range headers {
		h[k] = v
	}
	// Fill CLI-identity headers only when the caller hasn't overridden them.
	defaults := map[string]string{
		"User-Agent":        UserAgent,
		"x-opencode-client": ClientName,
	}
	for k, v := range defaults {
		found := false
		for existing := range h {
			if strings.EqualFold(existing, k) {
				found = true
				break
			}
		}
		if !found {
			h[k] = v
		}
	}
	wd, _ := os.Getwd()
	return &Provider{
		id:          id,
		baseURL:     baseURL,
		apiKeys:     apiKeys,
		accountKeys: make(map[string]string),
		projectID:   ProjectID(wd),
		sessionID:   newSessionID(),
		headers:     h,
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
	if bestKey := pl.SelectBestAccount(p.apiKeys); bestKey != "" {
		return bestKey
	}
	k := p.apiKeys[p.counter%uint64(len(p.apiKeys))]
	p.counter++
	return k
}

func (p *Provider) ID() string { return p.id }

func (p *Provider) Type() string { return "opencode" }

func (p *Provider) IsHealthy() bool { return true }

// cliHeaders builds the per-request header set the CLI attaches to inference
// calls: x-opencode-session-id, x-session-affinity (the cache key), X-Session-Id,
// User-Agent, x-opencode-project, x-opencode-session and x-opencode-client.
func (p *Provider) cliHeaders(extra map[string]string) map[string]string {
	p.mu.RLock()
	sessionID := p.sessionID
	projectID := p.projectID
	headers := p.headers
	p.mu.RUnlock()

	affinity := affinityKey(sessionID)
	out := make(map[string]string, len(headers)+6)
	for k, v := range headers {
		out[k] = v
	}
	out["x-opencode-session-id"] = sessionID
	out["x-session-affinity"] = affinity
	out["X-Session-Id"] = affinity
	out["x-opencode-project"] = projectID
	out["x-opencode-session"] = affinity
	out["x-opencode-client"] = ClientName
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func (p *Provider) applyHeaders(req *http.Request, key string) {
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range p.cliHeaders(nil) {
		req.Header.Set(k, v)
	}
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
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
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return nil, false, 0, fmt.Errorf("create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		p.applyHeaders(httpReq, key)

		resp, err := p.client.Do(httpReq)
		if err != nil {
			lastErr = fmt.Errorf("upstream call failed: %w", err)
			lastStatusCode = http.StatusBadGateway
			continue
		}

		if resp.StatusCode == 429 || resp.StatusCode == 402 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode >= 500 {
			if attempts > 1 && i+1 < attempts {
				log.Printf("[opencode] Provider %s key hit %d, failing over to next key (%d/%d)", p.id, resp.StatusCode, i+1, attempts)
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
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	p.applyHeaders(httpReq, p.nextKey())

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
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal embedding request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/embeddings", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create embedding request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	p.applyHeaders(httpReq, p.nextKey())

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
