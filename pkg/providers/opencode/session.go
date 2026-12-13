package opencode

import (
	"regexp"
	"strings"

	"github.com/ziuus/goroute/pkg/sessionstore"
)

// Per-conversation stable upstream sessions for the OpenCode lane.
//
// Upstream free-tier quota is accounted per session: minting a fresh
// session id on every request burns through it and surfaces as
// 429 FreeUsageLimitError with growing reset-after delays, while the
// genuine CLI reuses one long-lived canonical session per conversation
// (9router observed the same live). So the free lane resolves ONE
// session id per conversation and reuses it:
//
//   - A downstream session id that already matches the CLI's native
//     shape (ses_ + 12 hex + 14 base62) is used verbatim — it is the
//     real CLI's own canonical session. It is not ours to evict.
//   - Any other inbound session identity (x-opencode-session /
//     x-session-id / x-conversation-id ...) keys the shared store
//     directly via sessionstore.ConversationKey's inbound branch.
//   - Otherwise the key is a hash of (project, first-message
//     role+text) — WITHOUT the model (the shared helper takes no
//     model input): this provider's session id is only a header /
//     prompt_cache_key, nothing binds it to a model upstream, so
//     switching models must reuse the same session instead of
//     minting a new one and burning quota. Only the first message
//     is turn-invariant: later turns append after it, so hashing
//     deeper history would mint a new session per turn. The same
//     model-free formula keys the cli provider's store.
//
// Ids are minted by newSessionID (real current time, small counter):
// upstream decodes the timestamp prefix and rejects future/too-old
// timestamps and non-small counters (9router live probes: counter
// 0-16 pass, >=100 fail with 403 FreeTierError).
//
// The store itself (bounded LRU capacity, no time expiry, eviction)
// lives in pkg/sessionstore, shared with the opencode-cli provider;
// this file keeps only the native-id check and minting.

// nativeSessionRe matches the CLI's session id shape exactly.
var nativeSessionRe = regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

// sessions returns the provider's session store, lazily creating it for
// providers not built through the constructor.
func (p *Provider) sessions() *sessionstore.Store[string] {
	p.mu.RLock()
	s := p.sess
	p.mu.RUnlock()
	if s != nil {
		return s
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sess == nil {
		p.sess = sessionstore.New[string]()
	}
	return p.sess
}

// upstreamSessionID resolves the stable upstream session for one
// conversation. It returns the session id to stamp and the store key
// it was resolved under ("" for a verbatim native downstream id, which
// is never evicted). The key is sessionstore.ConversationKey — a pure,
// model-free, timeless hash of the conversation identity (inbound id,
// else project+first-role+first-text) — shared verbatim with the cli
// provider, so both providers agree on what "same conversation"
// means and a model switch never re-keys. The store applies no TTL:
// the mapping is replaced only by capacity eviction or forgetSession.
func (p *Provider) upstreamSessionID(project, inboundSession, firstRole, firstText string) (sessionID, convKey string) {
	inboundSession = strings.TrimSpace(inboundSession)
	if inboundSession != "" && nativeSessionRe.MatchString(inboundSession) {
		return inboundSession, ""
	}
	convKey = sessionstore.ConversationKey(project, inboundSession, firstRole, firstText)
	return p.sessions().GetOrCreate(convKey, newSessionID), convKey
}

// forgetSession drops the cached session under convKey after an
// upstream 403 rejected the session id itself. A 429 never evicts:
// the session is kept so the next request after the quota resets
// reuses the same id. A no-op for verbatim native sessions (empty
// key).
func (p *Provider) forgetSession(convKey string) {
	if convKey == "" {
		return
	}
	p.sessions().Evict(convKey)
}

// resolveProject picks the x-opencode-project value for one request:
// the downstream caller's inbound header wins, then an operator
// configured provider header, then the literal "global" (the same
// fallback 9router sends). The provider process's own directory is
// deliberately never hashed into this: it is our cwd, not the
// caller's project.
func (p *Provider) resolveProject(inbound string) string {
	if v := strings.TrimSpace(inbound); v != "" {
		return v
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if v := strings.TrimSpace(headerValue(p.headers, "x-opencode-project")); v != "" {
		return v
	}
	return ProjectGlobal
}
