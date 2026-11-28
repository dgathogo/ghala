package index

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func TestTree_ArbitraryHeightFourLevelsAndReload(t *testing.T) {
	nextID := uint32(10)
	tree := NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	nextID++

	// Use ~700-byte keys so leaves (~10 entries), parents (~11 entries), and the
	// first root (~11 entries) fill quickly and force a 4th level (upperLevels).
	const totalKeys = 2000
	pad := make([]byte, 700)
	for i := range pad {
		pad[i] = 'a'
	}
	makeKey := func(i int) []byte {
		return []byte(fmt.Sprintf("%08d-%s", i, pad))
	}

	for i := range totalKeys {
		if err := tree.Insert(makeKey(i), page.NewRowID(page.ID(i/100), uint16(i%100))); err != nil {
			t.Fatalf("Insert(%d): %v", i, err)
		}
	}
	if len(tree.upperLevels) == 0 {
		t.Fatalf(
			"expected 4-level tree (upperLevels non-empty), got parents=%d root=%v",
			len(tree.parents),
			tree.root != nil,
		)
	}

	// Verify point lookups across the entire keyspace.
	for _, probe := range []int{0, 1, 500, 1234, 1998, 1999} {
		got, err := tree.LookupAll(makeKey(probe))
		if err != nil {
			t.Fatalf("LookupAll(%d): %v", probe, err)
		}
		want := page.NewRowID(page.ID(probe/100), uint16(probe%100))
		if len(got) != 1 || got[0] != want {
			t.Fatalf("LookupAll(%d) = %v, want [%v]", probe, got, want)
		}
	}

	// Flush and reload via LoadTree, then re-verify structure and lookups.
	store := make(map[uint32][]byte)
	if err := tree.Flush(func(id uint32, buf []byte) error {
		cp := make([]byte, len(buf))
		copy(cp, buf)
		store[id] = cp
		return nil
	}); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	loaded, err := LoadTree(tree.HeadID(), func(id uint32, buf []byte) error {
		raw, ok := store[id]
		if !ok {
			return fmt.Errorf("missing page %d", id)
		}
		copy(buf, raw)
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("LoadTree: %v", err)
	}
	if len(loaded.upperLevels) != len(tree.upperLevels) {
		t.Fatalf("loaded upperLevels = %d, want %d", len(loaded.upperLevels), len(tree.upperLevels))
	}
	for _, probe := range []int{0, 500, 1234, 1999} {
		got, err := loaded.LookupAll(makeKey(probe))
		if err != nil {
			t.Fatalf("loaded.LookupAll(%d): %v", probe, err)
		}
		want := page.NewRowID(page.ID(probe/100), uint16(probe%100))
		if len(got) != 1 || got[0] != want {
			t.Fatalf("loaded.LookupAll(%d) = %v, want [%v]", probe, got, want)
		}
	}
}

func TestTree_SplitAtomicOnAllocatorError(t *testing.T) {
	// Allow only 1 allocation (the right leaf) and fail the 2nd allocation
	// (the first interior parent page) so addLeafSeparator errors and splitPage
	// must roll back cleanly without desyncing t.pages and t.parents.
	allocs := 0
	tree := NewTree(1, func() (uint32, error) {
		allocs++
		if allocs >= 2 {
			return 0, errors.New("injected alloc failure")
		}
		return uint32(10 + allocs), nil
	})

	pad := make([]byte, 200)
	var splitErr error
	inserted := 0
	for i := range 100 {
		key := []byte(fmt.Sprintf("%08d-%s", i, pad))
		if err := tree.Insert(key, page.NewRowID(1, uint16(i))); err != nil {
			splitErr = err
			break
		}
		inserted++
	}
	if splitErr == nil {
		t.Fatal("expected split to fail on injected allocator error")
	}
	if len(tree.pages) != 1 {
		t.Fatalf("after failed split, len(pages) = %d, want 1 (rolled back)", len(tree.pages))
	}
	if tree.Count() != inserted {
		t.Fatalf("after failed split, Count() = %d, want %d", tree.Count(), inserted)
	}
}
