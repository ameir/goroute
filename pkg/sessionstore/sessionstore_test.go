package sessionstore

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// countingFactory mints unique values v1, v2, ... so tests can tell a
// reused value from a re-minted one.
func countingFactory(counter *int) func() string {
	return func() string {
		*counter++
		return fmt.Sprintf("v%d", *counter)
	}
}

// No-expiry mode (the providers' mode): advancing the clock by a
// century drops nothing and fires no callback — entries live until
// capacity eviction or an explicit Evict, never by time.
func TestStoreNoExpiryByTime(t *testing.T) {
	var evicted []string
	s := NewWithLimits[string](3, 0, func(key, value string) {
		evicted = append(evicted, key+"="+value)
	})
	cur := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return cur }
	n := 0
	mint := countingFactory(&n)

	a1 := s.GetOrCreate("a", mint)
	cur = cur.Add(100 * 365 * 24 * time.Hour)
	if got := s.GetOrCreate("a", mint); got != a1 {
		t.Error("no-expiry store must never drop an entry by time")
	}
	if got, ok := s.Get("a"); !ok || got != a1 {
		t.Errorf("Get after a century = %q,%v, want the retained %q", got, ok, a1)
	}
	if len(evicted) != 0 {
		t.Errorf("time passing must not fire onEvict in no-expiry mode, got %v", evicted)
	}
}

// LRU capacity bound and ordering (no time expiry involved).
func TestStoreLRUCapacity(t *testing.T) {
	cur := time.Unix(1_700_000_000, 0)
	// LRU bound: a accessed most-recently survives; b is the LRU victim.
	s2 := New[string]()
	s2.maxEntries = 3
	s2.ttl = 0 // no idle expiry
	s2.now = func() time.Time { return cur }
	n2 := 0
	mint2 := countingFactory(&n2)
	bOld := s2.GetOrCreate("b", mint2)
	s2.GetOrCreate("c", mint2)
	aOld := s2.GetOrCreate("a", mint2)
	s2.GetOrCreate("a", mint2) // touch a -> most recent
	s2.GetOrCreate("d", mint2) // exceeds bound -> evicts b (LRU)
	if s2.Len() > 3 {
		t.Errorf("store len = %d, want <= maxEntries 3", s2.Len())
	}
	if got := s2.GetOrCreate("a", mint2); got != aOld {
		t.Error("recently-used value must survive LRU eviction")
	}
	if got := s2.GetOrCreate("b", mint2); got == bOld {
		t.Error("LRU-evicted value must be re-created on next use")
	}
}

func TestStoreConcurrentSameKey(t *testing.T) {
	s := New[string]()
	var mu sync.Mutex
	calls := 0
	mint := func() string {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return "one"
	}
	var wg sync.WaitGroup
	results := make([]string, 32)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = s.GetOrCreate("same-conversation", mint)
		}(i)
	}
	wg.Wait()
	for i, id := range results {
		if id != results[0] {
			t.Errorf("goroutine %d got %q, want the one stable %q", i, id, results[0])
		}
	}
	if calls != 1 {
		t.Errorf("factory ran %d times under contention, want exactly 1", calls)
	}
}

func TestStoreConcurrentMixedKeys(t *testing.T) {
	s := NewWithLimits[string](8, 0, nil)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := fmt.Sprintf("k%d", (g+i)%13)
				s.GetOrCreate(key, func() string { return key + "-v" })
				s.Set(key, key+"-v")
				if _, ok := s.Get(key); ok {
					s.Evict(key)
				}
			}
		}(g)
	}
	wg.Wait()
	if s.Len() > 8 {
		t.Errorf("store len = %d, want <= maxEntries 8", s.Len())
	}
}

func TestStoreEvictAndCallback(t *testing.T) {
	var evicted []string
	s := NewWithLimits[string](10, time.Hour, func(key, value string) {
		evicted = append(evicted, key+"="+value)
	})
	s.Set("a", "va")
	s.Set("b", "vb")

	if !s.Evict("a") {
		t.Fatal("Evict of a present key must report true")
	}
	if _, ok := s.Get("a"); ok {
		t.Error("evicted key must miss")
	}
	if s.Evict("a") {
		t.Error("second Evict of a dropped key must report false")
	}
	if len(evicted) != 1 || evicted[0] != "a=va" {
		t.Errorf("onEvict = %v, want exactly [a=va]", evicted)
	}
}

// The opt-in TTL capability (ttl > 0) still works for any future
// time-based caller; neither OpenCode provider uses it.
func TestStoreTTLExpiryFiresCallback(t *testing.T) {
	var evicted []string
	s := NewWithLimits[string](10, time.Hour, func(key, value string) {
		evicted = append(evicted, key+"="+value)
	})
	cur := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return cur }
	s.Set("a", "va")

	cur = cur.Add(time.Hour) // exactly at TTL: idle >= ttl is expired
	if _, ok := s.Get("a"); ok {
		t.Fatal("entry idle at/past TTL must miss")
	}
	if len(evicted) != 1 || evicted[0] != "a=va" {
		t.Errorf("expiry onEvict = %v, want [a=va]", evicted)
	}
	if s.Len() != 0 {
		t.Errorf("expired entry must be dropped, len = %d", s.Len())
	}
}

func TestStoreLRUPruneFiresCallback(t *testing.T) {
	var evicted []string
	s := NewWithLimits[string](2, 0, func(key, value string) {
		evicted = append(evicted, key+"="+value)
	})
	s.Set("a", "va")
	s.Set("b", "vb")
	s.Set("a", "va2") // touch a -> MRU; replaces in place, no callback for vb...
	if len(evicted) != 0 {
		t.Fatalf("Set/replace must not fire onEvict for the replaced value, got %v", evicted)
	}
	s.Set("c", "vc") // over bound -> LRU victim is b
	if len(evicted) != 1 || evicted[0] != "b=vb" {
		t.Errorf("LRU prune onEvict = %v, want [b=vb]", evicted)
	}
	if got, ok := s.Get("a"); !ok || got != "va2" {
		t.Errorf("a = %q,%v, want the replaced value va2", got, ok)
	}
}

func TestStoreSetReturnsReplaced(t *testing.T) {
	s := New[string]()
	if prev, replaced := s.Set("k", "v1"); replaced || prev != "" {
		t.Errorf("first Set replaced = %v prev %q, want false/\"\"", replaced, prev)
	}
	if prev, replaced := s.Set("k", "v2"); !replaced || prev != "v1" {
		t.Errorf("second Set replaced = %v prev %q, want true/v1", replaced, prev)
	}
}

func TestStoreDefaults(t *testing.T) {
	s := New[string]()
	if s.maxEntries != DefaultMaxEntries || s.ttl != 0 {
		t.Errorf("defaults = %d entries, ttl %s; want %d entries, no expiry (ttl 0)", s.maxEntries, s.ttl, DefaultMaxEntries)
	}
}

func TestConversationKeyScheme(t *testing.T) {
	// Inbound identity wins over the hash fallback and ignores
	// project/first-message (and there is no model input at all).
	k1 := ConversationKey("p1", "conv-A", "user", "one")
	k2 := ConversationKey("p2", "conv-A", "user", "two")
	if k1 != k2 {
		t.Error("same inbound identity must key one conversation regardless of project/first message")
	}
	if k1 == ConversationKey("p1", "conv-B", "user", "one") {
		t.Error("different inbound identities must key different conversations")
	}
	// Inbound is trimmed (only) before hashing.
	if ConversationKey("p1", "  conv-A\t", "user", "one") != k1 {
		t.Error("inbound identity must be TrimSpace-normalized")
	}

	// Fallback: every remaining part matters, exactly as given
	// (case-sensitive, no trimming of project/role/text).
	base := ConversationKey("p1", "", "user", "one")
	for name, got := range map[string]string{
		"project":   ConversationKey("p2", "", "user", "one"),
		"projectWs": ConversationKey("p1 ", "", "user", "one"),
		"firstRole": ConversationKey("p1", "", "assistant", "one"),
		"firstText": ConversationKey("p1", "", "user", "two"),
		"firstCase": ConversationKey("p1", "", "user", "One"),
		"firstWs":   ConversationKey("p1", "", "user", "one "),
	} {
		if got == base {
			t.Errorf("fallback key must change with %s", name)
		}
	}
	// Blank/whitespace inbound falls through to the fallback.
	if ConversationKey("p1", "   ", "user", "one") != base {
		t.Error("whitespace inbound must use the fallback key")
	}
	// Empty first message is deterministic and still project/role-scoped.
	if ConversationKey("p1", "", "user", "") == ConversationKey("p2", "", "user", "") {
		t.Error("empty-first-message keys must still differ by project")
	}
	if ConversationKey("p1", "", "user", "") == ConversationKey("p1", "", "assistant", "") {
		t.Error("empty-first-message keys must still differ by role")
	}
	// Exact part lists.
	if k1 != HashKey("inbound", "conv-A") {
		t.Error("inbound key must equal HashKey(\"inbound\", id)")
	}
	if base != HashKey("conv", "p1", "user", "one") {
		t.Error("fallback key must equal HashKey(\"conv\", project, role, text)")
	}
}

// The key is a pure function of its inputs: separately constructed
// equal inputs (fresh strings, fresh stores — the across-restart /
// across-process equivalent) always derive the identical key.
func TestConversationKeyConsistentAcrossInstances(t *testing.T) {
	mk := func() string {
		project := string([]byte("proj-x"))
		first := stringsJoin("same", " ", "conversation")
		return ConversationKey(project, "", "user", first)
	}
	want := mk()
	for i := 0; i < 5; i++ {
		if got := mk(); got != want {
			t.Fatalf("iteration %d: key %q != %q for identical inputs", i, got, want)
		}
		// Fresh store instances agree on the same derived key too.
		s := New[string]()
		s.Set(want, "v")
		if got, ok := s.Get(mk()); !ok || got != "v" {
			t.Fatalf("fresh store lookup by recomputed key = %q,%v, want v,true", got, ok)
		}
	}
	if HashKey("a", "b") != HashKey(string([]byte("a")), string([]byte("b"))) {
		t.Error("HashKey must be a pure function of its parts")
	}
}

func stringsJoin(parts ...string) string {
	out := ""
	for _, p := range parts {
		out += p
	}
	return out
}

// Length-prefixed encoding: values containing separator-like bytes
// (NUL) or shifting part boundaries cannot collide.
func TestHashKeySeparatorCannotCollide(t *testing.T) {
	pairs := [][2][]string{
		{{"a\x00b", "c"}, {"a", "b\x00c"}},
		{{"ab", "c"}, {"a", "bc"}},
		{{"conv", "p\x00", "user", "x"}, {"conv", "p", "\x00user", "x"}},
		{{"", "a"}, {"\x00", ""}},
	}
	for _, tc := range pairs {
		if HashKey(tc[0]...) == HashKey(tc[1]...) {
			t.Errorf("HashKey(%q) collided with HashKey(%q)", tc[0], tc[1])
		}
	}
	// Conversation-level spoof attempts across the project/first-text
	// boundary and across the inbound/fallback branch tag.
	if ConversationKey("a\x00b", "", "user", "c") == ConversationKey("a", "", "user", "b\x00c") {
		t.Error("fallback keys collided across a NUL-shifted project/text boundary")
	}
	if ConversationKey("", "conv", "user", "one") == ConversationKey("conv", "", "user", "one") {
		t.Error("inbound key collided with a fallback key")
	}
}
