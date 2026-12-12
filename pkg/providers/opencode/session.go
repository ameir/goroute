package opencode

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"sync"
	"time"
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
//     x-session-id / x-conversation-id ...) keys the store directly.
//   - Otherwise the key is a hash of (project, model, first-message
//     role+text). Only the first message is turn-invariant: later
//     turns append after it, so hashing deeper history would mint a
//     new session per turn.
//
// Ids are minted by newSessionID (real current time, small counter):
// upstream decodes the timestamp prefix and rejects future/too-old
// timestamps and non-small counters (9router live probes: counter
// 0-16 pass, >=100 fail with 403 FreeTierError).
const (
	defaultSessionMaxEntries = 4096
	defaultSessionIdleTTL    = time.Hour
)

// nativeSessionRe matches the CLI's session id shape exactly.
var nativeSessionRe = regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

type sessionEntry struct {
	key      string
	id       string
	lastUsed time.Time
}

// sessionStore is a bounded LRU of conversation key -> upstream session
// id with an idle TTL. Safe for concurrent use.
type sessionStore struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	ll         *list.List // front = most recently used
	items      map[string]*list.Element
}

func newSessionStore() *sessionStore {
	return &sessionStore{
		maxEntries: defaultSessionMaxEntries,
		ttl:        defaultSessionIdleTTL,
		now:        time.Now,
		ll:         list.New(),
		items:      make(map[string]*list.Element),
	}
}

func (s *sessionStore) getOrCreate(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if el, ok := s.items[key]; ok {
		e := el.Value.(*sessionEntry)
		if s.ttl <= 0 || now.Sub(e.lastUsed) < s.ttl {
			e.lastUsed = now
			s.ll.MoveToFront(el)
			return e.id
		}
		s.removeElementLocked(el)
	}
	id := newSessionID()
	el := s.ll.PushFront(&sessionEntry{key: key, id: id, lastUsed: now})
	s.items[key] = el
	s.pruneLocked(now)
	return id
}

// evict drops the session cached under key (a spent/flagged id after an
// upstream 429/403), so the next request for the conversation mints a
// fresh one.
func (s *sessionStore) evict(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		s.removeElementLocked(el)
	}
}

func (s *sessionStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

func (s *sessionStore) removeElementLocked(el *list.Element) {
	e := el.Value.(*sessionEntry)
	delete(s.items, e.key)
	s.ll.Remove(el)
}

// pruneLocked drops idle-expired entries (from the LRU tail, where the
// stalest entries live) and enforces the max-entries bound the same way.
func (s *sessionStore) pruneLocked(now time.Time) {
	for el := s.ll.Back(); el != nil; {
		e := el.Value.(*sessionEntry)
		if s.ttl > 0 && now.Sub(e.lastUsed) >= s.ttl {
			prev := el.Prev()
			s.removeElementLocked(el)
			el = prev
			continue
		}
		break
	}
	max := s.maxEntries
	if max <= 0 {
		max = defaultSessionMaxEntries
	}
	for len(s.items) > max {
		back := s.ll.Back()
		if back == nil {
			break
		}
		s.removeElementLocked(back)
	}
}

func hashSessionKey(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sessions returns the provider's session store, lazily creating it for
// providers not built through the constructor.
func (p *Provider) sessions() *sessionStore {
	p.mu.RLock()
	s := p.sess
	p.mu.RUnlock()
	if s != nil {
		return s
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sess == nil {
		p.sess = newSessionStore()
	}
	return p.sess
}

// upstreamSessionID resolves the stable upstream session for one
// conversation. It returns the session id to stamp and the store key
// it was resolved under ("" for a verbatim native downstream id, which
// is never evicted).
func (p *Provider) upstreamSessionID(model, project, inboundSession, firstRole, firstText string) (sessionID, convKey string) {
	inboundSession = strings.TrimSpace(inboundSession)
	if inboundSession != "" && nativeSessionRe.MatchString(inboundSession) {
		return inboundSession, ""
	}
	if inboundSession != "" {
		convKey = hashSessionKey("inbound", inboundSession)
	} else {
		convKey = hashSessionKey("conv", project, model, firstRole, firstText)
	}
	return p.sessions().getOrCreate(convKey), convKey
}

// forgetSession drops the cached session under convKey after an
// upstream 429/403 rejection marked it spent. A no-op for verbatim
// native sessions (empty key).
func (p *Provider) forgetSession(convKey string) {
	if convKey == "" {
		return
	}
	p.sessions().evict(convKey)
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
