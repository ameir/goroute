package trace

import (
	"strings"
	"sync/atomic"
	"testing"
)

func TestNextIDFormat(t *testing.T) {
	atomic.StoreUint64(&counter, 0)
	defer atomic.StoreUint64(&counter, 0)

	prev := ""
	for i := 0; i < 1000; i++ {
		id := NextID()
		if len(id) != 6 {
			t.Fatalf("NextID() = %q, len = %d, want 6", id, len(id))
		}
		for _, c := range id {
			if !strings.ContainsRune(Alphabet, c) {
				t.Fatalf("NextID() = %q contains non-base62 char %q", id, c)
			}
		}
		if id == prev {
			t.Fatalf("consecutive ids are not distinct: %q", id)
		}
		prev = id
	}
}

func TestNextIDMapping(t *testing.T) {
	atomic.StoreUint64(&counter, 0)
	defer atomic.StoreUint64(&counter, 0)

	cases := []struct {
		skip int
		want string
	}{
		{0, "000000"},
		{1, "000001"},
		{35, "00000z"},
		{61, "00000Z"},
		{62, "000010"},
	}
	next := 0
	for _, tc := range cases {
		for next < tc.skip {
			NextID()
			next++
		}
		got := NextID()
		next++
		if got != tc.want {
			t.Fatalf("id at counter %d = %q, want %q", tc.skip, got, tc.want)
		}
	}
}
