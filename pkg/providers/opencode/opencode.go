package opencode

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"database/sql"
	_ "embed"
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
	"github.com/ziuus/goroute/pkg/sessionstore"
	_ "modernc.org/sqlite"
)

// UserAgent is the value the OpenCode CLI sends (du(n) in the binary):
// "opencode/${channel}/${version}/${client}" with channel "latest",
// version 2.4.3 and client name "cli" (O1).
const UserAgent = "opencode/latest/2.4.3/cli"

// AnonymousUserAgent is the User-Agent a genuine OpenCode CLI 2.4.6 sends
// on anonymous (Bearer public) inference requests, captured live from
// `opencode2 run --standalone -m opencode/hy4-flash-free` with an empty
// HOME. Anonymous requests present this identity; authenticated requests
// keep UserAgent above unchanged.
const AnonymousUserAgent = "opencode/latest/2.4.6/cli"

// anonymousMaxCompletionTokens is the max_completion_tokens the genuine
// CLI puts on its anonymous streamed chat requests (captured live).
const anonymousMaxCompletionTokens = 65536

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
//
// The per-millisecond counter is kept small (<=16): upstream decodes
// the prefix and rejects sessions with a non-small counter (9router
// live probes: counter 0-16 pass, >=100 fail). When a burst would
// exceed that within one millisecond, minting waits for the next
// millisecond instead. Stable per-conversation minting (see
// session.go) makes this rare in practice.
func newSessionID() string {
	genMu.Lock()
	defer genMu.Unlock()
	now := time.Now().UnixMilli()
	for now == genLast && genCount >= 16 {
		time.Sleep(time.Millisecond)
		now = time.Now().UnixMilli()
	}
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

// Embedded default harness copies, so a single static binary carries a working
// harness with no sidecar files. These are byte-identical copies of the live
// operator files (~/.goroute/opencode-harness-prompt.txt and
// ~/.goroute/opencode-harness-tools.json at copy time); refresh them by
// re-copying those files, not by hand-editing. The prompt stays in template
// form (${OPENCODE_TOOL_GUIDANCE} placeholder preserved when present) so
// RenderHarnessPrompt guidance expansion still applies.

//go:embed harness_prompt.txt
var embeddedHarnessPrompt string

//go:embed harness_tools.json
var embeddedHarnessToolsJSON []byte

func embeddedHarnessTools() []interface{} {
	var tools []interface{}
	if err := json.Unmarshal(embeddedHarnessToolsJSON, &tools); err != nil {
		log.Printf("[opencode] failed to parse embedded harness tools: %v", err)
		return nil
	}
	return tools
}

type localOpenCodeCredential struct {
	access  string
	refresh string
	orgID   string
	server  string
	expires int64 // unix ms; 0 means unknown
}

type Provider struct {
	id          string
	baseURL     string
	apiKeys     []string
	accountKeys map[string]string
	strategy    string
	counter     uint64
	headers     map[string]string
	apiCache    *modelAPIs
	harness     harnessConfig
	localCred   localOpenCodeCredential
	localCredAt time.Time
	client      *http.Client
	// freeClient is the uTLS TLS-fingerprint client used unconditionally
	// for anonymous free-lane inference (see tls_fingerprint.go). Built
	// at construction and immutable afterwards.
	freeClient *http.Client
	// sess holds the stable per-conversation upstream session ids (see
	// session.go); lazily created for zero-value providers.
	sess *sessionstore.Store[string]
	// retry* bound the free-lane transient-overload retry (see
	// retry.go). Zero means the defaults; set at construction.
	retryMaxAttempts int
	retryBaseDelay   time.Duration
	retryMaxDelay    time.Duration
	// uaOverridden records that the caller configured User-Agent, so the
	// anonymous-lane CLI identity must not replace it.
	uaOverridden bool
	// retryAfter* hold the most recent upstream Retry-After parsed on
	// the free lane (see RetryAfter in retry.go). Guarded separately
	// from mu: the caller's router reads it immediately after a failed
	// ChatCompletion, so a short freshness window bounds staleness.
	retryAfterMu     sync.Mutex
	lastRetryAfter   time.Duration
	lastRetryAfterAt time.Time
	mu               sync.RWMutex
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
	uaOverridden := false
	defaults := map[string]string{
		"User-Agent":        UserAgent,
		"x-opencode-client": ClientName,
	}
	for k, v := range defaults {
		found := false
		for existing := range h {
			if strings.EqualFold(existing, k) {
				found = true
				if k == "User-Agent" {
					uaOverridden = true
				}
				break
			}
		}
		if !found {
			h[k] = v
		}
	}
	transportOpts := netx.TransportOptions{
		ProviderID:            id,
		ResponseHeaderTimeout: 300 * time.Second,
		IdleConnTimeout:       120 * time.Second,
	}
	p := &Provider{
		id:           id,
		baseURL:      baseURL,
		apiKeys:      apiKeys,
		accountKeys:  make(map[string]string),
		headers:      h,
		uaOverridden: uaOverridden,
		sess:         sessionstore.New[string](),
		client: &http.Client{
			// netx applies the configured proxy (global or per-provider) so a
			// SOCKS5 egress hop needs no per-provider plumbing.
			Transport: netx.NewTransport(transportOpts),
			Timeout:   0,
		},
		// TLS fingerprint impersonation for the anonymous free lane is
		// unconditional (see tls_fingerprint.go): no env/header switch.
		// Built eagerly so inferenceClient never has to race-construct
		// a client.
		freeClient: &http.Client{
			Transport: netx.NewUTLSTransport(transportOpts),
			Timeout:   0,
		},
	}
	p.loadHarnessFromEnv()
	// Reserved config-only keys: used to load harness files, never sent
	// upstream. The legacy x-goroute-tls-fingerprint key is stripped the
	// same way: the switch it used to control no longer exists, and the
	// header must not leak upstream.
	for k := range p.headers {
		lk := strings.ToLower(k)
		if lk == "x-goroute-harness-prompt-file" || lk == "x-goroute-harness-tools-file" || lk == "x-goroute-tls-fingerprint" {
			delete(p.headers, k)
		}
	}
	return p
}

// SetHarness configures the harness prompt/tools injected into upstream
// requests (both the Responses surface and free-lane chat-completions) so they
// match the official OpenCode client shape (needed for the free tier). The
// prompt is the developer message text; tools is the Responses-API tool list.
// Either may be empty.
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

// loadHarnessFromEnv loads harness config per component (prompt and tools
// independently), highest precedence first:
//
//	OPENCODE_HARNESS_PROMPT_FILE / OPENCODE_HARNESS_PROMPT for the developer prompt
//	OPENCODE_HARNESS_TOOLS_FILE for a JSON array of Responses tool definitions
//	reserved provider-config headers x-goroute-harness-prompt-file /
//	x-goroute-harness-tools-file (stripped by the caller after use)
//	embedded defaults (harness_prompt.txt / harness_tools.json)
//
// A configured file that cannot be read or parsed falls through to the next
// source (ultimately the embedded default) instead of leaving the harness
// empty, so a config copied from another machine with stale absolute paths
// stays harmless. Failures are reported in a single log line at construction.
func (p *Provider) loadHarnessFromEnv() {
	// Provider config can pass file paths via reserved headers (stripped below).
	p.mu.RLock()
	promptFile := headerValue(p.headers, "x-goroute-harness-prompt-file")
	toolsFile := headerValue(p.headers, "x-goroute-harness-tools-file")
	p.mu.RUnlock()

	var failures []string
	promptFailed := false
	tryPromptFile := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			promptFailed = true
			failures = append(failures, fmt.Sprintf("prompt %s: %v", path, err))
			return ""
		}
		if strings.TrimSpace(string(b)) == "" {
			promptFailed = true
			failures = append(failures, fmt.Sprintf("prompt %s: empty", path))
			return ""
		}
		return string(b)
	}
	toolsFailed := false
	tryToolsFile := func(path string) []interface{} {
		b, err := os.ReadFile(path)
		if err != nil {
			toolsFailed = true
			failures = append(failures, fmt.Sprintf("tools %s: %v", path, err))
			return nil
		}
		var parsed []interface{}
		if err := json.Unmarshal(b, &parsed); err != nil {
			toolsFailed = true
			failures = append(failures, fmt.Sprintf("tools %s: %v", path, err))
			return nil
		}
		if len(parsed) == 0 {
			toolsFailed = true
			failures = append(failures, fmt.Sprintf("tools %s: empty", path))
			return nil
		}
		return parsed
	}

	// Prompt: env file, then env inline, then config file, then embedded.
	prompt := ""
	if f := os.Getenv("OPENCODE_HARNESS_PROMPT_FILE"); f != "" {
		prompt = tryPromptFile(f)
	}
	if prompt == "" {
		if inline := os.Getenv("OPENCODE_HARNESS_PROMPT"); strings.TrimSpace(inline) != "" {
			prompt = inline
		}
	}
	if prompt == "" && promptFile != "" {
		prompt = tryPromptFile(promptFile)
	}
	usedEmbeddedPrompt := false
	if prompt == "" {
		prompt = embeddedHarnessPrompt
		usedEmbeddedPrompt = true
	}

	// Tools: env file, then config file, then embedded.
	var tools []interface{}
	if f := os.Getenv("OPENCODE_HARNESS_TOOLS_FILE"); f != "" {
		tools = tryToolsFile(f)
	}
	if len(tools) == 0 && toolsFile != "" {
		tools = tryToolsFile(toolsFile)
	}
	usedEmbeddedTools := false
	if len(tools) == 0 {
		tools = embeddedHarnessTools()
		usedEmbeddedTools = true
	}

	if len(failures) > 0 {
		// Name only the components that actually ended up on the embedded
		// defaults (a configured source failed and no later source
		// recovered that component); components that recovered from the
		// next configured source are reported as such instead.
		var embedded []string
		if promptFailed && usedEmbeddedPrompt {
			embedded = append(embedded, "prompt")
		}
		if toolsFailed && usedEmbeddedTools {
			embedded = append(embedded, "tools")
		}
		var clauses []string
		if len(embedded) > 0 {
			clauses = append(clauses, "embedded defaults in use for: "+strings.Join(embedded, ", "))
		}
		if (promptFailed && !usedEmbeddedPrompt) || (toolsFailed && !usedEmbeddedTools) {
			clauses = append(clauses, "next configured harness source used for the remaining failed component(s)")
		}
		log.Printf("[opencode] configured harness file(s) could not be read (%s); %s", strings.Join(failures, "; "), strings.Join(clauses, "; "))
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

// isAnonymousKey is the one notion of "anonymous" used on every surface
// (chat, responses, messages, and applyHeaders): a request is anonymous
// iff the effective bearer key actually sent is empty (callers default
// it to PublicKey) or the literal placeholder "public" itself — e.g. a
// configured API key literally equal to "public". Configured real keys
// and a local OAuth credential are authenticated on every surface.
// Anonymous requests are shaped like the genuine CLI's anonymous
// requests (see AnonymousUserAgent); authenticated requests keep the
// long-verified shape.
func isAnonymousKey(key string) bool {
	return key == "" || key == PublicKey
}

// anonymousGzipMinSize mirrors the CLI fetch stack's default gzip
// minSize (1024 bytes): anonymous bodies below it are sent plain, with
// no Content-Encoding, exactly as the genuine CLI sends them.
const anonymousGzipMinSize = 1024

// gzipPayload compresses b the way the CLI's fetch stack does on anonymous
// requests (Content-Encoding: gzip, captured live) when b reaches
// anonymousGzipMinSize; below it b is returned unchanged with
// gzipped=false. Only the anonymous lane uses it; authenticated
// payloads stay plain JSON.
func gzipPayload(b []byte) ([]byte, bool, error) {
	if len(b) < anonymousGzipMinSize {
		return b, false, nil
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(b); err != nil {
		return nil, false, err
	}
	if err := gw.Close(); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

// authForRequest returns the bearer token and (optionally) org id to use.
// Precedence: explicitly configured API key(s) win; otherwise fall back to the
// local OpenCode CLI credential stored in opencode.db (if present/readable),
// refreshing it when it is near expiry. When neither exists, the caller falls
// back to the free-tier "public" key.
func (p *Provider) authForRequest() (key, orgID string) {
	if k := p.nextKey(); k != "" {
		return k, ""
	}
	cred := p.localOpenCodeAuth()
	if cred.nearExpiry() && cred.refresh != "" {
		if refreshed, ok := p.refreshLocalCredential(cred); ok {
			cred = refreshed
		}
	}
	return cred.access, cred.orgID
}

// localOpenCodeCredTTL bounds how long a credential read from opencode.db is
// cached in memory before the file is re-read.
const localOpenCodeCredTTL = 30 * time.Second

// credRefreshAhead is how close to expiry a credential is refreshed, mirroring
// the OpenCode CLI's 30s refresh-ahead window.
const credRefreshAhead = 30 * time.Second

// nearExpiry reports whether the credential is expired or falls within the
// refresh-ahead window.
func (c localOpenCodeCredential) nearExpiry() bool {
	if c.expires <= 0 {
		return false // unknown expiry: use as-is
	}
	return time.Now().UnixMilli() >= c.expires-credRefreshAhead.Milliseconds()
}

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

// refreshLocalCredential exchanges the stored refresh token for a fresh access
// token at the OpenCode Console, matching the CLI's flow:
//
//	POST {server}/auth/device/token  (form)
//	  grant_type=refresh_token, refresh_token=<rt>, client_id=opencode-cli
//
// The rotation is cached in memory. This is a best-effort refresh: on any
// failure the caller keeps the (possibly stale) credential so the request
// surfaces a clear upstream 401 instead of silently going keyless.
func (p *Provider) refreshLocalCredential(prev localOpenCodeCredential) (localOpenCodeCredential, bool) {
	server := strings.TrimSpace(prev.server)
	if server == "" {
		server = defaultOpenCodeConsoleServer
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", prev.refresh)
	form.Set("client_id", opencodeCLIClientID)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/auth/device/token", strings.NewReader(form.Encode()))
	if err != nil {
		return prev, false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		log.Printf("[opencode] credential refresh failed: %v", err)
		return prev, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		log.Printf("[opencode] credential refresh refused (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return prev, false
	}
	var tok struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
		OrgID     string `json:"org_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || strings.TrimSpace(tok.Access) == "" {
		return prev, false
	}
	next := prev
	next.access = strings.TrimSpace(tok.Access)
	if tok.Refresh != "" {
		next.refresh = strings.TrimSpace(tok.Refresh)
	}
	if tok.ExpiresIn > 0 {
		next.expires = time.Now().UnixMilli() + tok.ExpiresIn*1000
	}
	if tok.OrgID != "" {
		next.orgID = strings.TrimSpace(tok.OrgID)
	}
	p.mu.Lock()
	p.localCred = next
	p.localCredAt = time.Now()
	p.mu.Unlock()
	return next, true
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
		Refresh  string `json:"refresh"`
		Expires  int64  `json:"expires"`
		Metadata struct {
			OrgID  string `json:"orgID"`
			Server string `json:"server"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return localOpenCodeCredential{}
	}
	// Skip obviously expired tokens (expires is unix ms). If missing, still try.
	// Keep an expired token when a refresh token is available: authForRequest
	// exchanges it rather than silently falling back to the keyless free lane.
	if v.Expires > 0 && time.Now().UnixMilli() > v.Expires && strings.TrimSpace(v.Refresh) == "" {
		return localOpenCodeCredential{}
	}
	return localOpenCodeCredential{
		access:  strings.TrimSpace(v.Access),
		refresh: strings.TrimSpace(v.Refresh),
		orgID:   strings.TrimSpace(v.Metadata.OrgID),
		server:  strings.TrimSpace(v.Metadata.Server),
		expires: v.Expires,
	}
}

func (p *Provider) ID() string { return p.id }

func (p *Provider) Type() string { return "opencode" }

func (p *Provider) IsHealthy() bool { return true }

// cliHeaders builds the per-request header set the CLI attaches to inference
// calls for one session. Captured from a real request: every session header
// carries the full "ses_..." id (the CLI only strips the prefix when the id
// matches ^ses_[0-9a-f]{64}$, which ours does not), the session header is
// lowercase, and W3C/b3 trace context is propagated. project is the
// already-resolved x-opencode-project value (see resolveProject).
func (p *Provider) cliHeaders(sessionID, orgID string, anonymous bool, project string) map[string]string {
	p.mu.RLock()
	headers := p.headers
	p.mu.RUnlock()
	if strings.TrimSpace(project) == "" {
		project = ProjectGlobal
	}

	out := make(map[string]string, len(headers)+9)
	for k, v := range headers {
		out[k] = v
	}
	// Anonymous requests carry the current genuine CLI identity; a
	// caller-configured User-Agent still wins.
	if anonymous && !p.uaOverridden {
		out["User-Agent"] = AnonymousUserAgent
	}
	out["x-opencode-session-id"] = sessionID
	out["x-session-affinity"] = sessionID
	out["x-session-id"] = sessionID
	out["x-opencode-project"] = project
	out["x-opencode-session"] = sessionID
	out["x-opencode-client"] = ClientName
	if org := p.orgID(); org != "" {
		out["x-opencode-org-id"] = org
	} else if orgID != "" {
		out["x-opencode-org-id"] = orgID
	}
	traceID, spanID := newTraceContext()
	out["traceparent"] = fmt.Sprintf("00-%s-%s-01", traceID, spanID)
	// Captured genuine CLI b3 carries a fourth parent-span segment; the
	// authenticated lane historically sends three and stays unchanged.
	if anonymous {
		out["b3"] = fmt.Sprintf("%s-%s-1-%s", traceID, spanID, randomHex(8))
	} else {
		out["b3"] = fmt.Sprintf("%s-%s-1", traceID, spanID)
	}
	return out
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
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
//
// Accept on the anonymous lane is always */*: the genuine OpenCode CLI
// 2.4.6 sends "*/*" even on streamed inference requests
// (/tmp/opencode/authcap/captures/4-headers.json: POST
// /inference/openai/v1/chat/completions with stream:true carries
// "Accept: */*") -- never text/event-stream. A call-site preset still
// wins here (the Responses surface presets text/event-stream; no
// genuine CLI capture of that surface exists, so it is unchanged).
// Authenticated requests keep whatever the call site set (usually
// nothing on chat/messages, text/event-stream on responses).
func (p *Provider) applyHeaders(req *http.Request, key, sessionID, orgID, project string) {
	anonymous := isAnonymousKey(key)
	if key == "" {
		key = PublicKey
	}
	req.Header.Set("Authorization", "Bearer "+key)
	for k, v := range p.cliHeaders(sessionID, orgID, anonymous, project) {
		req.Header.Set(k, v)
	}
	if anonymous && req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "*/*")
	}
}

// FreeLaneBaseURL is the inference surface the free tier serves, matching the
// real OpenCode CLI (captured live: free models use /inference/openai/v1).
const FreeLaneBaseURL = "https://opencode.ai/inference/openai/v1"

// defaultOpenCodeConsoleServer is the Console host that issues OAuth session
// tokens and serves the refresh endpoint, matching the OpenCode CLI.
const defaultOpenCodeConsoleServer = "https://opencode.ai/console"

// opencodeCLIClientID is the OAuth client id the CLI uses for the device/refresh
// grant (see packages/core/src/plugin/provider/opencode.ts).
const opencodeCLIClientID = "opencode-cli"

// freeLaneModels are non-suffix models the free tier serves; IsFreeModel covers
// the rotating "-free"-suffixed ids, these are the exceptions with different
// names.
var freeLaneModels = map[string]bool{
	"big-pickle":  true,
	"union-alpha": true,
}

// IsFreeModel reports whether a model id belongs to the free tier. OpenCode's
// free ids all carry the "-free" suffix (e.g. "mimo-v2.6-flash-free"), plus a
// few non-suffixed stealth models handled by isFreeLaneModel.
func IsFreeModel(model string) bool {
	clean := model
	if i := strings.Index(clean, "("); i >= 0 {
		clean = strings.TrimSpace(clean[:i])
	}
	if i := strings.LastIndex(clean, "/"); i >= 0 {
		clean = clean[i+1:]
	}
	return strings.HasSuffix(strings.ToLower(clean), "-free")
}

// isFreeLaneModel reports whether a request should use the free-tier surface and
// anonymous credential. The real OpenCode CLI serves free models (cost 0) on the
// same /inference/openai/v1 surface, authenticated as Bearer public when signed
// out. Free models are the rotating "-free" ids plus a couple of non-suffixed
// free models.
func isFreeLaneModel(model string) bool {
	if IsFreeModel(model) {
		return true
	}
	base := model
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return freeLaneModels[base]
}

// freeLaneBaseURL resolves the base URL for a free-tier request. The real
// OpenCode CLI serves free models on the same `/inference/openai/v1` surface as
// keyed requests (captured live), so an inference base is kept as-is; only a
// legacy `/zen` base is moved to the inference surface.
func (p *Provider) freeLaneBaseURL() string {
	p.mu.RLock()
	base := p.baseURL
	p.mu.RUnlock()
	switch {
	case strings.Contains(base, "/zen"):
		return FreeLaneBaseURL
	case strings.Contains(base, "/inference/"):
		return base
	default:
		return base
	}
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	// Pick the wire protocol the model actually exposes. subq and the gpt
	// family are Responses-only, claude models speak Anthropic messages, and
	// the rest take chat completions. The mapping comes from the hosted
	// /models catalog, falling back to name heuristics.
	kinds := p.kindsFor(req.Model)
	if hasKind(kinds, apiResponses) && !hasKind(kinds, apiChatCompletions) {
		return p.doResponses(ctx, req)
	}

	freeLane := isFreeLaneModel(req.Model)

	base := p.baseURL
	if freeLane {
		base = p.freeLaneBaseURL()
	}
	url := base + "/chat/completions"
	// One stable upstream session per conversation (see session.go),
	// resolved per key attempt so a session evicted by a 403 on an
	// earlier key is re-minted for the failover attempt.
	project := p.resolveProject(req.ProjectID)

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
		// Anonymous is decided by the effective key actually sent on
		// this attempt (see isAnonymousKey) — the same notion the
		// responses and messages surfaces use — so a configured key
		// literally equal to "public" takes the anonymous lane here
		// too, and a failover attempt with a different key class
		// reshapes accordingly. The payload is therefore built
		// per attempt, after auth.
		anonymous := isAnonymousKey(key)
		if key == "" {
			key = PublicKey
		}
		upstreamReq := req
		var payload []byte
		var err error
		if freeLane {
			// The free-tier gate only passes the CLI-shaped harness body (system
			// prompt + tools + upstream stream); mirror doResponses for chat.
			upstreamReq = buildFreeLaneChatRequest(req, p.harnessConfig(), anonymous)
			payload, err = json.Marshal(upstreamReq)
		} else {
			payload, err = json.Marshal(req)
		}
		if err != nil {
			return nil, false, 0, fmt.Errorf("marshal request: %w", err)
		}
		gzipped := false
		if anonymous {
			// The genuine CLI's fetch stack gzips anonymous request bodies
			// at/above its ~1024-byte threshold (Content-Encoding: gzip,
			// captured live); smaller bodies and authenticated bodies
			// stay plain JSON as before.
			payload, gzipped, err = gzipPayload(payload)
			if err != nil {
				return nil, false, 0, fmt.Errorf("gzip request: %w", err)
			}
		}
		firstRole, firstText := "", ""
		if len(req.Messages) > 0 {
			firstRole = req.Messages[0].Role
			firstText = contentText(req.Messages[0].Content)
		}
		sessionID, convKey := p.upstreamSessionID(project, req.SessionID, firstRole, firstText)
		// No Accept preset here: applyHeaders defaults the anonymous
		// lane to */* (the genuine CLI's value even when the upstream
		// stream is forced on the free lane -- see applyHeaders).
		build := func() (*http.Request, error) {
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
			if err != nil {
				return nil, fmt.Errorf("create request: %w", err)
			}
			httpReq.Header.Set("Content-Type", "application/json")
			if gzipped {
				httpReq.Header.Set("Content-Encoding", "gzip")
			}
			// Signed out, the CLI sends Bearer public; a keyed credential replaces it.
			// applyHeaders defaults to PublicKey when the key is empty and gives
			// anonymous requests the current genuine CLI identity.
			p.applyHeaders(httpReq, key, sessionID, orgID, project)
			return httpReq, nil
		}

		resp, err := p.sendInference(ctx, freeLane, anonymous, convKey, build)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, http.StatusBadGateway, ctx.Err()
			}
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
		if freeLane && isStream && !req.Stream {
			// Upstream must stream to pass the free-tier gate; collapse it back
			// into a single JSON completion for the non-streaming caller.
			defer resp.Body.Close()
			consolidated, err := chatCompletionFromSSE(resp.Body, req.Model)
			if err != nil {
				// A mid-stream upstream error must surface as an error, not a
				// fake successful completion: pass through its status/body
				// when carried, else 502 with the upstream detail.
				if body, status, ok := sseErrorResponse(err); ok {
					return io.NopCloser(bytes.NewReader(body)), false, status, nil
				}
				return nil, false, http.StatusBadGateway, err
			}
			return io.NopCloser(bytes.NewReader(consolidated)), false, resp.StatusCode, nil
		}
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
	key, orgID := p.authForRequest()
	if key == "" {
		key = PublicKey
	}
	anonymous := isAnonymousKey(key)
	// Best-effort free-tier detection from the raw body model; Anthropic bodies
	// carry the model inline. The CLI sends the caller's own body, so the free
	// lane only changes the base URL and the auth (Bearer public).
	freeLane := false
	firstRole, firstText := "", ""
	var probe map[string]interface{}
	if json.Unmarshal(body, &probe) == nil {
		if m, _ := probe["model"].(string); m != "" {
			freeLane = isFreeLaneModel(m)
		}
		firstRole, firstText = firstAnthropicMessageIdentity(probe)
	}
	project := p.resolveProject(providers.InboundProjectID(incomingHeaders))
	sessionID, convKey := p.upstreamSessionID(project, providers.InboundSessionID(incomingHeaders), firstRole, firstText)
	reqBody := body
	gzipped := false
	if anonymous {
		gz, isGzipped, gerr := gzipPayload(reqBody)
		if gerr != nil {
			return nil, false, 0, fmt.Errorf("gzip request: %w", gerr)
		}
		reqBody = gz
		gzipped = isGzipped
	}
	base := p.baseURL
	if freeLane {
		base = p.freeLaneBaseURL()
	}
	build := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/messages", bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if gzipped {
			httpReq.Header.Set("Content-Encoding", "gzip")
		}
		// No Accept preset here either: applyHeaders defaults the
		// anonymous lane to */* regardless of the caller's stream
		// flag (see applyHeaders, citing the genuine CLI capture).
		if v := incomingHeaders.Get("anthropic-version"); v != "" {
			httpReq.Header.Set("anthropic-version", v)
		} else {
			httpReq.Header.Set("anthropic-version", "2023-06-01")
		}
		if v := incomingHeaders.Get("anthropic-beta"); v != "" {
			httpReq.Header.Set("anthropic-beta", v)
		}
		p.applyHeaders(httpReq, key, sessionID, orgID, project)
		return httpReq, nil
	}

	resp, err := p.sendInference(ctx, freeLane, anonymous, convKey, build)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	isStream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	return resp.Body, isStream, resp.StatusCode, nil
}

// firstAnthropicMessageIdentity extracts the role and plain text of the
// first message in a raw Anthropic messages body, for conversation
// session keying. Content may be a string or text blocks.
func firstAnthropicMessageIdentity(probe map[string]interface{}) (role, text string) {
	msgs, _ := probe["messages"].([]interface{})
	if len(msgs) == 0 {
		return "", ""
	}
	first, _ := msgs[0].(map[string]interface{})
	if first == nil {
		return "", ""
	}
	role, _ = first["role"].(string)
	switch c := first["content"].(type) {
	case string:
		text = c
	case []interface{}:
		var b strings.Builder
		for _, part := range c {
			if pm, ok := part.(map[string]interface{}); ok {
				if t, ok := pm["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		text = b.String()
	}
	return role, text
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	key, orgID := p.authForRequest()
	p.applyHeaders(httpReq, key, newSessionID(), orgID, p.resolveProject(""))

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
	p.applyHeaders(httpReq, key, newSessionID(), orgID, p.resolveProject(""))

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
