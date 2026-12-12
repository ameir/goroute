package opencodecli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/sessionstore"
)

// Per-conversation reuse of local-service sessions.
//
// The service assigns session ids (POST /api/session); creating one per
// request and deleting it afterwards (the previous behaviour) threw away
// the service-side conversation on every turn. Instead this provider
// keeps one service session per downstream conversation in the shared
// sessionstore, keyed by sessionstore.ConversationKey (inbound session
// identity, else a hash of project+first message — the identical
// model-free formula the direct provider uses, so a model switch
// keeps the same key and hence the same service session; the model
// is applied via the model-selection call, never part of the key).
// A native-shaped inbound id is NOT used verbatim here — it is not a
// session id in this service — it simply keys the store like any
// other inbound identity. The store applies no TTL: entries live
// until LRU capacity eviction or an explicit miss eviction.
//
// A stored entry is reused only after a message-list GET verifies the
// service still holds the session (a 404, or any non-context
// verification failure, falls back to a MISS: entry evicted, fresh
// session created, full flattened history sent). The same GET yields
// this turn's poll baselines (newest created time and message count):
// messages at or before them belong to earlier turns and are ignored
// by this turn's error/reply extraction on the poll-fallback path.
// The event-stream path ignores the baselines (subscribe-before-
// prompt plus per-session fan-out already scopes the turn); the
// check is kept because it is the only verified liveness probe for
// a stored session and the fallback poll still needs its baselines.
// How the prompt is sent then depends on the model:
//
//   - same model as stored: the exact prefix/delta rule — the new
//     flattened prompt must have the exact text last sent to that
//     session as a prefix (verified by sha256 of the stored prefix
//     length) AND extend it; only the appended delta is sent. An
//     edited/regenerated/truncated history, or an unchanged replay,
//     is a miss.
//   - model switch: the session is KEPT (switching models must not
//     mint a new session against per-session quota), the new model is
//     re-issued via the model-selection call in step 3 of
//     ChatCompletion, the FULL flattened history is sent (delta
//     continuity is not assumed across models), and the stored
//     modelSpec is updated on a successful re-issue (preserving the
//     sent-prefix state; the post-prompt record advances it only when
//     the prompt is accepted). If the re-issue fails (non-context
//     error), the provider logs once, evicts, and falls back to a
//     fresh session + full history.
//
// Concurrency: turns of one conversation are serialized with a
// per-conversation mutex (a 1-capacity channel semaphore so waiting
// respects the caller's generation-budget context). A contending turn
// WAITS for the in-flight turn to finish — its budget bounding the
// wait — rather than falling back to a fresh session, so two prompts
// can never interleave into one service session and the waiter then
// becomes a normal delta hit. Different conversations proceed in
// parallel.
//
// Deletion: a session that is being reused is never deleted when a
// request finishes. The service session is deleted (best effort,
// ~3s-capped, see deleteSession) only when (a) a MISS-created session
// is abandoned before any prompt was accepted (model-select expiry or
// prompt failure — synchronous, on the failing request itself), or
// (b) the store drops its entry (LRU capacity eviction via the
// store's onEvict callback, or explicit eviction on a miss — diverged/identical
// same-model history, dead session, or failed model re-issue —
// launched in a goroutine so a mass idle-expiry prune cannot stall an
// unrelated turn of a different conversation on dead-session deletes).
type cliSessionEntry struct {
	sessionID string
	// modelSpec is the stripped model spec ("provider" is derivable via
	// splitModel) this session was configured with.
	modelSpec string
	// sentHash is the sha256 hex of the full flattened prompt last
	// accepted by the service on this session; sentLen is its byte
	// length. Together they verify the prefix rule without retaining
	// the whole prompt text per entry.
	sentHash string
	sentLen  int
}

func promptHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// createServiceSession POSTs /api/session and returns the
// service-assigned id. Error shapes are exactly the miss-path ones
// ChatCompletion has always returned (generation-context expiry ->
// 504/502 shape, other failures -> codeOr(code, 502) create-failed,
// empty id -> 502 missing-id); it is shared by the initial miss path
// and the failed-model-re-issue fallback.
func (p *Provider) createServiceSession(ctx, parentCtx context.Context, budget time.Duration, deadline time.Time) (string, int, error) {
	var sessRaw json.RawMessage
	if code, err := p.do(ctx, http.MethodPost, "/api/session", map[string]interface{}{}, &sessRaw); err != nil || code >= 300 {
		if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
			// No session id yet, so there is nothing to interrupt.
			return "", status, exp
		}
		return "", codeOr(code, http.StatusBadGateway), fmt.Errorf("opencode: create session failed: %v", err)
	}
	sessionID := jsonField(sessRaw, "id")
	if sessionID == "" {
		return "", http.StatusBadGateway, fmt.Errorf("opencode: session id missing")
	}
	return sessionID, 0, nil
}

// sessions returns the provider's shared session store, lazily creating
// it (with the eviction-deletes-session callback) for providers not
// built through the constructor. Store callbacks fire after the store
// lock is released, and this accessor releases p.mu before returning,
// so the callback's HTTP delete can never deadlock on provider locks.
func (p *Provider) sessions() *sessionstore.Store[cliSessionEntry] {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sess == nil {
		// No TTL (0): sessions live until LRU capacity eviction or an
		// explicit miss eviction — never by time.
		p.sess = sessionstore.NewWithLimits[cliSessionEntry](
			sessionstore.DefaultMaxEntries,
			0,
			func(_ string, e cliSessionEntry) { go p.deleteSession(e.sessionID) },
		)
	}
	return p.sess
}

// resolveProject picks the project segment of the conversation key the
// same way the direct provider does: the downstream caller's inbound
// header (ChatRequest.ProjectID, via CaptureInboundHeaders) wins, then
// an operator-configured provider header, then "global".
func (p *Provider) resolveProject(inbound string) string {
	if v := strings.TrimSpace(inbound); v != "" {
		return v
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if v := strings.TrimSpace(headerValue(p.headers, "x-opencode-project")); v != "" {
		return v
	}
	return "global"
}

func headerValue(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// conversationKey resolves the shared-store key for one request: the
// shared model-free sessionstore.ConversationKey over the resolved
// project and the first message (inbound session identity wins when
// present). The model is never an input, so a model switch — bare or
// inbound-keyed — keeps the same key and hence the same service
// session (the model is applied via the model-selection call).
func (p *Provider) conversationKey(req *providers.ChatRequest) string {
	firstRole, firstText := "", ""
	if len(req.Messages) > 0 {
		firstRole = req.Messages[0].Role
		firstText = contentToString(req.Messages[0].Content)
	}
	return sessionstore.ConversationKey(p.resolveProject(req.ProjectID), req.SessionID, firstRole, firstText)
}

// convLock is a per-conversation semaphore (capacity 1) with a refcount
// so its map entry can be dropped when the last user leaves. refs is
// guarded by Provider.locksMu.
type convLock struct {
	sem  chan struct{}
	refs int
}

// acquireConversation takes the per-conversation lock for key, waiting
// until the previous turn of the same conversation finishes or ctx
// expires (the generation budget in ChatCompletion). On success it
// returns the release func; on ctx expiry nothing was acquired and the
// caller reports the usual generation-context error shape.
func (p *Provider) acquireConversation(ctx context.Context, key string) (release func(), ok bool) {
	p.locksMu.Lock()
	if p.convLocks == nil {
		p.convLocks = make(map[string]*convLock)
	}
	l, exists := p.convLocks[key]
	if !exists {
		l = &convLock{sem: make(chan struct{}, 1)}
		p.convLocks[key] = l
	}
	l.refs++
	p.locksMu.Unlock()

	releaseRefs := func() {
		p.locksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(p.convLocks, key)
		}
		p.locksMu.Unlock()
	}
	select {
	case l.sem <- struct{}{}:
		return func() {
			<-l.sem
			releaseRefs()
		}, true
	case <-ctx.Done():
		releaseRefs()
		return nil, false
	}
}

// sessionExists verifies that the service still holds sessionID by
// listing its messages (the endpoint returns 404 for a dead session).
// On success it also returns this turn's baselines into the session's
// history: the greatest message created time (ms) currently present
// (0 for an empty list) and the current message count. The poll
// fallback only considers messages past both baselines, so earlier
// turns' replies and error rows — including any without a timestamp —
// cannot leak into this turn. The event path needs no baselines but
// keeps the call: it is the reuse liveness probe, and skipping it
// would leave the fallback without them.
func (p *Provider) sessionExists(ctx context.Context, sessionID string) (exists bool, watermark int64, count int) {
	var raw json.RawMessage
	code, err := p.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/message?order=asc&limit=200", nil, &raw)
	if err != nil || code >= 300 {
		return false, 0, 0
	}
	watermark, count = messageListBaselines(raw)
	return true, watermark, count
}

// messageListBaselines returns (greatest time.created in ms, message
// count) for a message-list payload, both 0 if it does not parse.
func messageListBaselines(raw json.RawMessage) (int64, int) {
	raw = unwrap(raw)
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil {
		return 0, 0
	}
	arr, _ := m["data"].([]interface{})
	if arr == nil {
		if json.Unmarshal(raw, &arr) != nil {
			return 0, 0
		}
	}
	var max int64
	for _, e := range arr {
		em, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		if tm, ok := em["time"].(map[string]interface{}); ok {
			if f, ok := tm["created"].(float64); ok && int64(f) > max {
				max = int64(f)
			}
		}
	}
	return max, len(arr)
}
