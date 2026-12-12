// Package sessionstore is the shared bounded LRU session store used by
// both OpenCode providers (the hosted direct provider in
// pkg/providers/opencode and the local-service provider in
// pkg/providers/opencodecli).
//
// The store is deliberately conversation-key-agnostic: it maps an
// arbitrary string key to a caller-supplied value V. Callers decide the
// key scheme (see ConversationKey) and the value; the store only owns
// bounded size (LRU capacity eviction), optional idle-TTL expiry, and
// concurrency safety.
//
// Lifetime policy: there is NO time-based expiry by default. An entry
// lives until it is evicted by the LRU capacity bound or explicitly by
// a caller (Evict) — a conversation keeps its session id indefinitely,
// across idle gaps. Idle-TTL expiry remains available as an explicit
// opt-in through NewWithLimits (ttl > 0) for any future caller that
// wants time-based lifetimes; neither OpenCode provider uses it.
//
// Values are dropped — by capacity (or opt-in TTL expiry), or by an
// explicit Evict — through the optional onEvict callback, invoked after
// the store lock is released so callbacks may do slow work (e.g. the
// cli provider's best-effort DELETE of a service session) without
// blocking other store users. Overwriting an existing key with Set does
// NOT fire onEvict for the replaced value: Set returns it so the caller
// decides whether the replaced session needs cleanup (updating the same
// session in place must not delete it).
package sessionstore

import (
	"container/list"
	"sync"
	"time"
)

// DefaultMaxEntries is the bounded LRU capacity both OpenCode
// providers use (memory safety only — capacity eviction, never time
// expiry).
const DefaultMaxEntries = 4096

// Store is a bounded LRU of key -> V. By default entries never expire
// by time (see NewWithLimits for the opt-in TTL). Safe for concurrent
// use. The zero value is not usable; construct with New or
// NewWithLimits.
type Store[V any] struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	onEvict    func(key string, value V)
	ll         *list.List // front = most recently used
	items      map[string]*list.Element
}

type entry[V any] struct {
	key      string
	value    V
	lastUsed time.Time
}

// New returns a store with the shared defaults: DefaultMaxEntries
// capacity and NO idle-TTL expiry (entries live until capacity or
// explicit eviction), and no eviction callback.
func New[V any]() *Store[V] {
	return NewWithLimits[V](DefaultMaxEntries, 0, nil)
}

// NewWithLimits returns a store with the given bounds. maxEntries <= 0
// selects DefaultMaxEntries. ttl <= 0 means no time-based expiry at
// all (the mode both OpenCode providers use); ttl > 0 opts into idle
// expiry for callers that want it. onEvict may be nil.
func NewWithLimits[V any](maxEntries int, ttl time.Duration, onEvict func(key string, value V)) *Store[V] {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	return &Store[V]{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        time.Now,
		onEvict:    onEvict,
		ll:         list.New(),
		items:      make(map[string]*list.Element),
	}
}

func (s *Store[V]) effectiveMax() int {
	if s.maxEntries <= 0 {
		return DefaultMaxEntries
	}
	return s.maxEntries
}

// Get returns the value stored under key, refreshing its idle timer and
// LRU recency. An idle-expired entry is dropped (firing onEvict) and
// reported as a miss.
func (s *Store[V]) Get(key string) (V, bool) {
	s.mu.Lock()
	now := s.now()
	var evicted []entry[V]
	var zero V
	if el, ok := s.items[key]; ok {
		e := el.Value.(*entry[V])
		if s.ttl <= 0 || now.Sub(e.lastUsed) < s.ttl {
			e.lastUsed = now
			s.ll.MoveToFront(el)
			v := e.value
			s.mu.Unlock()
			return v, true
		}
		evicted = append(evicted, *s.removeElementLocked(el))
	}
	s.mu.Unlock()
	s.fireEvicted(evicted)
	return zero, false
}

// Set stores value under key as the most-recently-used entry, pruning
// idle-expired and over-bound entries from the LRU tail. It returns the
// replaced value, if any; onEvict is not fired for a replaced value
// (the caller owns that decision — see the package comment).
func (s *Store[V]) Set(key string, value V) (prev V, replaced bool) {
	s.mu.Lock()
	now := s.now()
	if el, ok := s.items[key]; ok {
		e := el.Value.(*entry[V])
		prev, replaced = e.value, true
		e.value = value
		e.lastUsed = now
		s.ll.MoveToFront(el)
	} else {
		el := s.ll.PushFront(&entry[V]{key: key, value: value, lastUsed: now})
		s.items[key] = el
	}
	evicted := s.pruneLocked(now)
	s.mu.Unlock()
	s.fireEvicted(evicted)
	return prev, replaced
}

// GetOrCreate returns the value stored under key (refreshing it), or
// creates, stores and returns create() when the key is absent or
// idle-expired. create runs while the store lock is held so concurrent
// creators for one key converge on a single value: it must be cheap and
// must not call back into the store.
func (s *Store[V]) GetOrCreate(key string, create func() V) V {
	s.mu.Lock()
	now := s.now()
	var evicted []entry[V]
	if el, ok := s.items[key]; ok {
		e := el.Value.(*entry[V])
		if s.ttl <= 0 || now.Sub(e.lastUsed) < s.ttl {
			e.lastUsed = now
			s.ll.MoveToFront(el)
			v := e.value
			s.mu.Unlock()
			return v
		}
		evicted = append(evicted, *s.removeElementLocked(el))
	}
	v := create()
	el := s.ll.PushFront(&entry[V]{key: key, value: v, lastUsed: now})
	s.items[key] = el
	evicted = append(evicted, s.pruneLocked(now)...)
	s.mu.Unlock()
	s.fireEvicted(evicted)
	return v
}

// Evict drops the entry stored under key, if any, firing onEvict for
// it. It reports whether an entry was present.
func (s *Store[V]) Evict(key string) bool {
	s.mu.Lock()
	var evicted []entry[V]
	if el, ok := s.items[key]; ok {
		evicted = append(evicted, *s.removeElementLocked(el))
	}
	s.mu.Unlock()
	s.fireEvicted(evicted)
	return len(evicted) > 0
}

// Len returns the number of stored entries.
func (s *Store[V]) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

func (s *Store[V]) removeElementLocked(el *list.Element) *entry[V] {
	e := el.Value.(*entry[V])
	delete(s.items, e.key)
	s.ll.Remove(el)
	return e
}

// pruneLocked drops idle-expired entries (from the LRU tail, where the
// stalest entries live) and enforces the max-entries bound the same
// way. It returns the dropped entries in drop order.
func (s *Store[V]) pruneLocked(now time.Time) []entry[V] {
	var dropped []entry[V]
	for el := s.ll.Back(); el != nil; {
		e := el.Value.(*entry[V])
		if s.ttl > 0 && now.Sub(e.lastUsed) >= s.ttl {
			prev := el.Prev()
			dropped = append(dropped, *s.removeElementLocked(el))
			el = prev
			continue
		}
		break
	}
	for len(s.items) > s.effectiveMax() {
		back := s.ll.Back()
		if back == nil {
			break
		}
		dropped = append(dropped, *s.removeElementLocked(back))
	}
	return dropped
}

// fireEvicted invokes onEvict for each dropped entry. Callers invoke it
// after releasing s.mu.
func (s *Store[V]) fireEvicted(evicted []entry[V]) {
	if s.onEvict == nil {
		return
	}
	for _, e := range evicted {
		s.onEvict(e.key, e.value)
	}
}
