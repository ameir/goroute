package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ziuus/goroute/pkg/fast"
	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/resilience"
	"github.com/ziuus/goroute/pkg/trace"
	"github.com/ziuus/goroute/pkg/translator"
)

// Combo cascade tuning. Defaults mirror OmniRoute's combo dispatcher
// (roundRobinCombo.ts): one in-place retry for transient failures before
// failing over to the next target, a short backoff, and a hard cap on the
// total number of upstream attempts per request to prevent runaway cascades.
// All three can be overridden via environment variables for operators.
const (
	defaultComboMaxRetries = 1
	defaultComboRetryDelay = 250 * time.Millisecond
	maxComboAttempts       = 64
)

func comboMaxRetries() int {
	if v := os.Getenv("GOROUTE_COMBO_MAX_RETRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return defaultComboMaxRetries
}

func comboRetryDelay() time.Duration {
	if v := os.Getenv("GOROUTE_COMBO_RETRY_DELAY_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return defaultComboRetryDelay
}

// cascadeState carries per-request bookkeeping across the whole cascade,
// including nested combos, so a single Execute shares one attempt budget and
// one set of quota-exhausted providers (OmniRoute parity: exhaustedProviders).
type cascadeState struct {
	// attempts counts every upstream call (first tries, failovers, and retries)
	// for the maxComboAttempts budget. retries is different: it is set only on
	// success to the number of in-place retries used by the serving target.
	attempts           int
	retries            int
	exhaustedProviders map[string]bool
	providerID         string
	model              string
	elapsedMs          int64
	start              time.Time
}

func (s *cascadeState) meta() *RouteMeta {
	if s.providerID == "" && s.model == "" {
		return nil
	}
	return &RouteMeta{ProviderID: s.providerID, Model: s.model, ElapsedMs: s.elapsedMs, Retries: s.retries}
}

func newCascadeState() *cascadeState {
	return &cascadeState{exhaustedProviders: make(map[string]bool), start: time.Now()}
}

// slowResponseMs is the global response-time threshold (ms), above which a
// target is counted as a failure and failed over, for ALL provider types.
// It resolves through the shared providers.SlowResponseTimeout: a valid
// non-negative GOROUTE_SLOW_RESPONSE_MS (milliseconds) wins (0 = off),
// otherwise the global default (providers.DefaultSlowResponseTimeout,
// 0 = off). Both the combo-cascade and direct-failover paths enforce it
// via targetTimeout/targetTimeoutMs below, and both must skip the
// slow-response comparison entirely when the budget is off (see
// isSlowResponse).
func slowResponseMs() int64 {
	return providers.SlowResponseTimeout().Milliseconds()
}

// targetTimeoutMs is the per-target budget for one provider type.
// Precedence, implemented once in pkg/providers so the router and the
// opencode-cli provider cannot drift apart: a valid non-negative
// GOROUTE_OPENCODE_CLI_TIMEOUT_MS applies to opencode-cli only and wins
// over the global budget (0 = off for the cli type); otherwise every
// provider type — opencode-cli included — inherits the global budget
// (GOROUTE_SLOW_RESPONSE_MS if valid and non-negative, else the off
// default). Unset, empty, invalid, or negative env values fall back
// per that precedence.
func targetTimeoutMs(providerType string) int64 {
	if strings.EqualFold(providerType, "opencode-cli") {
		return providers.OpenCodeCLIGenerationTimeout().Milliseconds()
	}
	return slowResponseMs()
}

func targetTimeout(providerType string) time.Duration {
	return time.Duration(targetTimeoutMs(providerType)) * time.Millisecond
}

// isSlowResponse reports whether a successful response that took
// elapsedMs exceeded a budget of budgetMs. An off budget (budgetMs
// <= 0, i.e. 0 from the default or an explicit "=0") is never exceeded:
// elapsed time must not be compared against it at all, or every real
// response would count as slow and cool the target down.
func isSlowResponse(elapsedMs, budgetMs int64) bool {
	return budgetMs > 0 && elapsedMs > budgetMs
}

// upstreamResult is the outcome of a single upstream call.
type upstreamResult struct {
	body             io.ReadCloser
	isStream         bool
	status           int
	err              error
	timedOut         bool
	rateLimitRetried bool
}

// callUpstream invokes fn with a hard timeout. If fn has not returned a
// successful response by the timeout, the call context is cancelled (aborting
// the request so it can't hang) and timedOut is set. A successful response
// stops the timer so an already-returned stream is not cut. A timeout of
// 0 (or less) means OFF: no timer is armed at all (arming one would fire
// immediately and expire every call), timedOut stays false, and the call
// is bounded only by the caller's context — cctx is still a cancellable
// child of ctx, and cancel() still runs on failure below.
func callUpstream(ctx context.Context, timeout time.Duration, fn func(context.Context) (io.ReadCloser, bool, int, error)) upstreamResult {
	cctx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	var timedOut int32
	done := false
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() {
			mu.Lock()
			if !done {
				atomic.StoreInt32(&timedOut, 1)
				cancel()
			}
			mu.Unlock()
		})
	}
	body, isStream, status, err := fn(cctx)
	mu.Lock()
	done = true
	success := err == nil && status >= 200 && status < 400
	if success && timer != nil {
		timer.Stop()
	}
	mu.Unlock()
	if !success {
		cancel()
	}
	return upstreamResult{body: body, isStream: isStream, status: status, err: err, timedOut: atomic.LoadInt32(&timedOut) == 1}
}

const rateLimitRetryDelay = 1500 * time.Millisecond

type providerCallFunc func(context.Context) (io.ReadCloser, bool, int, error)

// callWithRateLimitRetry invokes fn once. If it replies HTTP 429, it waits
// 1.5s and retries exactly once before returning the final result to callers,
// so the first 429 is not recorded as a failure/cooldown. When the provider
// already reported a fresh Retry-After for that 429, the retry is skipped:
// waiting 1.5s cannot beat a reset the upstream placed far in the future,
// so the 429 is returned unchanged and the caller's cooldown/failover path
// honours the exact Retry-After instead.
func callWithRateLimitRetry(ctx context.Context, providerLabel string, p providers.Provider, fn providerCallFunc) (io.ReadCloser, bool, int, error, bool) {
	body, isStream, status, err := fn(ctx)
	if status != http.StatusTooManyRequests || ctx.Err() != nil {
		return body, isStream, status, err, false
	}
	if ra := retryAfterDurationFor(p); ra > 0 {
		log.Printf("[GoRoute] trace=%s Provider %s returned HTTP 429 with Retry-After %s; skipping in-place retry; returning 429 for cooldown/failover", trace.FromContext(ctx), providerLabel, ra)
		return body, isStream, status, err, false
	}
	if body != nil {
		body.Close()
	}
	log.Printf("[GoRoute] trace=%s Provider %s returned HTTP 429; waiting %s and retrying once", trace.FromContext(ctx), providerLabel, rateLimitRetryDelay)
	if !sleepCtx(ctx, rateLimitRetryDelay) {
		return nil, false, 499, ctx.Err(), false
	}
	body, isStream, status, err = fn(ctx)
	return body, isStream, status, err, true
}

// callUpstreamWithRateLimitRetry is callWithRateLimitRetry for callUpstream
// callers. Each attempt gets its own timeout window. allowRetry is governed by
// the caller's combo attempt budget; rateLimitRetried reports whether the
// second upstream call was made. As in callWithRateLimitRetry, a fresh
// provider Retry-After skips the in-place retry and returns the 429
// unchanged for immediate cooldown/failover.
func callUpstreamWithRateLimitRetry(ctx context.Context, timeout time.Duration, providerLabel string, p providers.Provider, allowRetry bool, fn providerCallFunc) upstreamResult {
	first := callUpstream(ctx, timeout, fn)
	if !allowRetry || first.status != http.StatusTooManyRequests || first.timedOut || ctx.Err() != nil {
		return first
	}
	if ra := retryAfterDurationFor(p); ra > 0 {
		log.Printf("[GoRoute] trace=%s Provider %s returned HTTP 429 with Retry-After %s; skipping in-place retry; returning 429 for cooldown/failover", trace.FromContext(ctx), providerLabel, ra)
		return first
	}
	if first.body != nil {
		first.body.Close()
	}
	log.Printf("[GoRoute] trace=%s Provider %s returned HTTP 429; waiting %s and retrying once", trace.FromContext(ctx), providerLabel, rateLimitRetryDelay)
	if !sleepCtx(ctx, rateLimitRetryDelay) {
		return upstreamResult{status: 499, err: ctx.Err()}
	}

	second := callUpstream(ctx, timeout, fn)
	second.rateLimitRetried = true
	return second
}

// isTransientStatus reports whether an HTTP status is worth an in-place retry.
// Only 5xx server errors are transient here. HTTP 429 is retried once by
// callWithRateLimitRetry/callUpstreamWithRateLimitRetry before this layer;
// all other 4xx fail over immediately.
func isTransientStatus(code int) bool {
	switch code {
	case 500, 502, 503, 504:
		return true
	}
	return false
}

// maxRetryAfterCooldown caps an upstream Retry-After honored as a
// cooldown. A real daily-quota reset can be ~24h (86214s seen live on
// the free lane), so the cap leaves headroom above that for HTTP-date
// skew while still preventing an absurd upstream value from locking a
// provider out for weeks.
const maxRetryAfterCooldown = 48 * time.Hour

// retryAfterDurationFor returns the provider's fresh Retry-After via the
// optional RetryAfter() interface (never added to the shared
// providers.Provider interface), or 0 when the provider does not expose
// one or has no fresh value. This is the raw duration;
// retryAfterSecFor applies the cooldown clamp on top of it.
func retryAfterDurationFor(p providers.Provider) time.Duration {
	if p == nil {
		return 0
	}
	ra, ok := p.(interface{ RetryAfter() time.Duration })
	if !ok {
		return 0
	}
	if d := ra.RetryAfter(); d > 0 {
		return d
	}
	return 0
}

// retryAfterSecFor returns the provider's last parsed Retry-After in
// seconds via the optional RetryAfter() interface (never added to the
// shared providers.Provider interface), clamped to
// maxRetryAfterCooldown with a log line when clamping bites. Providers
// without the method, or with no fresh value, yield 0 and callers keep
// the existing ClassifyFailure defaults.
func retryAfterSecFor(p providers.Provider) int {
	d := retryAfterDurationFor(p)
	if d <= 0 {
		return 0
	}
	if d > maxRetryAfterCooldown {
		log.Printf("[GoRoute] Retry-After %v from provider %s clamped to %v for cooldown", d, p.ID(), maxRetryAfterCooldown)
		d = maxRetryAfterCooldown
	}
	return int(d.Seconds())
}

// markFailureCooldown applies pf's lockout: an upstream Retry-After on
// a 429 is honored exactly (MarkCooldownExact, bypassing the 1h cap and
// daily-quota override in MarkCooldown); everything else keeps the
// regular MarkCooldown behaviour.
func markFailureCooldown(providerID, model string, statusCode int, reason string, pf resilience.ProviderFailure) {
	if pf.RetryAfter > 0 && statusCode == http.StatusTooManyRequests {
		resilience.GlobalCooldown.MarkCooldownExact(providerID, model, statusCode, reason, pf.LockoutDelay)
		return
	}
	resilience.GlobalCooldown.MarkCooldown(providerID, model, statusCode, reason, pf.LockoutDelay)
}

// sleepCtx waits for d or until the context is cancelled. Returns false if the
// context was cancelled during the wait.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type Target struct {
	ProviderID   string  `json:"provider_id"`
	Model        string  `json:"model"`
	QuotaPercent float64 `json:"quota_percent,omitempty"`
}

type Combo struct {
	Name     string   `json:"name"`
	Strategy string   `json:"strategy"` // "failover", "round_robin", "lowest_latency", "quota_weighted"
	Targets  []Target `json:"targets"`
	counter  uint64
}

type TargetMetrics struct {
	EWMALatencyMs float64   `json:"ewma_latency_ms"`
	SampleCount   int64     `json:"sample_count"`
	LastLatencyMs int64     `json:"last_latency_ms"`
	LastSuccessAt time.Time `json:"last_success_at"`
	QuotaPercent  float64   `json:"quota_percent"`
}

type Router struct {
	mu        sync.RWMutex
	providers map[string]providers.Provider
	combos    map[string]*Combo
	// disabledProviders holds configured provider IDs that are switched off in
	// config. They are never registered, so without this set a combo target on
	// one of them is indistinguishable from a bare combo name in provider_id.
	disabledProviders map[string]bool

	metricsMu sync.RWMutex
	metrics   map[string]*TargetMetrics
}

func NewRouter() *Router {
	return &Router{
		providers:         make(map[string]providers.Provider),
		combos:            make(map[string]*Combo),
		disabledProviders: make(map[string]bool),
		metrics:           make(map[string]*TargetMetrics),
	}
}

func (r *Router) RegisterProvider(p providers.Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[p.ID()] = p
}

func (r *Router) RegisterCombo(name, strategy string, targets []Target) {
	r.mu.Lock()
	r.combos[name] = &Combo{
		Name:     name,
		Strategy: strategy,
		Targets:  targets,
	}
	r.mu.Unlock()

	for _, t := range targets {
		if t.QuotaPercent > 0 {
			r.SetTargetQuota(t.ProviderID, t.Model, t.QuotaPercent)
		}
	}
}

// MarkProviderDisabled records a configured provider that is switched off in
// config (and therefore never registered). Such a provider ID is a real
// provider reference, not a combo name, when it appears as a combo target's
// provider_id.
func (r *Router) MarkProviderDisabled(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disabledProviders[id] = true
}

// RegisterDisabledProviders replaces the set of configured-but-disabled
// provider IDs. Call it once per config load with every disabled provider.
func (r *Router) RegisterDisabledProviders(ids []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disabledProviders = make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			r.disabledProviders[id] = true
		}
	}
}

// IsKnownProvider reports whether id is a registered provider or a configured
// provider that is currently disabled. Targets on such an ID are provider
// targets, never nested combo references.
func (r *Router) IsKnownProvider(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.providers[id]; ok {
		return true
	}
	return r.disabledProviders[id]
}

// Clear drops all providers, combos, disabled markers and target metrics.
func (r *Router) Clear() {
	r.mu.Lock()
	r.providers = make(map[string]providers.Provider)
	r.combos = make(map[string]*Combo)
	r.disabledProviders = make(map[string]bool)
	r.mu.Unlock()

	r.metricsMu.Lock()
	r.metrics = make(map[string]*TargetMetrics)
	r.metricsMu.Unlock()
}

func (r *Router) GetProvider(id string) (providers.Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

func (r *Router) GetAllProviders() []providers.Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var list []providers.Provider
	for _, p := range r.providers {
		list = append(list, p)
	}
	return list
}

func (r *Router) GetCombos() map[string]*Combo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	res := make(map[string]*Combo, len(r.combos))
	for k, v := range r.combos {
		res[k] = v
	}
	return res
}

func targetKey(providerID, model string) string {
	return providerID + "/" + model
}

func (r *Router) RecordTargetLatency(providerID, model string, latencyMs int64) {
	key := targetKey(providerID, model)
	r.metricsMu.Lock()
	defer r.metricsMu.Unlock()

	m, ok := r.metrics[key]
	if !ok {
		m = &TargetMetrics{
			QuotaPercent: 100.0,
		}
		r.metrics[key] = m
	}

	const alpha = 0.25
	if m.SampleCount == 0 {
		m.EWMALatencyMs = float64(latencyMs)
	} else {
		m.EWMALatencyMs = alpha*float64(latencyMs) + (1.0-alpha)*m.EWMALatencyMs
	}
	m.SampleCount++
	m.LastLatencyMs = latencyMs
	m.LastSuccessAt = time.Now()
}

func (r *Router) SetTargetQuota(providerID, model string, percent float64) {
	key := targetKey(providerID, model)
	r.metricsMu.Lock()
	defer r.metricsMu.Unlock()

	m, ok := r.metrics[key]
	if !ok {
		m = &TargetMetrics{
			QuotaPercent: percent,
		}
		r.metrics[key] = m
		return
	}
	m.QuotaPercent = percent
}

func (r *Router) GetTargetMetrics(providerID, model string) TargetMetrics {
	key := targetKey(providerID, model)
	r.metricsMu.RLock()
	defer r.metricsMu.RUnlock()

	if m, ok := r.metrics[key]; ok {
		return *m
	}
	return TargetMetrics{
		QuotaPercent: 100.0,
	}
}

func (r *Router) GetAllMetrics() map[string]TargetMetrics {
	r.metricsMu.RLock()
	defer r.metricsMu.RUnlock()

	res := make(map[string]TargetMetrics, len(r.metrics))
	for k, v := range r.metrics {
		res[k] = *v
	}
	return res
}

func (r *Router) ResolveTarget(model string) (Target, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if strings.HasPrefix(model, "gr/") {
		model = strings.TrimPrefix(model, "gr/")
	} else if strings.HasPrefix(model, "goroute/") {
		model = strings.TrimPrefix(model, "goroute/")
	}
	if strings.HasPrefix(model, "agy/") {
		model = "antigravity/" + strings.TrimPrefix(model, "agy/")
	}
	// Claude Code discovery mirror alias (OmniRoute parity: ccDiscoveryAliasResolve.ts)
	// Claude Code CLI prefixes models with "claude/". Strip if "claude" is not an active provider.
	if strings.HasPrefix(model, "claude/") {
		if _, hasClaude := r.providers["claude"]; !hasClaude {
			sub := strings.TrimPrefix(model, "claude/")
			if sub == "auto" || strings.HasPrefix(sub, "combo/") {
				model = strings.TrimPrefix(sub, "combo/")
			} else {
				model = sub
			}
		}
	}
	if strings.HasPrefix(model, "claude-") {
		sub := strings.TrimPrefix(model, "claude-")
		r.mu.RLock()
		_, isSubCombo := r.combos[sub]
		r.mu.RUnlock()
		if isSubCombo {
			model = sub
		}
	}
	if strings.HasPrefix(model, "claude-") {
		sub := strings.TrimPrefix(model, "claude-")
		if _, ok := r.combos[sub]; ok {
			model = sub
		}
	}

	if combo, ok := r.combos[model]; ok && len(combo.Targets) > 0 {
		return r.resolveComboTarget(combo, make(map[string]bool), 0)
	}

	parts := strings.SplitN(model, "/", 2)
	if len(parts) == 2 {
		return Target{ProviderID: parts[0], Model: parts[1]}, true
	}

	var activeProvs []string
	for pid := range r.providers {
		activeProvs = append(activeProvs, pid)
	}

	if res, ok := fast.ResolveModel(model, activeProvs); ok && res != nil {
		return Target{ProviderID: res.ProviderID, Model: res.TargetModel}, true
	}

	// 4. Default model alias seed fallback (OmniRoute parity)
	defaultAliases := map[string]Target{
		"gemini-3.1-pro":                {ProviderID: "antigravity", Model: "gemini-pro-agent"},
		"gemini-3.1-flash-lite-preview": {ProviderID: "antigravity", Model: "gemini-3.1-flash-lite"},
		"claude-sonnet-4-6":             {ProviderID: "antigravity", Model: "claude-sonnet-4-6"},
		"claude-opus-4-6":               {ProviderID: "antigravity", Model: "claude-opus-4-6"},
		"claude-opus-4-6-thinking":      {ProviderID: "antigravity", Model: "claude-opus-4-6-thinking"},
		"gemini-flash":                  {ProviderID: "antigravity", Model: "gemini-2.5-flash"},
		"gemini-flash-lite":             {ProviderID: "antigravity", Model: "gemini-3.1-flash-lite"},
		"gemini-2.5-flash":              {ProviderID: "antigravity", Model: "gemini-2.5-flash"},
		"gemini-3.8-flash-high":         {ProviderID: "antigravity", Model: "gemini-3.8-flash-high"},
		"sonnet":                        {ProviderID: "antigravity", Model: "claude-sonnet-4-6"},
		"opus":                          {ProviderID: "antigravity", Model: "claude-opus-4-6"},
		"claude-sonnet-4.5":             {ProviderID: "kiro", Model: "claude-sonnet-4.5"},
		"claude-haiku-4.5":              {ProviderID: "kiro", Model: "claude-haiku-4.5"},
		"deepseek":                      {ProviderID: "kiro", Model: "deepseek-3.2"},
	}
	if target, ok := defaultAliases[model]; ok {
		if _, hasProv := r.providers[target.ProviderID]; hasProv {
			return target, true
		}
	}

	// 5. Check if any active provider directly supports this model
	ctx := context.Background()
	for pid, p := range r.providers {
		if mList, err := p.Models(ctx); err == nil {
			for _, m := range mList {
				if m.ID == model || strings.EqualFold(m.ID, model) {
					return Target{ProviderID: pid, Model: m.ID}, true
				}
			}
		}
	}

	return Target{}, false
}

// nestedComboFor resolves a combo target to the nested combo it references, or
// nil when the target is a plain provider target. The caller must hold r.mu.
// modelLookupForUnknown enables the executeComboRecursive legacy form where an
// unknown provider_id carries the combo name in model instead; the native
// resolveComboTarget path has never used it, so it stays off there.
//
// A target is a nested combo when its provider_id is "combo" or empty, when a
// registered provider's model names a combo (the composite shorthand), or when
// its provider_id names a combo and no provider with that ID is configured (the
// legacy shorthand). A configured-but-disabled provider is still a provider, so
// its target stays direct and is skipped later by the registration/health
// check; otherwise a disabled provider sharing a combo's name would cascade
// into that combo, or straight back into the combo being executed. A target
// never resolves to the combo currently executing: that is a cycle.
func (r *Router) nestedComboFor(current *Combo, target Target, modelLookupForUnknown bool) *Combo {
	lookup := func(name string) *Combo {
		sc, ok := r.combos[name]
		if !ok || sc == current {
			return nil
		}
		return sc
	}
	if target.ProviderID == "combo" || target.ProviderID == "" {
		return lookup(target.Model)
	}
	if _, isProv := r.providers[target.ProviderID]; isProv {
		return lookup(target.Model)
	}
	if r.disabledProviders[target.ProviderID] {
		return nil
	}
	if sc := lookup(target.ProviderID); sc != nil {
		return sc
	}
	if modelLookupForUnknown {
		return lookup(target.Model)
	}
	return nil
}

func (r *Router) resolveComboTarget(combo *Combo, visited map[string]bool, depth int) (Target, bool) {
	if depth > 8 || visited[combo.Name] {
		return Target{}, false
	}
	visited[combo.Name] = true
	defer delete(visited, combo.Name)

	ordered := r.orderTargets(combo)
	for _, t := range ordered {
		// Check if target refers to another combo (nested / composite combo)
		if sc := r.nestedComboFor(combo, t, false); sc != nil {
			if sub, found := r.resolveComboTarget(sc, visited, depth+1); found {
				return sub, true
			}
		}
		if !resilience.GlobalCooldown.IsCooling(t.ProviderID, t.Model) {
			return t, true
		}
	}
	if len(ordered) > 0 {
		return ordered[0], true
	}
	return Target{}, false
}

func (r *Router) ListModels(ctx context.Context) ([]providers.ModelInfo, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	seen := make(map[string]bool)
	var models []providers.ModelInfo

	// 1. Add configured combos
	for name := range r.combos {
		if !seen[name] {
			seen[name] = true
			models = append(models, providers.ModelInfo{
				ID:      name,
				Object:  "model",
				OwnedBy: "goroute",
			})
		}
	}

	// 2. Add standard curated aliases if requested or as fallback when no combos exist
	if len(models) == 0 || os.Getenv("EXPOSE_ALL_UPSTREAM_MODELS") == "true" {
		standardAliases := []string{
			"claude-3-7-sonnet",
			"claude-3-5-sonnet",
			"gpt-4o",
			"gpt-4o-mini",
		}
		for _, alias := range standardAliases {
			if !seen[alias] {
				seen[alias] = true
				models = append(models, providers.ModelInfo{
					ID:      alias,
					Object:  "model",
					OwnedBy: "goroute",
				})
			}
		}
	}

	// 3. Add provider direct models (only if EXPOSE_ALL_UPSTREAM_MODELS is set to avoid polluting CLI agent pickers)
	if os.Getenv("EXPOSE_ALL_UPSTREAM_MODELS") == "true" {
		for _, p := range r.providers {
			pCtx, pCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			pModels, err := p.Models(pCtx)
			pCancel()
			if err == nil {
				for _, m := range pModels {
					fullID := fmt.Sprintf("%s/%s", p.ID(), m.ID)
					if !seen[fullID] {
						seen[fullID] = true
						models = append(models, providers.ModelInfo{
							ID:      fullID,
							Object:  "model",
							OwnedBy: p.ID(),
						})
					}
				}
			}
		}
	}

	// 4. Claude Code discovery mirroring (OmniRoute parity: ccDiscoveryAlias)
	// Claude Code CLI only surfaces models with "claude" or "anthropic" prefix.
	// By default, mirror ONLY user-configured combos (e.g. claude/frontier, claude/deepseek, claude/gpt)
	// so the Claude Code model picker is clean and focused instead of listing hundreds of upstream models.
	// Raw provider models are only mirrored if EXPOSE_CC_DISCOVERY_ALIASES=true.
	exposeAll := os.Getenv("EXPOSE_CC_DISCOVERY_ALIASES") == "true" || os.Getenv("EXPOSE_CC_DISCOVERY_ALIASES") == "1"

	var ccMirrors []providers.ModelInfo
	for name := range r.combos {
		if !strings.HasPrefix(name, "claude") && !strings.HasPrefix(name, "anthropic") {
			mirrorSlash := "claude/" + name
			if !seen[mirrorSlash] {
				seen[mirrorSlash] = true
				ccMirrors = append(ccMirrors, providers.ModelInfo{
					ID:      mirrorSlash,
					Object:  "model",
					OwnedBy: "goroute-combo",
				})
			}
		}
	}

	if exposeAll {
		for _, m := range models {
			if !strings.HasPrefix(m.ID, "claude/") && !strings.HasPrefix(m.ID, "anthropic/") {
				mirrorID := "claude/" + m.ID
				if !seen[mirrorID] {
					seen[mirrorID] = true
					ccMirrors = append(ccMirrors, providers.ModelInfo{
						ID:      mirrorID,
						Object:  "model",
						OwnedBy: "goroute-cc",
					})
				}
			}
		}
	}
	models = append(models, ccMirrors...)

	return models, nil
}

// orderTargets reorders combo targets according to strategy
func (r *Router) orderTargets(combo *Combo) []Target {
	targets := make([]Target, len(combo.Targets))
	copy(targets, combo.Targets)

	switch combo.Strategy {
	case "round_robin":
		if len(targets) > 1 {
			offset := atomic.AddUint64(&combo.counter, 1) % uint64(len(targets))
			rotated := make([]Target, len(targets))
			for i := range targets {
				rotated[i] = targets[(int(offset)+i)%len(targets)]
			}
			return rotated
		}
	case "lowest_latency":
		// Sort targets by EWMA latency ascending
		// Cold-start targets (0 samples) are given an exploratory benchmark 5.0ms
		sort.SliceStable(targets, func(i, j int) bool {
			mi := r.GetTargetMetrics(targets[i].ProviderID, targets[i].Model)
			mj := r.GetTargetMetrics(targets[j].ProviderID, targets[j].Model)

			latI := mi.EWMALatencyMs
			if mi.SampleCount == 0 {
				latI = 5.0 // exploration priority
			}
			latJ := mj.EWMALatencyMs
			if mj.SampleCount == 0 {
				latJ = 5.0
			}
			if latI != latJ {
				return latI < latJ
			}
			return targets[i].ProviderID < targets[j].ProviderID
		})
	case "quota_weighted":
		// Sort targets by QuotaPercent descending
		// Targets with higher remaining quota percentage are tried first
		sort.SliceStable(targets, func(i, j int) bool {
			mi := r.GetTargetMetrics(targets[i].ProviderID, targets[i].Model)
			mj := r.GetTargetMetrics(targets[j].ProviderID, targets[j].Model)

			if mi.QuotaPercent != mj.QuotaPercent {
				return mi.QuotaPercent > mj.QuotaPercent
			}
			// Secondary sort: lowest EWMA latency
			return mi.EWMALatencyMs < mj.EWMALatencyMs
		})
	default:
		// "failover" or unspecified: preserves sequential fallback
	}

	return targets
}

// Execute routes the request, executing automatic failover or load balancing
// RouteMeta describes the upstream target that actually served a request.
type RouteMeta struct {
	ProviderID string
	Model      string
	ElapsedMs  int64
	Retries    int
}

func (r *Router) Execute(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	body, isStream, status, _, err := r.ExecuteEx(ctx, req)
	return body, isStream, status, err
}

// ExecuteEx is Execute plus the resolved upstream target metadata (provider +
// actual model), so callers can log what really served the request rather than
// the requested combo/alias name.
func (r *Router) ExecuteEx(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, *RouteMeta, error) {
	state := newCascadeState()
	body, isStream, status, err := r.execute(ctx, req, state)
	return body, isStream, status, state.meta(), err
}

func (r *Router) execute(ctx context.Context, req *providers.ChatRequest, state *cascadeState) (io.ReadCloser, bool, int, error) {
	model := req.Model
	if strings.HasPrefix(model, "gr/") {
		model = strings.TrimPrefix(model, "gr/")
	} else if strings.HasPrefix(model, "goroute/") {
		model = strings.TrimPrefix(model, "goroute/")
	}

	if strings.HasPrefix(model, "pool1/") {
		ctx = context.WithValue(ctx, "goroute-pool", "pool1")
		model = strings.TrimPrefix(model, "pool1/")
	} else if strings.HasPrefix(model, "pool2/") {
		ctx = context.WithValue(ctx, "goroute-pool", "pool2")
		model = strings.TrimPrefix(model, "pool2/")
	} else if strings.HasPrefix(model, "pool3/") {
		ctx = context.WithValue(ctx, "goroute-pool", "pool3")
		model = strings.TrimPrefix(model, "pool3/")
	}

	if strings.HasPrefix(model, "agy/") {
		model = "antigravity/" + strings.TrimPrefix(model, "agy/")
	}
	// Claude Code discovery mirror alias (OmniRoute parity: ccDiscoveryAliasResolve.ts)
	// Claude Code CLI prefixes models with "claude/". Strip if "claude" is not an active provider.
	if strings.HasPrefix(model, "claude/") {
		if _, hasClaude := r.providers["claude"]; !hasClaude {
			sub := strings.TrimPrefix(model, "claude/")
			if sub == "auto" || strings.HasPrefix(sub, "combo/") {
				model = strings.TrimPrefix(sub, "combo/")
			} else {
				model = sub
			}
		}
	}
	if strings.HasPrefix(model, "claude-") {
		sub := strings.TrimPrefix(model, "claude-")
		r.mu.RLock()
		_, isSubCombo := r.combos[sub]
		r.mu.RUnlock()
		if isSubCombo {
			model = sub
		}
	}

	normReq := *req
	normReq.Model = model

	r.mu.RLock()
	combo, isCombo := r.combos[normReq.Model]
	r.mu.RUnlock()

	// 2. High-speed Rust Model & Family Resolver if not exact combo match
	if !isCombo && !strings.Contains(normReq.Model, "/") {
		r.mu.RLock()
		var activeProvs []string
		for pid := range r.providers {
			activeProvs = append(activeProvs, pid)
		}
		r.mu.RUnlock()

		if res, ok := fast.ResolveModel(normReq.Model, activeProvs); ok && res != nil && res.ProviderID != "" {
			var targets []Target
			targets = append(targets, Target{
				ProviderID: res.ProviderID,
				Model:      res.TargetModel,
			})
			for _, fb := range res.Fallbacks {
				targets = append(targets, Target{
					ProviderID: fb.ProviderID,
					Model:      fb.TargetModel,
				})
			}
			combo = &Combo{
				Name:     normReq.Model,
				Strategy: "failover",
				Targets:  targets,
			}
			isCombo = true
		} else {
			// Substring heuristic alias lookup across combos
			lower := strings.ToLower(normReq.Model)
			r.mu.RLock()
			for name, c := range r.combos {
				cLower := strings.ToLower(name)
				if strings.Contains(lower, "opus") && strings.Contains(cLower, "opus") {
					combo = c
					isCombo = true
					break
				}
				if strings.Contains(lower, "haiku") && strings.Contains(cLower, "haiku") {
					combo = c
					isCombo = true
					break
				}
				if (strings.Contains(lower, "sonnet") || strings.Contains(lower, "claude")) && (strings.Contains(cLower, "sonnet") || strings.Contains(cLower, "claude")) {
					combo = c
					isCombo = true
					break
				}
				if strings.Contains(lower, "gemini") && strings.Contains(cLower, "gemini") {
					combo = c
					isCombo = true
					break
				}
			}
			r.mu.RUnlock()
		}
	}

	if isCombo && len(combo.Targets) > 0 {
		return r.executeComboRecursive(ctx, combo, &normReq, make(map[string]bool), 0, state)
	}

	// Direct model or provider/model lookup
	return r.executeDirect(ctx, &normReq, state)
}

func (r *Router) executeCombo(ctx context.Context, combo *Combo, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	return r.executeComboRecursive(ctx, combo, req, make(map[string]bool), 0, newCascadeState())
}

func (r *Router) executeComboRecursive(ctx context.Context, combo *Combo, req *providers.ChatRequest, visited map[string]bool, depth int, state *cascadeState) (io.ReadCloser, bool, int, error) {
	if depth > 8 || visited[combo.Name] {
		return nil, false, http.StatusLoopDetected, fmt.Errorf("combo recursion depth exceeded or cycle detected for combo %q", combo.Name)
	}
	visited[combo.Name] = true
	defer delete(visited, combo.Name)

	targets := r.orderTargets(combo)

	maxRetries := comboMaxRetries()
	retryDelay := comboRetryDelay()

	var lastErr error
	var lastStatus int

	for _, target := range targets {
		if ctx.Err() != nil {
			return nil, false, 499, ctx.Err()
		}

		// 1. Check if target refers to another combo (nested / composite combo).
		// A target on a registered or configured-but-disabled provider stays a
		// direct target: a disabled provider sharing a combo's name must not
		// cascade into that combo (or back into this one).
		var subCombo *Combo
		r.mu.RLock()
		subCombo = r.nestedComboFor(combo, target, true)
		r.mu.RUnlock()

		if subCombo != nil {
			log.Printf("[GoRoute] Cascading into nested combo %q (depth %d)", subCombo.Name, depth+1)
			body, isStream, statusCode, err := r.executeComboRecursive(ctx, subCombo, req, visited, depth+1, state)
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || statusCode == 499 {
				if body != nil {
					body.Close()
				}
				return nil, false, 499, ctx.Err()
			}
			if err == nil && statusCode >= 200 && statusCode < 400 {
				return body, isStream, statusCode, nil
			}
			lastErr = err
			if statusCode != 0 {
				lastStatus = statusCode
			}
			log.Printf("[GoRoute] Nested combo %q failed or exhausted: %v (status %d), falling through to next target", subCombo.Name, err, statusCode)
			continue
		}

		// 2. Direct provider target
		r.mu.RLock()
		prov, ok := r.providers[target.ProviderID]
		r.mu.RUnlock()

		if !ok || !prov.IsHealthy() {
			continue
		}

		// Skip providers already known quota-exhausted earlier in this request so
		// we don't cascade through every remaining target of the same provider.
		if state.exhaustedProviders[target.ProviderID] {
			log.Printf("[GoRoute] Skipping %s/%s (provider quota exhausted earlier this request)", target.ProviderID, target.Model)
			continue
		}

		if resilience.GlobalCooldown.IsCooling(target.ProviderID, target.Model) {
			log.Printf("[GoRoute] Skipping %s/%s (currently cooling down, %s remaining)", target.ProviderID, target.Model, resilience.GlobalCooldown.CooldownRemaining(target.ProviderID, target.Model).Round(time.Second))
			continue
		}

		// Circuit Breaker Fast-Fail (OmniRoute parity: adaptiveCircuit.ts)
		cb := resilience.GlobalCircuits.Get(target.ProviderID)
		if !cb.AllowRequest() {
			log.Printf("[GoRoute] Circuit Breaker OPEN for %s, skipping to next target", target.ProviderID)
			continue
		}

		// Pre-emptive Quota Fallback (OmniRoute Parity)
		// Skip targets automatically if remaining quota drops below 5% to avoid upstream 429
		targetMetrics := r.GetTargetMetrics(target.ProviderID, target.Model)
		if targetMetrics.QuotaPercent > 0.0 && targetMetrics.QuotaPercent < 5.0 {
			log.Printf("[GoRoute] Pre-emptive Quota Fallback: Skipping %s/%s (remaining quota %.1f%% < 5%% limit)", target.ProviderID, target.Model, targetMetrics.QuotaPercent)
			continue
		}

		rateLimitRetries := 0

		// Attempt this target with a bounded in-place retry for transient
		// failures before failing over to the next target.
		for attempt := 0; ; attempt++ {
			state.attempts++
			if state.attempts > maxComboAttempts {
				return nil, false, http.StatusServiceUnavailable, fmt.Errorf("combo %s exceeded maximum attempts (%d)", combo.Name, maxComboAttempts)
			}

			// Clone request with target model and sanitize parameters for provider/model
			targetReq := *req
			targetReq.Model = target.Model
			translator.SanitizeChatRequest(prov.ID(), prov.Type(), &targetReq)

			start := time.Now()
			timeout := targetTimeout(prov.Type())
			res := callUpstreamWithRateLimitRetry(ctx, timeout, target.ProviderID+"/"+target.Model, prov, state.attempts < maxComboAttempts, func(c context.Context) (io.ReadCloser, bool, int, error) {
				return prov.ChatCompletion(c, &targetReq)
			})
			if res.rateLimitRetried {
				state.attempts++
				rateLimitRetries++
				if state.attempts > maxComboAttempts {
					if res.body != nil {
						res.body.Close()
					}
					return nil, false, http.StatusServiceUnavailable, fmt.Errorf("combo %s exceeded maximum attempts (%d)", combo.Name, maxComboAttempts)
				}
			}
			body, isStream, statusCode, err := res.body, res.isStream, res.status, res.err
			elapsedMs := time.Since(start).Milliseconds()

			if res.timedOut {
				log.Printf("[GoRoute] trace=%s Timeout: %s/%s exceeded %s, counting as failure", trace.FromContext(ctx), target.ProviderID, target.Model, timeout)
				cb.RecordFailure()
				resilience.GlobalCooldown.MarkCooldown(target.ProviderID, target.Model, 0, "timeout", timeout)
				lastErr = fmt.Errorf("timeout: %s/%s exceeded %s", target.ProviderID, target.Model, timeout)
				lastStatus = http.StatusGatewayTimeout
				if body != nil {
					body.Close()
				}
				break
			}

			if ctx.Err() != nil || errors.Is(err, context.Canceled) || statusCode == 499 {
				if body != nil {
					body.Close()
				}
				return nil, false, 499, ctx.Err()
			}

			if err != nil {
				pf := resilience.ClassifyFailure(target.ProviderID, statusCode, err.Error(), retryAfterSecFor(prov))
				log.Printf("[GoRoute] Failover: target %s/%s failed [%s]: %v (status %d), cooling down for %v...", target.ProviderID, target.Model, pf.Type, err, statusCode, pf.LockoutDelay)
				markFailureCooldown(target.ProviderID, target.Model, statusCode, err.Error(), pf)
				cb.RecordFailure()
				lastErr = err
				if statusCode != 0 {
					lastStatus = statusCode
				}
				if pf.Type == resilience.FailureQuotaExhausted {
					state.exhaustedProviders[target.ProviderID] = true
				}
				// Retry only transport errors (status 0) and 5xx in place; never 4xx.
				if (statusCode == 0 || isTransientStatus(statusCode)) && attempt < maxRetries && !state.exhaustedProviders[target.ProviderID] {
					if !sleepCtx(ctx, retryDelay) {
						return nil, false, 499, ctx.Err()
					}
					continue
				}
				break
			}

			// If success (2xx or 3xx), check the slow-response threshold before
			// recording success so the circuit breaker sees exactly one outcome.
			// An off budget (0) never counts as slow: isSlowResponse skips the
			// comparison entirely so elapsed time cannot exceed it.
			if statusCode >= 200 && statusCode < 400 {
				if budgetMs := targetTimeoutMs(prov.Type()); isSlowResponse(elapsedMs, budgetMs) {
					log.Printf("[GoRoute] Slow response: %s/%s took %dms (>%dms), counting as failure", target.ProviderID, target.Model, elapsedMs, budgetMs)
					cb.RecordFailure()
					resilience.GlobalCooldown.MarkCooldown(target.ProviderID, target.Model, 0, "slow response", timeout)
					lastErr = fmt.Errorf("slow response: %s/%s took %dms", target.ProviderID, target.Model, elapsedMs)
					lastStatus = statusCode
					body.Close()
					continue
				}
				cb.RecordSuccess()
				// A genuine success proves the target is not
				// exhausted: clear any cooldown a parallel
				// request's 429 may have recorded (same
				// providerID+"/"+model key MarkCooldown writes).
				resilience.GlobalCooldown.Reset(target.ProviderID + "/" + target.Model)
				r.RecordTargetLatency(target.ProviderID, target.Model, elapsedMs)
				state.providerID, state.model, state.elapsedMs = target.ProviderID, target.Model, elapsedMs
				state.retries = attempt + rateLimitRetries
				return body, isStream, statusCode, nil
			}

			// Upstream target failed (4xx or 5xx): close body, mark cooldown, and cascade!
			var errReason string
			if body != nil {
				errBytes, _ := io.ReadAll(io.LimitReader(body, 2048))
				errReason = string(errBytes)
				body.Close()
			}
			if errReason == "" {
				errReason = fmt.Sprintf("HTTP %d", statusCode)
			}
			log.Printf("[GoRoute] Failover: target %s/%s returned HTTP %d (%s), trying next target...", target.ProviderID, target.Model, statusCode, errReason)

			// Cooldown policy: classify failure using resilience engine. Transient rate limits
			// and quota-class 429s without a Retry-After get a short 60s cooloff (a real
			// Retry-After is honoured exactly via markFailureCooldown); 5xx outages get 20s;
			// a 400/422 client error gets the invalid-request 3-minute base lockout from
			// ClassifyFailure (owner decision: client errors cool the target too; a later
			// success clears it).
			pf := resilience.ClassifyFailure(target.ProviderID, statusCode, errReason, retryAfterSecFor(prov))
			markFailureCooldown(target.ProviderID, target.Model, statusCode, errReason, pf)
			if pf.Type == resilience.FailureQuotaExhausted {
				state.exhaustedProviders[target.ProviderID] = true
			}
			lastStatus = statusCode
			lastErr = fmt.Errorf("target %s/%s returned HTTP %d: %s", target.ProviderID, target.Model, statusCode, errReason)

			// In-place retry for transient upstream failures before moving on.
			if isTransientStatus(statusCode) && attempt < maxRetries && !state.exhaustedProviders[target.ProviderID] {
				if !sleepCtx(ctx, retryDelay) {
					return nil, false, 499, ctx.Err()
				}
				continue
			}
			// Continue cascade loop to next target!
			break
		}
	}

	if lastErr != nil {
		return nil, false, lastStatus, lastErr
	}
	if lastStatus != 0 {
		return nil, false, lastStatus, fmt.Errorf("all combo targets failed, last status: %d", lastStatus)
	}

	return nil, false, http.StatusServiceUnavailable, fmt.Errorf("no available targets for combo %s", combo.Name)
}

// rankProvidersForModel returns healthy providers sorted deterministically by model affinity
func (r *Router) rankProvidersForModel(model string) []providers.Provider {
	lower := strings.ToLower(model)
	var list []providers.Provider
	for _, p := range r.providers {
		if p.IsHealthy() {
			list = append(list, p)
		}
	}

	scoreProvider := func(p providers.Provider) int {
		pType := strings.ToLower(p.Type())
		pID := strings.ToLower(p.ID())

		// Claude / Anthropic affinity
		if strings.Contains(lower, "claude") || strings.Contains(lower, "anthropic") || strings.Contains(lower, "haiku") || strings.Contains(lower, "sonnet") || strings.Contains(lower, "opus") {
			if pType == "anthropic" || pID == "anthropic" {
				return 100
			}
			if pType == "kiro" || pID == "kiro" {
				return 90
			}
			if pType == "antigravity" || pID == "antigravity" {
				return 85
			}
		}

		// Gemini affinity
		if strings.Contains(lower, "gemini") {
			if pType == "antigravity" || pID == "antigravity" {
				return 100
			}
			if pType == "google" || pID == "gemini" {
				return 90
			}
		}

		// OpenAI / GPT / Codex affinity
		if strings.Contains(lower, "gpt") || strings.Contains(lower, "o1") || strings.Contains(lower, "o3") || strings.Contains(lower, "codex") {
			if pType == "codex" || pID == "codex" {
				return 100
			}
			if pType == "openai" {
				return 90
			}
		}

		// DeepSeek affinity
		if strings.Contains(lower, "deepseek") {
			if strings.Contains(pID, "deepseek") {
				return 100
			}
			if pType == "kiro" || pID == "kiro" {
				return 80
			}
		}

		return 10
	}

	sort.SliceStable(list, func(i, j int) bool {
		scoreI := scoreProvider(list[i])
		scoreJ := scoreProvider(list[j])
		if scoreI != scoreJ {
			return scoreI > scoreJ
		}
		return list[i].ID() < list[j].ID()
	})

	return list
}

func (r *Router) executeDirect(ctx context.Context, req *providers.ChatRequest, state *cascadeState) (io.ReadCloser, bool, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Check if model contains provider prefix, e.g. "antigravity/claude-3-7-sonnet"
	parts := strings.SplitN(req.Model, "/", 2)
	if len(parts) == 2 {
		provID := parts[0]
		modelName := parts[1]
		prov, ok := r.providers[provID]
		if !ok && provID == "opencode" {
			for _, p := range r.providers {
				if p.Type() == "opencode-cli" {
					prov, ok = p, true
					break
				}
			}
		}
		if ok {
			targetReq := *req
			if prov.Type() != "opencode-cli" {
				targetReq.Model = modelName
			}
			translator.SanitizeChatRequest(prov.ID(), prov.Type(), &targetReq)
			start := time.Now()
			body, isStream, statusCode, err, rateLimitRetried := callWithRateLimitRetry(ctx, provID+"/"+modelName, prov, func(c context.Context) (io.ReadCloser, bool, int, error) {
				return prov.ChatCompletion(c, &targetReq)
			})
			state.retries = 0
			if rateLimitRetried {
				state.retries = 1
				state.attempts++
			}
			if err == nil && statusCode >= 200 && statusCode < 400 {
				r.RecordTargetLatency(provID, modelName, time.Since(start).Milliseconds())
				// Same success-clears-cooldown rule as the
				// combo/direct-failover sites above, under
				// the provID+"/"+modelName key this branch
				// uses to label the target.
				resilience.GlobalCooldown.Reset(provID + "/" + modelName)
				state.providerID, state.model, state.elapsedMs = provID, modelName, time.Since(start).Milliseconds()
			}
			return body, isStream, statusCode, err
		}
	}

	// Deterministic model-affinity failover across healthy, non-cooling providers
	var lastErr error
	var lastStatus int
	maxRetries := comboMaxRetries()
	retryDelay := comboRetryDelay()
	candidates := r.rankProvidersForModel(req.Model)
	for _, p := range candidates {
		if ctx.Err() != nil {
			return nil, false, 499, ctx.Err()
		}
		if state.exhaustedProviders[p.ID()] {
			continue
		}
		if resilience.GlobalCooldown.IsCooling(p.ID(), req.Model) {
			continue
		}
		cb := resilience.GlobalCircuits.Get(p.ID())
		if !cb.AllowRequest() {
			continue
		}
		rateLimitRetries := 0
		for attempt := 0; ; attempt++ {
			state.attempts++
			if state.attempts > maxComboAttempts {
				return nil, false, http.StatusServiceUnavailable, fmt.Errorf("exceeded maximum attempts (%d) routing model %s", maxComboAttempts, req.Model)
			}
			targetReq := *req
			translator.SanitizeChatRequest(p.ID(), p.Type(), &targetReq)
			start := time.Now()
			timeout := targetTimeout(p.Type())
			res := callUpstreamWithRateLimitRetry(ctx, timeout, p.ID()+"/"+req.Model, p, state.attempts < maxComboAttempts, func(c context.Context) (io.ReadCloser, bool, int, error) {
				return p.ChatCompletion(c, &targetReq)
			})
			if res.rateLimitRetried {
				state.attempts++
				rateLimitRetries++
				if state.attempts > maxComboAttempts {
					if res.body != nil {
						res.body.Close()
					}
					return nil, false, http.StatusServiceUnavailable, fmt.Errorf("exceeded maximum attempts (%d) routing model %s", maxComboAttempts, req.Model)
				}
			}
			body, isStream, statusCode, err := res.body, res.isStream, res.status, res.err
			if res.timedOut {
				log.Printf("[GoRoute] trace=%s Timeout: %s/%s exceeded %s, counting as failure", trace.FromContext(ctx), p.ID(), req.Model, timeout)
				cb.RecordFailure()
				resilience.GlobalCooldown.MarkCooldown(p.ID(), req.Model, 0, "timeout", timeout)
				lastErr = fmt.Errorf("timeout: %s/%s exceeded %s", p.ID(), req.Model, timeout)
				lastStatus = http.StatusGatewayTimeout
				if body != nil {
					body.Close()
				}
				break
			}
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || statusCode == 499 {
				if body != nil {
					body.Close()
				}
				return nil, false, 499, ctx.Err()
			}
			if err == nil && statusCode >= 200 && statusCode < 400 {
				// Off budget (0) never counts as slow: isSlowResponse skips
				// the comparison entirely so elapsed time cannot exceed it.
				if elapsed := time.Since(start).Milliseconds(); isSlowResponse(elapsed, targetTimeoutMs(p.Type())) {
					log.Printf("[GoRoute] Slow response: %s/%s took %dms (>%dms), counting as failure", p.ID(), req.Model, elapsed, targetTimeoutMs(p.Type()))
					cb.RecordFailure()
					resilience.GlobalCooldown.MarkCooldown(p.ID(), req.Model, 0, "slow response", timeout)
					lastErr = fmt.Errorf("slow response: %s/%s took %dms", p.ID(), req.Model, elapsed)
					lastStatus = statusCode
					body.Close()
					break
				}
				r.RecordTargetLatency(p.ID(), req.Model, time.Since(start).Milliseconds())
				cb.RecordSuccess()
				// A genuine success proves the target is not
				// exhausted: clear any cooldown a parallel
				// request's 429 may have recorded (same
				// providerID+"/"+model key MarkCooldown writes).
				resilience.GlobalCooldown.Reset(p.ID() + "/" + req.Model)
				state.providerID, state.model, state.elapsedMs = p.ID(), req.Model, time.Since(start).Milliseconds()
				state.retries = attempt + rateLimitRetries
				return body, isStream, statusCode, nil
			}
			errMsg := "executeDirect failover"
			if err != nil {
				errMsg = err.Error()
			} else if body != nil {
				errBytes, _ := io.ReadAll(io.LimitReader(body, 2048))
				errMsg = string(errBytes)
			}
			if errMsg == "" {
				errMsg = fmt.Sprintf("HTTP %d", statusCode)
			}
			pf := resilience.ClassifyFailure(p.ID(), statusCode, errMsg, retryAfterSecFor(p))
			log.Printf("[GoRoute] executeDirect: provider %s failed [%s] (status %d, err: %v), cooling down for %v...", p.ID(), pf.Type, statusCode, err, pf.LockoutDelay)
			markFailureCooldown(p.ID(), req.Model, statusCode, errMsg, pf)
			cb.RecordFailure()
			if pf.Type == resilience.FailureQuotaExhausted {
				state.exhaustedProviders[p.ID()] = true
			}
			lastErr = err
			if err == nil {
				lastErr = fmt.Errorf("provider %s returned HTTP %d: %s", p.ID(), statusCode, errMsg)
			}
			lastStatus = statusCode
			if body != nil {
				body.Close()
			}
			// In-place retry for 5xx / transport failures before failing over; never 4xx.
			if (statusCode == 0 || isTransientStatus(statusCode)) && attempt < maxRetries && !state.exhaustedProviders[p.ID()] {
				if !sleepCtx(ctx, retryDelay) {
					return nil, false, 499, ctx.Err()
				}
				continue
			}
			break
		}
	}

	if lastErr != nil {
		return nil, false, lastStatus, lastErr
	}
	return nil, false, http.StatusNotFound, fmt.Errorf("no provider found for model: %s", req.Model)
}

func (r *Router) ExecuteEmbeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Check if model contains provider prefix, e.g. "openai/text-embedding-3-small"
	if strings.Contains(req.Model, "/") {
		parts := strings.SplitN(req.Model, "/", 2)
		provID := parts[0]
		modelName := parts[1]
		if prov, ok := r.providers[provID]; ok && prov.IsHealthy() {
			targetReq := *req
			targetReq.Model = modelName
			return prov.Embeddings(ctx, &targetReq)
		}
	}

	// Try each healthy provider
	var lastErr error
	for _, prov := range r.providers {
		if !prov.IsHealthy() {
			continue
		}
		resp, err := prov.Embeddings(ctx, req)
		if err == nil && resp != nil {
			return resp, nil
		}
		lastErr = err
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no provider available for embeddings")
}
