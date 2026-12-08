package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/netx"
	"github.com/ziuus/goroute/pkg/pool"
	"github.com/ziuus/goroute/pkg/providers"
	_ "modernc.org/sqlite"
)

// UserAgent is the value the OpenCode CLI sends (du(n) in the binary):
// "opencode/${channel}/${version}/${client}" with channel "latest",
// version 2.4.3 and client name "cli" (O1).
const UserAgent = "opencode/latest/2.4.3/cli"

// ClientName is the value of x-opencode-client (O1 = "cli").
const ClientName = "cli"

// ProjectGlobal is the project id the CLI uses when no project is resolved.
const ProjectGlobal = "global"

// PublicKey is the placeholder credential the CLI uses when no account or API
// key is configured (the free tier): the provider's key becomes "public" and
// it is still sent as a bearer token.
const PublicKey = "public"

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

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// canonicalPath resolves a directory to an absolute, symlink-free path.
func canonicalPath(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return filepath.Clean(abs)
}

// git runs a git command in dir, returning trimmed stdout or "" on failure.
// A short timeout keeps a hung git process from stalling provider startup.
func git(dir string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var (
	scpRemoteRe = regexp.MustCompile(`^(?:[^@/:]+@)?([^/:]+):(.+)$`)
	gitSuffixRe = regexp.MustCompile(`\.git/?$`)
)

// normalizeRemote reduces a git remote URL to "host/owner/repo", matching the
// CLI's normalization: host lowercased, leading slashes and a .git suffix
// stripped, trailing slashes removed. Returns "" for local/file remotes.
func normalizeRemote(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	var host, path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Hostname() == "" || u.Scheme == "file" {
			return ""
		}
		host, path = u.Hostname(), u.Path
	} else if m := scpRemoteRe.FindStringSubmatch(remote); m != nil {
		host, path = m[1], m[2]
	} else {
		return ""
	}
	path = strings.TrimLeft(path, "/")
	path = gitSuffixRe.ReplaceAllString(path, "")
	path = strings.TrimRight(path, "/")
	if host == "" || path == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}

// gitRemote returns the origin remote URL, falling back to the first remote.
func gitRemote(dir string) string {
	if r := git(dir, "remote", "get-url", "origin"); r != "" {
		return r
	}
	if names := git(dir, "remote"); names != "" {
		first := strings.Fields(names)[0]
		return git(dir, "remote", "get-url", first)
	}
	return ""
}

// readMarker returns the id stored in the repo's "opencode" marker file.
func readMarker(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "opencode"))
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(b))
	if id == "" || strings.ContainsAny(id, "\x00\x1f\x7f") {
		return ""
	}
	return id
}

// ProjectID returns the project id the OpenCode CLI would send for a directory.
//
// The CLI resolves it in this order (Project.resolve in the binary):
//  1. an "opencode" marker file at the repo root, used verbatim;
//  2. the git remote URL, hashed as sha1("git-remote:host/owner/repo");
//  3. the root commit hash;
//  4. otherwise sha1("directory:"+canonicalPath).
//
// Steps 1-3 only apply inside a git repository. These values were verified
// against real project ids from a local OpenCode install.
func ProjectID(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ProjectGlobal
	}
	canonical := canonicalPath(dir)

	if root := git(canonical, "rev-parse", "--show-toplevel"); root != "" {
		root = canonicalPath(root)
		if id := readMarker(root); id != "" {
			return id
		}
		if norm := normalizeRemote(gitRemote(root)); norm != "" {
			return sha1Hex("git-remote:" + norm)
		}
		if commits := git(root, "rev-list", "--max-parents=0", "HEAD"); commits != "" {
			if rootCommit := strings.Fields(commits)[0]; rootCommit != "" {
				return rootCommit
			}
		}
		return sha1Hex("directory:" + root)
	}

	return sha1Hex("directory:" + canonical)
}

type harnessConfig struct {
	prompt string
	tools  []interface{}
}

type localOpenCodeCredential struct {
	access  string
	orgID   string
	expires int64 // unix ms; 0 means unknown
}

type Provider struct {
	id          string
	baseURL     string
	apiKeys     []string
	accountKeys map[string]string
	strategy    string
	counter     uint64
	projectID   string
	headers     map[string]string
	apiCache    *modelAPIs
	harness     harnessConfig
	localCred   localOpenCodeCredential
	localCredAt time.Time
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
	p := &Provider{
		id:          id,
		baseURL:     baseURL,
		apiKeys:     apiKeys,
		accountKeys: make(map[string]string),
		projectID:   ProjectID(wd),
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
	p.loadHarnessFromEnv()
	// Reserved config-only keys: used to load harness files, never sent upstream.
	for k := range p.headers {
		lk := strings.ToLower(k)
		if lk == "x-goroute-harness-prompt-file" || lk == "x-goroute-harness-tools-file" {
			delete(p.headers, k)
		}
	}
	return p
}

// SetHarness configures the harness prompt/tools injected into Responses
// requests so they match the official OpenCode client shape (needed for the
// free tier). The prompt is the developer message text; tools is the
// Responses-API tool list. Either may be empty.
// RenderHarnessPrompt renders the OpenCode harness prompt template the same way
// the upstream source does: ${OPENCODE_TOOL_GUIDANCE} is replaced based on the
// available tool names (shell/write/edit).
func RenderHarnessPrompt(prompt string, tools []interface{}) string {
	if prompt == "" || !strings.Contains(prompt, "${OPENCODE_TOOL_GUIDANCE}") {
		return prompt
	}
	names := toolNames(tools)
	var instructions []string
	if names["shell"] {
		instructions = append(instructions,
			"- Prefer dedicated tools over shell commands; fall back to the shell when a tool cannot do what you need.",
			"- Do not chain shell commands with separators like `echo \"====\";` or `printf '---'`; the output becomes noisy in a way that makes the user's side of the conversation worse.",
		)
	}
	if names["write"] {
		instructions = append(instructions,
			"- Use the write tool to create files or completely replace their content. Prefer using the edit tool for targeted changes.",
		)
	}
	if names["edit"] {
		instructions = append(instructions,
			"- Use the edit tool for targeted changes to existing text files. It replaces the exact text in `oldString` with `newString`, and the values must differ. By default, `oldString` must occur exactly once. If it occurs multiple times, include more surrounding context to make it unique or set `replaceAll` to true to replace every occurrence.",
		)
	}
	return strings.ReplaceAll(prompt, "${OPENCODE_TOOL_GUIDANCE}", strings.Join(instructions, "\n"))
}

func toolNames(tools []interface{}) map[string]bool {
	out := map[string]bool{}
	for _, t := range tools {
		m, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _ := m["name"].(string); name != "" {
			out[name] = true
			continue
		}
		if fn, ok := m["function"].(map[string]interface{}); ok {
			if name, _ := fn["name"].(string); name != "" {
				out[name] = true
			}
		}
	}
	return out
}

func (p *Provider) SetHarness(prompt string, tools []interface{}) {
	prompt = RenderHarnessPrompt(strings.TrimSpace(prompt), tools)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.harness = harnessConfig{prompt: prompt, tools: tools}
}

// loadHarnessFromEnv loads harness config from environment variables:
//
//	OPENCODE_HARNESS_PROMPT or OPENCODE_HARNESS_PROMPT_FILE for the developer prompt
//	OPENCODE_HARNESS_TOOLS_FILE for a JSON array of Responses tool definitions
func (p *Provider) loadHarnessFromEnv() {
	prompt := os.Getenv("OPENCODE_HARNESS_PROMPT")
	if f := os.Getenv("OPENCODE_HARNESS_PROMPT_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			prompt = string(b)
		} else {
			log.Printf("[opencode] failed to read OPENCODE_HARNESS_PROMPT_FILE %s: %v", f, err)
		}
	}
	var tools []interface{}
	if f := os.Getenv("OPENCODE_HARNESS_TOOLS_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			if err := json.Unmarshal(b, &tools); err != nil {
				log.Printf("[opencode] failed to parse OPENCODE_HARNESS_TOOLS_FILE %s: %v", f, err)
			}
		} else {
			log.Printf("[opencode] failed to read OPENCODE_HARNESS_TOOLS_FILE %s: %v", f, err)
		}
	}

	// Provider config can pass file paths via reserved headers (stripped below).
	p.mu.RLock()
	promptFile := headerValue(p.headers, "x-goroute-harness-prompt-file")
	toolsFile := headerValue(p.headers, "x-goroute-harness-tools-file")
	p.mu.RUnlock()
	if promptFile != "" {
		if b, err := os.ReadFile(promptFile); err == nil {
			prompt = string(b)
		} else {
			log.Printf("[opencode] failed to read harness prompt file %s: %v", promptFile, err)
		}
	}
	if toolsFile != "" {
		if b, err := os.ReadFile(toolsFile); err == nil {
			if err := json.Unmarshal(b, &tools); err != nil {
				log.Printf("[opencode] failed to parse harness tools file %s: %v", toolsFile, err)
			}
		} else {
			log.Printf("[opencode] failed to read harness tools file %s: %v", toolsFile, err)
		}
	}

	if strings.TrimSpace(prompt) != "" || len(tools) > 0 {
		p.SetHarness(prompt, tools)
	}
}

func headerValue(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func (p *Provider) harnessConfig() harnessConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.harness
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

// authForRequest returns the bearer token and (optionally) org id to use.
// Precedence: explicitly configured API key(s) win; otherwise fall back to the
// local OpenCode CLI credential stored in opencode.db (if present/readable).
// When neither exists, the caller falls back to the free-tier "public" key.
func (p *Provider) authForRequest() (key, orgID string) {
	if k := p.nextKey(); k != "" {
		return k, ""
	}
	cred := p.localOpenCodeAuth()
	return cred.access, cred.orgID
}

const localOpenCodeCredTTL = 30 * time.Second

func (p *Provider) localOpenCodeAuth() localOpenCodeCredential {
	p.mu.RLock()
	cached := p.localCred
	cachedAt := p.localCredAt
	p.mu.RUnlock()
	if cached.access != "" && time.Since(cachedAt) < localOpenCodeCredTTL {
		return cached
	}
	cred := readLocalOpenCodeCredential()
	p.mu.Lock()
	p.localCred = cred
	p.localCredAt = time.Now()
	p.mu.Unlock()
	return cred
}

func readLocalOpenCodeCredential() localOpenCodeCredential {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return localOpenCodeCredential{}
	}
	dbPath := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if _, err := os.Stat(dbPath); err != nil {
		return localOpenCodeCredential{}
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_busy_timeout=1000")
	if err != nil {
		return localOpenCodeCredential{}
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	row := db.QueryRow(`SELECT value FROM credential WHERE integration_id='opencode' AND active=1 ORDER BY time_updated DESC LIMIT 1`)
	var raw string
	if err := row.Scan(&raw); err != nil || strings.TrimSpace(raw) == "" {
		return localOpenCodeCredential{}
	}
	var v struct {
		Access   string `json:"access"`
		Expires  int64  `json:"expires"`
		Metadata struct {
			OrgID string `json:"orgID"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return localOpenCodeCredential{}
	}
	// Skip obviously expired tokens (expires is unix ms). If missing, still try.
	if v.Expires > 0 && time.Now().UnixMilli() > v.Expires {
		return localOpenCodeCredential{}
	}
	return localOpenCodeCredential{access: strings.TrimSpace(v.Access), orgID: strings.TrimSpace(v.Metadata.OrgID), expires: v.Expires}
}

func (p *Provider) ID() string { return p.id }

func (p *Provider) Type() string { return "opencode" }

func (p *Provider) IsHealthy() bool { return true }

// cliHeaders builds the per-request header set the CLI attaches to inference
// calls for one session. Captured from a real request: every session header
// carries the full "ses_..." id (the CLI only strips the prefix when the id
// matches ^ses_[0-9a-f]{64}$, which ours does not), the session header is
// lowercase, and W3C/b3 trace context is propagated.
func (p *Provider) cliHeaders(sessionID, orgID string) map[string]string {
	p.mu.RLock()
	projectID := p.projectID
	headers := p.headers
	p.mu.RUnlock()

	out := make(map[string]string, len(headers)+9)
	for k, v := range headers {
		out[k] = v
	}
	out["x-opencode-session-id"] = sessionID
	out["x-session-affinity"] = sessionID
	out["x-session-id"] = sessionID
	out["x-opencode-project"] = projectID
	out["x-opencode-session"] = sessionID
	out["x-opencode-client"] = ClientName
	if org := p.orgID(); org != "" {
		out["x-opencode-org-id"] = org
	} else if orgID != "" {
		out["x-opencode-org-id"] = orgID
	}
	traceID, spanID := newTraceContext()
	out["traceparent"] = fmt.Sprintf("00-%s-%s-01", traceID, spanID)
	out["b3"] = fmt.Sprintf("%s-%s-1", traceID, spanID)
	return out
}

// orgID returns the organization id sent as x-opencode-org-id, taken from the
// caller's headers when configured.
func (p *Provider) orgID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for k, v := range p.headers {
		if strings.EqualFold(k, "x-opencode-org-id") {
			return v
		}
	}
	return ""
}

// newTraceContext returns a random 32-hex trace id and 16-hex span id, the
// shapes the CLI puts in traceparent and b3.
func newTraceContext() (traceID, spanID string) {
	t := make([]byte, 16)
	s := make([]byte, 8)
	_, _ = rand.Read(t)
	_, _ = rand.Read(s)
	return hex.EncodeToString(t), hex.EncodeToString(s)
}

// applyHeaders sets auth plus the CLI headers on a request. The CLI always
// sends a bearer token; with no configured key it sends the free-tier
// placeholder "public".
func (p *Provider) applyHeaders(req *http.Request, key, sessionID, orgID string) {
	if key == "" {
		key = PublicKey
	}
	req.Header.Set("Authorization", "Bearer "+key)
	for k, v := range p.cliHeaders(sessionID, orgID) {
		req.Header.Set(k, v)
	}
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	// Pick the wire protocol the model actually exposes. subq and the gpt
	// family are Responses-only, claude models speak Anthropic messages, and
	// the rest take chat completions. The mapping comes from the hosted
	// /models catalog, falling back to name heuristics.
	kinds := p.kindsFor(req.Model)
	if hasKind(kinds, apiResponses) && !hasKind(kinds, apiChatCompletions) {
		return p.doResponses(req)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal request: %w", err)
	}

	url := p.baseURL + "/chat/completions"
	sessionID := newSessionID()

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
		key, orgID := p.authForRequest()
		if key == "" {
			key = PublicKey
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return nil, false, 0, fmt.Errorf("create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		p.applyHeaders(httpReq, key, sessionID, orgID)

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

// SupportsAnthropic reports whether the provider can pass Anthropic
// /v1/messages payloads through natively. The hosted inference endpoint
// exposes a messages API for the claude models it serves.
func (p *Provider) SupportsAnthropic() bool { return true }

// AnthropicMessages forwards an Anthropic messages payload to the hosted
// messages endpoint, attaching the same CLI headers as every other call.
func (p *Provider) AnthropicMessages(ctx context.Context, body []byte, incomingHeaders http.Header) (io.ReadCloser, bool, int, error) {
	sessionID := newSessionID()
	key, orgID := p.authForRequest()
	if key == "" {
		key = PublicKey
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/messages", bytes.NewReader(body))
	if err != nil {
		return nil, false, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if v := incomingHeaders.Get("anthropic-version"); v != "" {
		httpReq.Header.Set("anthropic-version", v)
	} else {
		httpReq.Header.Set("anthropic-version", "2023-06-01")
	}
	if v := incomingHeaders.Get("anthropic-beta"); v != "" {
		httpReq.Header.Set("anthropic-beta", v)
	}
	p.applyHeaders(httpReq, key, sessionID, orgID)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	isStream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	return resp.Body, isStream, resp.StatusCode, nil
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	key, orgID := p.authForRequest()
	p.applyHeaders(httpReq, key, newSessionID(), orgID)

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
	key, orgID := p.authForRequest()
	p.applyHeaders(httpReq, key, newSessionID(), orgID)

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
