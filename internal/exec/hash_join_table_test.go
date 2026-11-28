package exec

import (
	"slices"
	"testing"
)

func TestJoinHashTable_DuplicatesNullsAndReuse(t *testing.T) {
	var ht joinHashTable

	collect := func(key []byte) []int {
		h := hashJoinKey(key)
		var out []int
		for idx := ht.first(h); idx >= 0; idx = ht.next[idx] {
			i := int(idx)
			if ht.matches(i, h, key) {
				out = append(out, i)
			}
		}
		return out
	}

	// Empty table probe returns nothing.
	ht.reset(0)
	ht.build()
	if got := collect([]byte("a")); len(got) != 0 {
		t.Fatalf("empty table probe = %v, want empty", got)
	}

	// Record duplicates, distinct keys, and NULL-keyed rows; verify insertion order.
	ht.reset(6)
	ht.record([]byte("k1"), true) // 0
	ht.record(nil, false)         // 1 (NULL)
	ht.record([]byte("k2"), true) // 2
	ht.record([]byte("k1"), true) // 3
	ht.record([]byte("k1"), true) // 4
	ht.record(nil, false)         // 5 (NULL)
	ht.build()

	if got := collect([]byte("k1")); !slices.Equal(got, []int{0, 3, 4}) {
		t.Fatalf("probe k1 = %v, want [0 3 4]", got)
	}
	if got := collect([]byte("k2")); !slices.Equal(got, []int{2}) {
		t.Fatalf("probe k2 = %v, want [2]", got)
	}
	if got := collect([]byte("missing")); len(got) != 0 {
		t.Fatalf("probe missing = %v, want empty", got)
	}

	// Reuse the same table across reset + rebuild without stale entries.
	ht.reset(2)
	ht.record([]byte("k3"), true) // 0
	ht.build()
	if got := collect([]byte("k1")); len(got) != 0 {
		t.Fatalf("stale k1 survived reset: %v", got)
	}
	if got := collect([]byte("k3")); !slices.Equal(got, []int{0}) {
		t.Fatalf("probe k3 after reuse = %v, want [0]", got)
	}
}
