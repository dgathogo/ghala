package index

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

func buildVerifiedTree(t *testing.T, count, keySize int) (*Tree, []uint32) {
	t.Helper()
	nextID := uint32(10)
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}
	headID, _ := alloc()
	tree := NewTree(headID, alloc)

	pad := make([]byte, max(keySize, 16))
	for i := range pad {
		pad[i] = 'k'
	}
	for i := range count {
		k := fmt.Appendf(nil, "%08d-%s", i, pad[:max(0, keySize-9)])
		rid := page.NewRowID(page.ID(100+i/50), uint16(i%50))
		if err := tree.Insert(k, rid); err != nil {
			t.Fatalf("Insert(%d): %v", i, err)
		}
	}
	return tree, []uint32{headID}
}

func TestTree_Verify_ValidTreesAndVisitEntries(t *testing.T) {
	t.Run("single_leaf", func(t *testing.T) {
		tree, _ := buildVerifiedTree(t, 25, 16)
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify single_leaf: %v", err)
		}
		var visited int
		if err := tree.VisitEntries(func(_ []byte, _ page.RowID) error {
			visited++
			return nil
		}); err != nil {
			t.Fatalf("VisitEntries: %v", err)
		}
		if visited != 25 {
			t.Fatalf("visited = %d, want 25", visited)
		}
	})

	t.Run("multi_leaf_two_level", func(t *testing.T) {
		tree, _ := buildVerifiedTree(t, leafCapacity(t)*3, 16)
		if len(tree.parents) != 1 || tree.root != nil {
			t.Fatalf("expected 2-level tree, got parents=%d root=%v", len(tree.parents), tree.root != nil)
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify two_level: %v", err)
		}
	})

	t.Run("multi_level_reloaded", func(t *testing.T) {
		tree, head := buildVerifiedTree(t, 2000, 709)
		if len(tree.upperLevels) == 0 || tree.root == nil {
			t.Fatalf("expected >=4-level tree, got upperLevels=%d root=%v", len(tree.upperLevels), tree.root != nil)
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify in-memory multi-level: %v", err)
		}

		fio := iotest.NewFaultIO()
		if err := tree.Flush(func(pageID uint32, buf []byte) error {
			return fio.WritePage(page.ID(pageID), buf)
		}); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		reloaded, err := LoadTree(head[0], func(pageID uint32, buf []byte) error {
			return fio.ReadPage(page.ID(pageID), buf)
		}, tree.Allocator())
		if err != nil {
			t.Fatalf("LoadTree: %v", err)
		}
		if err := reloaded.Verify(); err != nil {
			t.Fatalf("Verify reloaded multi-level: %v", err)
		}
	})

	t.Run("visit_entries_propagates_error", func(t *testing.T) {
		tree, _ := buildVerifiedTree(t, 5, 16)
		sentinel := errors.New("stop scan")
		err := tree.VisitEntries(func(_ []byte, _ page.RowID) error {
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("VisitEntries err = %v, want %v", err, sentinel)
		}
	})
}

func TestTree_Verify_DetectsCorruption(t *testing.T) {
	t.Run("unsorted_leaf_keys", func(t *testing.T) {
		tree, _ := buildVerifiedTree(t, 5, 16)
		// Force an out-of-order entry at the end of leaf 0 bypassing sorted insertion.
		rawKey := []byte("00000000-0000000")
		payload := make([]byte, len(rawKey)+page.RowIDSize)
		copy(payload, rawKey)
		_ = page.NewRowID(1, 99).Encode(payload[len(rawKey):])
		if _, err := tree.pages[0].bp.sp.InsertAt(tree.pages[0].bp.Count(), payload); err != nil {
			t.Fatalf("InsertAt: %v", err)
		}
		if err := tree.Verify(); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("Verify err = %v, want ErrCorruptedIndex", err)
		}
	})

	t.Run("broken_leaf_linkage", func(t *testing.T) {
		tree, _ := buildVerifiedTree(t, leafCapacity(t)+10, 16)
		if len(tree.pages) < 2 {
			t.Fatal("expected >= 2 leaves")
		}
		tree.pages[0].bp.SetNextLeaf(99999)
		if err := tree.Verify(); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("Verify err = %v, want ErrCorruptedIndex", err)
		}
	})

	t.Run("corrupted_interior_separator", func(t *testing.T) {
		tree, _ := buildVerifiedTree(t, leafCapacity(t)+10, 16)
		if len(tree.parents) == 0 {
			t.Fatal("expected at least one parent")
		}
		parent := tree.parents[0].bp
		_, child, err := parent.GetInterior(0)
		if err != nil {
			t.Fatalf("GetInterior: %v", err)
		}
		// Separator greater than every possible key in the right leaf violates sep <= firstKey.
		if err := parent.DeleteInteriorAt(0); err != nil {
			t.Fatalf("DeleteInteriorAt: %v", err)
		}
		if _, err := parent.InsertInteriorAt(0, []byte("zzzzzzzzzzzzzzzz"), child); err != nil {
			t.Fatalf("InsertInteriorAt: %v", err)
		}
		if err := tree.Verify(); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("Verify err = %v, want ErrCorruptedIndex", err)
		}
	})

	t.Run("mismatched_cross_leaf_order", func(t *testing.T) {
		tree, _ := buildVerifiedTree(t, leafCapacity(t)+10, 16)
		if len(tree.pages) < 2 {
			t.Fatal("expected >= 2 leaves")
		}
		// Insert an artificially small key into leaf 1 so max(leaf0) > min(leaf1).
		if _, err := tree.pages[1].bp.InsertLeaf([]byte("00000000-0000000"), page.NewRowID(9, 1)); err != nil {
			t.Fatalf("InsertLeaf: %v", err)
		}
		if err := tree.Verify(); !errors.Is(err, ErrCorruptedIndex) {
			t.Fatalf("Verify err = %v, want ErrCorruptedIndex", err)
		}
	})
}
