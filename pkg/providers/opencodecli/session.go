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
//
// Message-list reads page from the NEWEST rows (order=desc&limit=
// messagePollLimit, reversed back to chronological order in memory):
// sessions have no TTL and accumulate a user row, an assistant row
// and a row per tool call/result on every turn, so an asc&limit=200
// read returns the OLDEST 200 rows of a long session and truncates
// the newest turn entirely (a stale prior reply, or an empty one).
// Descending order is verified against the live 2.4.6 service.
//
// On top of that, a settled provider that can fall back to message
// reads (pure poll, or the hybrid blocking-prompt + event path
// whose safety net reads the list) applies a reuse size guard: a
// stored session whose newest-window count reaches
// reuseSizeThreshold is treated as a MISS (evicted, fresh session,
// full history). The guard is not applied to prompt_async event
// providers — that path has no message-list window at all, so they
// keep reusing long sessions — and it bounds the risk if ordering
// ever regresses, while keeping turns fast on huge sessions. A
// provider that has not settled yet and degrades mid-turn is
// covered by the descending read for that turn and by the guard
// from the next turn on.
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
// same-model history, dead session, size guard, or failed model re-issue —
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

const (
	// messagePollLimit is the page size for message-list reads
	// (session verification and the poll loop). Reads request the
	// NEWEST messagePollLimit rows (order=desc) and reverse them in
	// memory, so a reused session that has outgrown the window
	// still shows the current turn instead of its oldest rows.
	messagePollLimit = 200

	// reuseSizeThreshold bounds poll-path session reuse: a stored
	// session whose newest-window message count reaches this many
	// rows is treated as a MISS on the next turn (evicted, fresh
	// service session, full history resent). 160 leaves 40 rows of
	// headroom under the 200-row poll window for the user row, the
	// assistant row(s) and any tool call/result rows a single turn
	// adds, and keeps poll turns fast on huge sessions. The count
	// is the newest-window length, so a session with more than 200
	// rows reports 200 and trips the guard exactly as one with
	// 160 does. Only providers settled on a message-read path
	// (pure poll or hybrid; see sessionExists/ChatCompletion) are
	// guarded: the prompt_async event path has no such window.
	reuseSizeThreshold = 160
)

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

// messageListPath is the message-list read shared by the reuse
// probe and the poll loop: the newest messagePollLimit rows,
// newest first (order=desc, verified supported by the live
// service). Paging from the newest end is what keeps a long-lived
// reused session's current turn visible once its history passes
// the window; an asc read would return the oldest rows instead.
func messageListPath(sessionID string) string {
	return fmt.Sprintf("/api/session/%s/message?order=desc&limit=%d",
		url.PathEscape(sessionID), messagePollLimit)
}

// sessionExists verifies that the service still holds sessionID by
// listing its messages (the endpoint returns 404 for a dead session).
// On success it also returns this turn's baselines into the session's
// history: the greatest message created time (ms) currently present
// (0 for an empty list) and the count of rows in the newest window
// (the exact total when the session fits the window, otherwise
// messagePollLimit — saturated, which is exactly what the reuse
// size guard keys on). Because the read is newest-first, the
// watermark is the true newest pre-turn row even for sessions far
// longer than the window, where an asc read's watermark would be
// stuck at the oldest window's end. The poll fallback only
// considers messages past both baselines (translated into its
// current window by effectivePollSkip), so earlier turns' replies
// and error rows — including any without a timestamp in an
// unsaturated window — cannot leak into this turn. The event path
// needs no baselines but keeps the call: it is the reuse liveness
// probe, and skipping it would leave the fallback without them.
func (p *Provider) sessionExists(ctx context.Context, sessionID string) (exists bool, watermark int64, count int) {
	var raw json.RawMessage
	code, err := p.do(ctx, http.MethodGet, messageListPath(sessionID), nil, &raw)
	if err != nil || code >= 300 {
		return false, 0, 0
	}
	watermark, count = messageListBaselines(raw)
	return true, watermark, count
}

// messageListElements returns the raw elements of a message-list
// payload ({"data":[...]} or a bare array), preserving each element
// byte-for-byte. ok is false when neither shape parses.
func messageListElements(raw json.RawMessage) (elems []json.RawMessage, ok bool) {
	var obj struct {
		Data []json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Data != nil {
		return obj.Data, true
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil && arr != nil {
		return arr, true
	}
	if unwrapped := unwrap(raw); string(unwrapped) != string(raw) {
		return messageListElements(unwrapped)
	}
	return nil, false
}

// reverseDescMessageList rewrites a newest-first (order=desc)
// message-list payload in chronological (ascending) order, so the
// existing extractReplyFrom/extractErrorAfter baselines — written
// for ascending lists — apply unchanged. Payloads that do not
// parse, or hold fewer than two rows, are returned as-is.
func reverseDescMessageList(raw json.RawMessage) json.RawMessage {
	elems, ok := messageListElements(raw)
	if !ok || len(elems) < 2 {
		return raw
	}
	for i, j := 0, len(elems)-1; i < j; i, j = i+1, j-1 {
		elems[i], elems[j] = elems[j], elems[i]
	}
	out, err := json.Marshal(map[string][]json.RawMessage{"data": elems})
	if err != nil {
		return raw
	}
	return out
}

// messageCreated returns a message row's time.created (ms).
func messageCreated(e json.RawMessage) (int64, bool) {
	var m struct {
		Time *struct {
			Created float64 `json:"created"`
		} `json:"time"`
	}
	if json.Unmarshal(e, &m) != nil || m.Time == nil {
		return 0, false
	}
	return int64(m.Time.Created), true
}

// effectivePollSkip translates the verification baselines (after =
// pre-turn watermark+1, before = pre-turn newest-window count)
// into the position baseline for a poll fetch. raw must already be
// chronological (see reverseDescMessageList): the poll window is
// the newest messagePollLimit rows, so when the window is saturated
// the pre-turn rows still inside it are only its head — the
// absolute pre-turn count no longer lines up with window positions
// (using it raw would skip into the new turn's rows, or past them).
// The boundary is therefore re-derived from the watermark: the
// last row created before `after` is the last pre-turn row still
// visible, and everything after it is this turn's. When no
// pre-turn timestamped row remains in the window, the window
// starts inside the new turn and nothing is skipped. In an
// unsaturated window the whole history is visible and the
// original count is exact — including for rows without a
// timestamp, which the watermark cannot place.
func effectivePollSkip(raw json.RawMessage, after int64, before int) int {
	elems, ok := messageListElements(raw)
	if !ok || len(elems) == 0 || before <= 0 {
		return 0
	}
	if len(elems) < messagePollLimit {
		if before < len(elems) {
			return before
		}
		return len(elems)
	}
	lastPre := -1
	hasNewTimestamped := false
	for i, e := range elems {
		created, has := messageCreated(e)
		if !has {
			continue
		}
		if created < after {
			lastPre = i
		} else {
			hasNewTimestamped = true
		}
	}
	if lastPre >= 0 {
		return lastPre + 1
	}
	if hasNewTimestamped {
		return 0
	}
	if before < len(elems) {
		return before
	}
	return len(elems)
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
