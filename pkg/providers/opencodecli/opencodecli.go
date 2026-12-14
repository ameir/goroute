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
	"sync/atomic"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/sessionstore"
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

	// sess holds one service session per conversation (see session.go);
	// lazily created for zero-value providers.
	sess *sessionstore.Store[cliSessionEntry]
	// locksMu guards convLocks (per-conversation turn serialization).
	locksMu   sync.Mutex
	convLocks map[string]*convLock

	// busMu guards bus (the shared /api/event subscriber, see
	// eventbus.go); lazily created like sess.
	busMu sync.Mutex
	bus   *eventBus

	// Turn-path capability, settled once per provider (process
	// lifetime). Three shapes are possible:
	//
	//   - prompt_async + /api/event: the preferred event path.
	//   - /api/event without prompt_async (verified live against
	//     service 2.4.6): the hybrid path (hybridturn.go) runs the
	//     blocking /prompt concurrently with event assembly, so
	//     replies keep part-level fidelity (tool calls included)
	//     instead of the poll's flattened rows. Settled by
	//     settleHybridPrompt on the first prompt_async 404/405.
	//   - neither (or /api/event 404s): the legacy blocking /prompt
	//     + message poll, settled by degradeToPoll.
	//
	// Each settlement logs exactly once (its Once) and is never
	// re-probed. pollFallback (pure poll) outranks hybrid: if a
	// hybrid-settled provider later loses /api/event, degradeToPoll
	// settles it on the poll for good. Concurrent first turns may
	// race the first probe before a flag lands; every such turn
	// settles identically.
	pollFallback     atomic.Bool
	pollFallbackOnce sync.Once
	hybridPrompt     atomic.Bool
	hybridPromptOnce sync.Once
}

// pollPath reports whether the provider has settled on the legacy
// pure-poll turn path (see degradeToPoll). It outranks the hybrid
// path: once true, no turn subscribes to /api/event again.
func (p *Provider) pollPath() bool { return p.pollFallback.Load() }

// hybridPath reports whether the provider has settled on the
// blocking-/prompt + event-assembly path (see settleHybridPrompt):
// prompt_async proved absent while /api/event streams. Pure poll
// (pollPath) still outranks it when both flags are set.
func (p *Provider) hybridPath() bool { return p.hybridPrompt.Load() && !p.pollPath() }

// settleHybridPrompt settles the provider on the hybrid path after
// prompt_async proved absent (404/405) on a service whose /api/event
// stream is live (the caller holds a ready subscription). Idempotent
// and thread-safe: the first caller wins and logs exactly one line.
// Later turns skip the prompt_async probe entirely and run
// finishHybridTurn directly.
func (p *Provider) settleHybridPrompt(missing string) {
	p.hybridPromptOnce.Do(func() {
		p.hybridPrompt.Store(true)
		log.Printf("[opencode-cli] %s unavailable; assembling replies from /api/event alongside the blocking prompt", missing)
	})
}

// degradeToPoll settles the provider on the legacy poll path after
// the named event-path feature proved absent (404/405: route not
// present on this service version). Idempotent and thread-safe: the
// first caller wins, logs exactly one line naming the missing
// feature, and later calls (including concurrent turns racing the
// first probe) are no-ops. Once settled, ChatCompletion skips the
// event branch entirely — no /api/event subscription and no
// prompt_async re-probe.
func (p *Provider) degradeToPoll(missing string) {
	p.pollFallbackOnce.Do(func() {
		p.pollFallback.Store(true)
		log.Printf("[opencode-cli] %s unavailable; falling back to message poll", missing)
	})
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
	p.sess = p.sessions()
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

// do is the normal request path: endpoint resolution goes through
// p.endpoint, which in auto mode may START the local service when
// none is running -- exactly what session create, prompt, poll and
// event subscription want. Cleanup paths (deleteSession,
// abortSession) must NOT use it: they resolve via runningEndpoint
// and call doOnEndpoint instead, so they can never trigger a start.
func (p *Provider) do(ctx context.Context, method, path string, body interface{}, out interface{}) (int, error) {
	baseURL, apiKey, err := p.endpoint(ctx)
	if err != nil {
		return 0, err
	}
	return p.doOnEndpoint(ctx, baseURL, apiKey, method, path, body, out)
}

// doOnEndpoint performs one request against an already-resolved
// endpoint. It never resolves (and therefore never starts) anything.
func (p *Provider) doOnEndpoint(ctx context.Context, baseURL, apiKey, method, path string, body interface{}, out interface{}) (int, error) {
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

// modelsEmptyRetryBackoffs bounds the retry applied when GET /api/model
// succeeds (200) but parses to zero models. The local service reloads
// its catalog asynchronously (model.updated burst) and answers 200
// with data:[] during the reload window, so a single empty probe is
// not evidence of an empty catalog. The budget below gives five
// attempts total (the initial probe plus one retry after each
// backoff, ~3.75s of sleeps), covering the observed reload windows
// without masking a genuinely empty catalog for long. Only the
// empty-success case retries; transport/HTTP errors return
// immediately, exactly as before.
var modelsEmptyRetryBackoffs = []time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2 * time.Second,
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	for attempt := 0; ; attempt++ {
		var resp struct {
			Data []struct {
				ProviderID string `json:"providerID"`
				ModelID    string `json:"modelID"`
			} `json:"data"`
		}
		code, err := p.do(ctx, http.MethodGet, "/api/model", nil, &resp)
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK {
			return nil, fmt.Errorf("opencode: no models found")
		}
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
		// Empty success: the catalog may still be reloading (see
		// modelsEmptyRetryBackoffs). Retry until the budget is spent,
		// honouring ctx cancellation promptly during the sleeps.
		if attempt >= len(modelsEmptyRetryBackoffs) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(modelsEmptyRetryBackoffs[attempt]):
		}
	}
	return nil, fmt.Errorf("opencode: no models found")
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
//
// Cleanup gate: the endpoint comes from runningEndpoint, NEVER from
// the auto-starting request path -- interrupting a service that is
// not running is pointless, and starting one here would let the
// interrupt's own 120s start (plus ready-wait) blow straight through
// the 3s cap below and stack ahead of the 504. With no running
// service this returns silently and touches nothing.
func (p *Provider) abortSession(sessionID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 3*time.Second)
	defer cancel()
	baseURL, apiKey, running := p.runningEndpoint(ctx)
	if !running {
		return
	}
	if code, err := p.doOnEndpoint(ctx, baseURL, apiKey, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil); err != nil {
		log.Printf("[opencode-cli] interrupt session %s: status=%d err=%v", sessionID, code, err)
	}
}

// deleteSession best-effort deletes a session from the local service
// (DELETE /api/session/{id}) so finished sessions do not accumulate in
// its DB forever. It is NOT called when a request finishes normally:
// reused service sessions survive between turns (see session.go). It
// runs only for a MISS-created session abandoned before any prompt was
// accepted (deferred cleanup in ChatCompletion, after any interrupt)
// and when the session store drops an entry (TTL/LRU eviction or an
// explicit miss eviction, via the store's onEvict callback). It runs
// on a fresh context.WithoutCancel context capped at 3s because the
// caller's context may already be expired, and it never returns an
// error, so it cannot mask the real status/error returned to the
// caller. A 404 (already-gone session) is success. On other failures
// it logs at most one line, without the session id or the request path
// (both embedded in do's error), to avoid leaking ids into the log.
//
// Cleanup gate: the endpoint comes from runningEndpoint, NEVER from
// the auto-starting request path (p.do -> endpoint ->
// resolveLocalEndpoint). A delete must never START a service: the
// start runs under its own 120s WithoutCancel timeout plus a
// ready-wait that ignores the caller, so a cleanup delete on a dead
// service could block the request path for minutes ahead of the
// real error. With no registration probing healthy, the session is
// already gone with the service and this returns silently. The only
// remaining network work is the bounded registration probe plus the
// single DELETE, so the 3s cap is honest again.
func (p *Provider) deleteSession(sessionID string) {
	if sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 3*time.Second)
	defer cancel()
	baseURL, apiKey, running := p.runningEndpoint(ctx)
	if !running {
		return
	}
	if code, err := p.doOnEndpoint(ctx, baseURL, apiKey, http.MethodDelete, "/api/session/"+url.PathEscape(sessionID), nil, nil); err != nil && code != http.StatusNotFound {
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

// generationContext derives the whole-generation context from
// parentCtx. A positive budget arms a WithTimeout deadline and returns
// it as deadline; an off budget (<= 0, i.e. 0 from the default or an
// explicit "=0") derives a plain WithCancel context with NO deadline
// and returns the zero time.Time as deadline. The zero deadline is the
// "no deadline" sentinel everywhere: generationCtxError treats it as
// never expiring, never as a deadline already in the past. Cancelling
// parentCtx still cancels the returned context in both shapes, so an
// off-budget generation terminates when the caller goes away.
func generationContext(parentCtx context.Context, budget time.Duration) (context.Context, context.CancelFunc, time.Time) {
	if budget <= 0 {
		ctx, cancel := context.WithCancel(parentCtx)
		return ctx, cancel, time.Time{}
	}
	ctx, cancel := context.WithTimeout(parentCtx, budget)
	return ctx, cancel, time.Now().Add(budget)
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
// exactly once. An off budget (<= 0) has no deadline to expire: only
// parent expiry is reported, and a zero deadline never counts as past.
func generationCtxError(parentCtx, ctx context.Context, budget time.Duration, deadline time.Time) (int, error, bool) {
	if err := parentCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return http.StatusGatewayTimeout, fmt.Errorf("opencode: %w", err), true
		}
		return http.StatusBadGateway, fmt.Errorf("opencode: %w", err), true
	}
	// Off budget: there is no generation deadline to expire. ctx was
	// derived with WithCancel (see generationContext), so its expiry
	// is parent expiry, already handled above; a zero deadline must
	// never read as already-past. Do not let ctx/deadline state turn
	// an off budget into an immediate 504.
	if budget <= 0 {
		return 0, nil, false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || (!deadline.IsZero() && !time.Now().Before(deadline)) {
		return http.StatusGatewayTimeout, generationTimeoutError(budget), true
	}
	return 0, nil, false
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	// One shared generation budget bounds the whole call end to end —
	// session create, model selection, prompt, /wait and the message
	// poll — not just the poll, when the budget is on. The router
	// enforces the same budget on its cascade paths, but the prefixed
	// direct path has no router timeout, so without this context a hung
	// /wait (or prompt) would run until the 10-minute http.Client
	// timeout instead of failing over within the budget.
	// OpenCodeCLIGenerationTimeout resolves the cli-only
	// GOROUTE_OPENCODE_CLI_TIMEOUT_MS override when set (0 = off for the
	// cli type) and otherwise the global slow-response budget (0 = off
	// by default), exactly as the router's targetTimeout does for this
	// provider type. generationContext arms WithTimeout only for a
	// positive budget; off derives a WithCancel context with no deadline
	// (deadline stays zero, meaning never expired), still bounded by
	// parentCtx. parentCtx is retained to tell a caller cancellation
	// apart from budget expiry below; abortSession runs on a
	// WithoutCancel context, so interrupting the session still works
	// (bounded to 3s) after either fires.
	parentCtx := ctx
	budget := providers.OpenCodeCLIGenerationTimeout()
	ctx, cancel, deadline := generationContext(parentCtx, budget)
	// transferred is set (by this goroutine, before spawning) when a
	// streaming event turn hands lock/budget ownership to its
	// goroutine; the deferred release below then stands down.
	// releaseAll runs exactly once (sync.Once) whether invoked here
	// via defer or by that goroutine: it cancels the budget context
	// and, once the conversation lock is acquired below, releases it.
	transferred := false
	releaseConvFn := func() {}
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() {
			cancel()
			releaseConvFn()
		})
	}
	defer func() {
		if !transferred {
			releaseAll()
		}
	}()

	// 1. Derive the model identity and the full flattened prompt. Both
	// are pure functions of the request, so they are computed before
	// any session work: the conversation key, the hit/miss prefix
	// verification and the delta all need the full prompt up front.
	//
	// Model selection (providerID/id split on first slash). The router
	// passes the full client model spec through for this provider type,
	// so strip our own routing prefix first: "opencode-cli/opencode/<id>"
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

	// Build the full flattened prompt text (system prepended).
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

	// 2. Resolve the service session for this conversation (see
	// session.go for the full hit/miss contract). Turns of one
	// conversation are serialized: a concurrent turn waits (bounded by
	// this request's generation budget) instead of interleaving a
	// second prompt into the same service session.
	convKey := p.conversationKey(req)
	releaseConv, acquired := p.acquireConversation(ctx, convKey)
	if !acquired {
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			return nil, false, status, exp
		}
		return nil, false, http.StatusGatewayTimeout, generationTimeoutError(budget)
	}
	// The deferred releaseAll (registered above) now also releases
	// the conversation lock. It runs after the abandoned-miss
	// cleanup defer below (LIFO), so a never-accepted fresh session
	// is still deleted while this conversation is serialized.
	releaseConvFn = releaseConv

	sessionID := ""
	fresh := false
	promptSent := false
	// after/before are this turn's poll baselines into the session
	// history: 0 on a fresh session, or (newest pre-existing created
	// time + 1, pre-existing newest-window count) on a verified
	// hit, so earlier turns' replies/errors are ignored by the
	// poll. The poll translates them into its current window with
	// effectivePollSkip (see session.go).
	after := int64(0)
	before := 0
	promptToSend := prompt
	// Abandoned-miss cleanup (registered after the lock release so it
	// runs first, LIFO, while the conversation is still serialized):
	// a session created for a MISS whose prompt was never accepted is
	// deleted exactly once, after any abortSession interrupt on the
	// way out. Reused sessions and sessions whose prompt was accepted
	// (and recorded in the store below) are kept for the next turn.
	defer func() {
		if fresh && !promptSent && sessionID != "" {
			p.deleteSession(sessionID)
		}
	}()

	reused := false
	crossModel := false
	var storedEntry cliSessionEntry
	if entry, hit := p.sessions().Get(convKey); hit {
		storedEntry = entry
		prefixOK := len(prompt) >= entry.sentLen &&
			promptHash(prompt[:entry.sentLen]) == entry.sentHash
		delta := ""
		if prefixOK {
			delta = strings.TrimPrefix(prompt[entry.sentLen:], "\n\n")
		}
		sameModel := entry.modelSpec == modelSpec
		// Same-model turns keep the exact prefix/delta rule (an
		// unchanged prompt extends nothing: resending it full or
		// empty would duplicate the service-side history, so a
		// replay is a miss like a diverged one). A model switch is
		// NOT a miss: the session is kept, the new model is
		// re-issued in step 3, and the full history is sent (delta
		// continuity is not assumed across models).
		candidate := !sameModel || (prefixOK && delta != "")
		if candidate {
			if exists, watermark, count := p.sessionExists(ctx, entry.sessionID); exists {
				// Reuse size guard (message-read paths only): once
				// the provider has settled on the pure poll or
				// the hybrid path, a session at
				// reuseSizeThreshold rows is a miss — evict it
				// below and resend the full history on a fresh
				// session. The descending poll read keeps the
				// newest rows visible regardless, so this bounds
				// the residual risk (e.g. a service that
				// regresses to asc paging) and keeps turns fast;
				// prompt_async event providers are not guarded
				// because that path has no message-list window.
				if (p.pollPath() || p.hybridPrompt.Load()) && count >= reuseSizeThreshold {
					log.Printf("[opencode-cli] session size guard: reused session has %d messages (threshold %d, poll window %d); replacing with fresh session", count, reuseSizeThreshold, messagePollLimit)
				} else {
					sessionID = entry.sessionID
					after = watermark + 1
					before = count
					reused = true
					crossModel = !sameModel
					if !crossModel {
						promptToSend = delta
					}
				}
			} else if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
				p.abortSession(entry.sessionID)
				return nil, false, status, exp
			}
			// Non-context verification failure (incl. 404): fall
			// through to the miss path with a fresh session rather
			// than trusting a possibly-dead one.
		}
		if !reused {
			// Diverged/identical same-model history, a
			// dead/unverifiable session, or the size guard:
			// drop the entry. Eviction deletes the old service
			// session best-effort in the background (~3s cap).
			p.sessions().Evict(convKey)
		}
	}
	if !reused {
		fresh = true
		id, status, err := p.createServiceSession(ctx, parentCtx, budget, deadline)
		if err != nil {
			return nil, false, status, err
		}
		sessionID = id
	}

	// 3. Select the model on the resolved session (providerID/id split
	// on first slash; see step 1 for the prefix stripping). This runs
	// on hits too: it is idempotent for same-model hits, and for a
	// cross-model reuse it is the re-issue that switches the reused
	// session to the new model. A failed re-issue (non-context error)
	// falls back to the old behaviour — log once, evict, fresh
	// session, full history — while same-model/fresh failures are
	// logged and otherwise ignored (the turn continues on the
	// session, exactly as before: visibility only, no control-flow
	// change). The fresh-session replacement selection after a
	// cross-model fallback gets the same log-and-continue treatment.
	if providerID != "" && modelID != "" {
		code, mErr := p.do(ctx, http.MethodPost, "/api/session/"+sessionID+"/model",
			map[string]interface{}{"model": map[string]interface{}{"providerID": providerID, "id": modelID}}, nil)
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			p.abortSession(sessionID)
			return nil, false, status, exp
		}
		if mErr != nil && crossModel {
			log.Printf("[opencode-cli] model re-issue on reused session failed (status=%d); replacing session", code)
			p.sessions().Evict(convKey)
			fresh = true
			crossModel = false
			after, before = 0, 0
			id, status, err := p.createServiceSession(ctx, parentCtx, budget, deadline)
			if err != nil {
				return nil, false, status, err
			}
			sessionID = id
			// Select the model on the fresh session with the usual
			// log-and-continue semantics; promptToSend is already
			// the full history on this path.
			freshCode, freshErr := p.do(ctx, http.MethodPost, "/api/session/"+sessionID+"/model",
				map[string]interface{}{"model": map[string]interface{}{"providerID": providerID, "id": modelID}}, nil)
			if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
				p.abortSession(sessionID)
				return nil, false, status, exp
			}
			if freshErr != nil {
				log.Printf("[opencode-cli] model selection failed for session %s model %s/%s (status=%d): %v; continuing (fresh-session attempt)", sessionID, providerID, modelID, freshCode, freshErr)
			}
		} else if mErr != nil {
			// Same-model hit or fresh session: keep the historical
			// ignore-the-error behaviour, but make the failure
			// visible (one line naming session/model/status/error).
			// The cross-model case above keeps its single existing
			// log line and is not double-logged here.
			log.Printf("[opencode-cli] model selection failed for session %s model %s/%s (status=%d): %v; continuing", sessionID, providerID, modelID, code, mErr)
		} else if mErr == nil && crossModel {
			// Successful switch: record the new model now, preserving
			// the sent-prefix state (the post-prompt record below
			// advances it only if the prompt is accepted).
			p.sessions().Set(convKey, cliSessionEntry{
				sessionID: sessionID,
				modelSpec: modelSpec,
				sentHash:  storedEntry.sentHash,
				sentLen:   storedEntry.sentLen,
			})
			crossModel = false
		}
	} else if crossModel {
		// Bare model spec: no selection call is issued for it (as
		// before), so the reused session simply continues under the
		// new label.
		p.sessions().Set(convKey, cliSessionEntry{
			sessionID: sessionID,
			modelSpec: modelSpec,
			sentHash:  storedEntry.sentHash,
			sentLen:   storedEntry.sentLen,
		})
		crossModel = false
	}

	// 4. Event-assembly paths (capability permitting): subscribe to
	// the shared /api/event stream for this session, wait until it
	// is live (server.connected or a first heartbeat — the service
	// does not replay, so the prompt must not be posted before
	// this), then collect the turn from pushed frames with the
	// turnCollector (see eventturn.go for prompt_async turns and
	// hybridturn.go for the blocking-/prompt hybrid used when
	// prompt_async is absent). Capability order, settled once per
	// provider: (a) prompt_async + /api/event; (b) /api/event with
	// the blocking prompt run concurrently (hybrid); (c) neither —
	// the legacy poll below. A 404 from /api/event settles (c) via
	// the bus; a prompt_async 404 settles (b) and this same turn is
	// re-run hybrid on a fresh subscription; a settled hybrid whose
	// stream never readies (timeout) degrades to (c) for this turn;
	// an unsettled ready timeout or budget expiry before the stream
	// goes live fails the turn (interrupt + unsubscribe).
	if !p.pollPath() {
		body, isStream, handled, status, err := p.runEventAssemblyTurn(eventTurnParams{
			ctx: ctx, parentCtx: parentCtx, budget: budget, deadline: deadline,
			sessionID: sessionID, promptToSend: promptToSend, fullPrompt: prompt,
			modelSpec: modelSpec, respModel: respModel, stream: req.Stream,
			convKey: convKey, promptSent: &promptSent,
			after: after, before: before, fresh: fresh,
			markTransferred: func() { transferred = true },
			releaseAll:      releaseAll,
		})
		if handled {
			return body, isStream, status, err
		}
		// Event capability absent/settled away: this turn continues
		// into the pure poll below with the same session, prompt
		// and baselines (nothing was accepted on the event paths
		// that fell through).
	}

	// 4b. Poll path (event capability absent or settled away in
	// step 4): send the prompt
	// (full history on a miss or a cross-model reuse, only the
	// appended delta on a verified same-model hit) and wait for the
	// agent loop to finish. The prompt response may be
	// empty/streamed, so don't JSON-decode it; the assistant reply
	// is read from the message list afterward using the `after`
	// watermark from step 2.
	if code, err := p.do(ctx, http.MethodPost, "/api/session/"+sessionID+"/prompt", map[string]interface{}{"text": promptToSend}, nil); err != nil || code >= 300 {
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			p.abortSession(sessionID)
			return nil, false, status, exp
		}
		return nil, false, codeOr(code, http.StatusBadGateway), fmt.Errorf("opencode: prompt failed: %v", err)
	}
	promptSent = true
	// The service has accepted this prompt: record the full flattened
	// prompt (hash + length) and model alongside the session id so the
	// next turn of this conversation can verify its prefix and send
	// only its delta. From here on the session is retained for reuse
	// even if /wait or the poll below fails (the interrupt stops the
	// generation; the service-side history is the conversation).
	p.sessions().Set(convKey, cliSessionEntry{
		sessionID: sessionID,
		modelSpec: modelSpec,
		sentHash:  promptHash(prompt),
		sentLen:   len(prompt),
	})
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
	// therefore still fails finitely, within the one budget — unless the
	// budget is off (0), when the poll is bounded only by parentCtx
	// cancellation (and each individual HTTP call by the client timeout).
	var text string
	pollCount := 0
	for {
		var msgRaw json.RawMessage
		msgCode, _ := p.do(ctx, http.MethodGet, messageListPath(sessionID), nil, &msgRaw)
		pollCount++
		if pollCount == 1 || pollCount%10 == 0 {
			log.Printf("[opencode-cli] poll %d for %s: status=%d", pollCount, req.Model, msgCode)
		}
		// The read pages from the newest rows (order=desc);
		// reverse it to chronological order and translate the
		// verification baselines into this window's skip, so a
		// session longer than the window still yields only this
		// turn's reply/error — never a prior turn's (see
		// session.go). Recomputed per poll: rows landing while
		// the reply lags shift the window.
		msgRaw = reverseDescMessageList(msgRaw)
		skip := effectivePollSkip(msgRaw, after, before)
		if st, emsg := extractErrorAfter(msgRaw, after, skip); st != 0 {
			p.abortSession(sessionID)
			return nil, false, st, fmt.Errorf("opencode: %s", emsg)
		}
		text = extractReplyFrom(msgRaw, after, skip)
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

// extractError returns (status, message) of the first error found in messages, or (0,"").
// It checks multiple message types and error field structures for compatibility.
func extractError(raw json.RawMessage) (int, string) {
	return extractErrorAfter(raw, 0, 0)
}

// extractErrorAfter is extractError restricted to messages at position
// >= skip in the list AND created at or after `after` (ms) when they
// carry a timestamp. On a reused session this ignores error rows left
// in the service-side history by earlier turns (fresh sessions pass
// 0/0 and admit everything, as before).
func extractErrorAfter(raw json.RawMessage, after int64, skip int) (int, string) {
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
	for idx, e := range arr {
		if idx < skip {
			continue // belongs to an earlier turn of a reused session
		}
		em, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		if after > 0 {
			if tm, ok := em["time"].(map[string]interface{}); ok {
				if f, ok := tm["created"].(float64); ok && int64(f) < after {
					continue // belongs to an earlier turn of a reused session
				}
			}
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
	return extractReplyFrom(raw, after, 0)
}

// extractReplyFrom is extractReply restricted to messages at position
// >= skip (see extractErrorAfter for the reused-session baselines).
func extractReplyFrom(raw json.RawMessage, after int64, skip int) string {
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
	for idx, e := range arr {
		if idx < skip {
			continue
		}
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

func (p *Provider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("opencode-cli: embeddings not supported")
}
