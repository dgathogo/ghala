package index

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func TestBTreePage_Constants(t *testing.T) {
	if page.PageTypeBTreeLeaf != 2 {
		t.Fatalf("expected PageTypeBTreeLeaf to be 2, got %d", page.PageTypeBTreeLeaf)
	}
	if page.PageTypeBTreeInterior != 3 {
		t.Fatalf("expected PageTypeBTreeInterior to be 3, got %d", page.PageTypeBTreeInterior)
	}
}

func TestBTreePage_LeafInsertLookup(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)

	// Insert (key, rowID) pairs in unsorted order; page must sort by key
	_, _ = bp.InsertLeaf([]byte("banana"), page.NewRowID(1, 0))
	_, _ = bp.InsertLeaf([]byte("apple"), page.NewRowID(2, 1))
	_, _ = bp.InsertLeaf([]byte("cherry"), page.NewRowID(3, 2))

	if bp.Count() != 3 {
		t.Errorf("count = %d, expected 3", bp.Count())
	}

	// Lookup by key
	rowID, ok, err := bp.LookupLeaf([]byte("apple"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !ok {
		t.Error("apple should be found")
	}
	if rowID != page.NewRowID(2, 1) {
		t.Errorf("apple rowID = %v, expected %v", rowID, page.NewRowID(2, 1))
	}

	// Missing key
	_, ok, err = bp.LookupLeaf([]byte("durian"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if ok {
		t.Error("durian should not be found")
	}
}

func TestBTreePage_LeafSortedOrder(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)

	_, _ = bp.InsertLeaf([]byte("zebra"), page.NewRowID(1, 0))
	_, _ = bp.InsertLeaf([]byte("apple"), page.NewRowID(2, 0))
	_, _ = bp.InsertLeaf([]byte("mango"), page.NewRowID(3, 0))
	_, _ = bp.InsertLeaf([]byte("banana"), page.NewRowID(4, 0))

	// Entries must be sorted by key
	expectedKeys := []string{"apple", "banana", "mango", "zebra"}
	for i, expKey := range expectedKeys {
		key, _, err := bp.GetLeaf(uint16(i))
		if err != nil {
			t.Fatalf("GetLeaf(%d) failed: %v", i, err)
		}
		if string(key) != expKey {
			t.Errorf("entry %d key = %q, expected %q", i, key, expKey)
		}
	}
}

func TestBTreePage_LeafNextPrevPointers(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)

	// Initial pointers are 0
	if bp.NextLeaf() != 0 || bp.PrevLeaf() != 0 {
		t.Error("initial leaf pointers should be 0")
	}

	bp.SetNextLeaf(42)
	bp.SetPrevLeaf(21)

	if bp.NextLeaf() != 42 {
		t.Errorf("NextLeaf = %d, expected 42", bp.NextLeaf())
	}
	if bp.PrevLeaf() != 21 {
		t.Errorf("PrevLeaf = %d, expected 21", bp.PrevLeaf())
	}
}

func TestBTreePage_InteriorInsertLookup(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeInterior)

	_, _ = bp.InsertInterior([]byte("key1"), 100)
	_, _ = bp.InsertInterior([]byte("key2"), 200)
	_, _ = bp.InsertInterior([]byte("key0"), 50)

	if bp.Count() != 3 {
		t.Errorf("count = %d, expected 3", bp.Count())
	}

	childID, ok, err := bp.LookupInterior([]byte("key2"))
	if err != nil {
		t.Fatalf("LookupInterior failed: %v", err)
	}
	if !ok {
		t.Error("key2 should be found")
	}
	if childID != 200 {
		t.Errorf("key2 child = %d, expected 200", childID)
	}

	// Missing key
	_, ok, err = bp.LookupInterior([]byte("nope"))
	if err != nil {
		t.Fatalf("LookupInterior failed: %v", err)
	}
	if ok {
		t.Error("nope should not be found")
	}
}

func TestBTreePage_GetEntry(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)
	_, _ = bp.InsertLeaf([]byte("alpha"), page.NewRowID(7, 3))

	key, rowID, err := bp.GetLeaf(0)
	if err != nil {
		t.Fatalf("GetLeaf failed: %v", err)
	}
	if string(key) != "alpha" {
		t.Errorf("key = %q, expected alpha", key)
	}
	if rowID != page.NewRowID(7, 3) {
		t.Errorf("rowID = %v, expected %v", rowID, page.NewRowID(7, 3))
	}

	// Out of range
	if _, _, err := bp.GetLeaf(5); !errors.Is(err, page.ErrInvalidSlotIndex) {
		t.Errorf("expected ErrInvalidSlotIndex, got %v", err)
	}
}

func TestBTreePage_EmptyLookup(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)

	_, ok, err := bp.LookupLeaf([]byte("anything"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if ok {
		t.Error("empty page should not find anything")
	}
}

func TestBTreePage_ErrorHandling(t *testing.T) {
	// Interior page cannot perform leaf operations and vice versa
	leaf := NewBTreePage(page.PageTypeBTreeLeaf)
	if _, _, err := leaf.LookupInterior([]byte("x")); !errors.Is(err, ErrWrongNodeType) {
		t.Errorf("expected ErrWrongNodeType on leaf LookupInterior, got %v", err)
	}

	interior := NewBTreePage(page.PageTypeBTreeInterior)
	if _, _, err := interior.LookupLeaf([]byte("x")); !errors.Is(err, ErrWrongNodeType) {
		t.Errorf("expected ErrWrongNodeType on interior LookupLeaf, got %v", err)
	}

	// Invalid page type
	bad := NewBTreePage(page.PageTypeHeap)
	if bad != nil {
		t.Error("expected nil for invalid page type")
	}
}

func TestBTreePage_EncodeDecodeRoundTrip(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)
	_, _ = bp.InsertLeaf([]byte("one"), page.NewRowID(1, 0))
	_, _ = bp.InsertLeaf([]byte("two"), page.NewRowID(2, 0))
	bp.SetNextLeaf(99)

	buf := make([]byte, page.PageSize)
	if err := bp.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	decoded := NewBTreePage(page.PageTypeBTreeLeaf)
	if err := decoded.Decode(buf); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if decoded.Count() != 2 {
		t.Errorf("decoded count = %d, expected 2", decoded.Count())
	}
	if decoded.NextLeaf() != 99 {
		t.Errorf("decoded NextLeaf = %d, expected 99", decoded.NextLeaf())
	}

	key, rowID, err := decoded.GetLeaf(0)
	if err != nil {
		t.Fatalf("GetLeaf failed: %v", err)
	}
	if string(key) != "one" || rowID != page.NewRowID(1, 0) {
		t.Errorf("decoded entry mismatch: %q %v", key, rowID)
	}
}

func TestBTreePage_InsertDistinctKeys(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)

	// Insert 100 distinct keys in reverse order to exercise shifting
	for i := 99; i >= 0; i-- {
		key := fmt.Appendf(nil, "key-%04d-test-payload", i)
		_, err := bp.InsertLeaf(key, page.NewRowID(page.ID(i), 0))
		if err != nil {
			t.Fatalf("InsertLeaf %d failed: %v", i, err)
		}
	}

	if bp.Count() != 100 {
		t.Fatalf("expected count 100, got %d", bp.Count())
	}

	// Verify entries are in strictly sorted ascending order
	for i := range 100 {
		expectedKey := fmt.Sprintf("key-%04d-test-payload", i)
		key, rowID, err := bp.GetLeaf(uint16(i))
		if err != nil {
			t.Fatalf("GetLeaf(%d) failed: %v", i, err)
		}
		if string(key) != expectedKey {
			t.Errorf("entry %d key = %q, expected %q", i, key, expectedKey)
		}
		if rowID != page.NewRowID(page.ID(i), 0) {
			t.Errorf("entry %d rowID = %v, expected %v", i, rowID, page.NewRowID(page.ID(i), 0))
		}
	}
}

func TestBTreePage_DeleteLeaf(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)

	keys := []string{"apple", "banana", "cherry", "date", "elderberry"}
	for i, k := range keys {
		_, err := bp.InsertLeaf([]byte(k), page.NewRowID(page.ID(i+1), 0))
		if err != nil {
			t.Fatalf("InsertLeaf(%s) failed: %v", k, err)
		}
	}

	// Delete a middle key ("cherry")
	if err := bp.DeleteLeaf([]byte("cherry")); err != nil {
		t.Fatalf("DeleteLeaf(cherry) failed: %v", err)
	}
	if bp.Count() != 4 {
		t.Fatalf("expected count 4 after delete, got %d", bp.Count())
	}

	// Lookup for deleted key must return false
	_, found, err := bp.LookupLeaf([]byte("cherry"))
	if err != nil {
		t.Fatalf("LookupLeaf(cherry) failed: %v", err)
	}
	if found {
		t.Error("cherry should not be found after delete")
	}

	// Remaining keys must be sorted and present
	expected := []string{"apple", "banana", "date", "elderberry"}
	for i, exp := range expected {
		key, _, err := bp.GetLeaf(uint16(i))
		if err != nil {
			t.Fatalf("GetLeaf(%d) failed: %v", i, err)
		}
		if string(key) != exp {
			t.Errorf("slot %d: expected %q, got %q", i, exp, key)
		}
	}

	// Delete non-existent key is a no-op
	if err := bp.DeleteLeaf([]byte("non-existent")); err != nil {
		t.Fatalf("DeleteLeaf non-existent failed: %v", err)
	}
	if bp.Count() != 4 {
		t.Errorf("count should remain 4, got %d", bp.Count())
	}

	// Delete first key ("apple")
	if err := bp.DeleteLeaf([]byte("apple")); err != nil {
		t.Fatalf("DeleteLeaf(apple) failed: %v", err)
	}
	if bp.Count() != 3 {
		t.Errorf("expected count 3, got %d", bp.Count())
	}
	key0, _, _ := bp.GetLeaf(0)
	if string(key0) != "banana" {
		t.Errorf("first key = %q, expected banana", key0)
	}

	// Delete last key ("elderberry")
	if err := bp.DeleteLeaf([]byte("elderberry")); err != nil {
		t.Fatalf("DeleteLeaf(elderberry) failed: %v", err)
	}
	if bp.Count() != 2 {
		t.Errorf("expected count 2, got %d", bp.Count())
	}
}

func TestBTreePage_SplitLeaf(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeLeaf)
	for i := range 10 {
		key := fmt.Sprintf("key-%02d", i)
		_, err := bp.InsertLeaf([]byte(key), page.NewRowID(page.ID(i+1), 0))
		if err != nil {
			t.Fatalf("InsertLeaf failed: %v", err)
		}
	}
	bp.SetNextLeaf(99)

	right := NewBTreePage(page.PageTypeBTreeLeaf)
	splitKey, err := bp.Split(right)
	if err != nil {
		t.Fatalf("Split failed: %v", err)
	}

	// Mid is 5, so bp has 5 entries (0-4), right has 5 entries (5-9)
	if bp.Count() != 5 {
		t.Errorf("left count = %d, expected 5", bp.Count())
	}
	if right.Count() != 5 {
		t.Errorf("right count = %d, expected 5", right.Count())
	}
	if string(splitKey) != "key-05" {
		t.Errorf("splitKey = %q, expected 'key-05'", splitKey)
	}

	// Verify all keys in left
	for i := range 5 {
		k, _, _ := bp.GetLeaf(uint16(i))
		exp := fmt.Sprintf("key-%02d", i)
		if string(k) != exp {
			t.Errorf("left[%d] = %q, expected %q", i, k, exp)
		}
	}

	// Verify all keys in right
	for i := range 5 {
		k, _, _ := right.GetLeaf(uint16(i))
		exp := fmt.Sprintf("key-%02d", i+5)
		if string(k) != exp {
			t.Errorf("right[%d] = %q, expected %q", i, k, exp)
		}
	}

	// NextLeaf on right should inherit bp's previous NextLeaf (99)
	if right.NextLeaf() != 99 {
		t.Errorf("right NextLeaf = %d, expected 99", right.NextLeaf())
	}
}

func TestBTreePage_SplitInterior(t *testing.T) {
	bp := NewBTreePage(page.PageTypeBTreeInterior)
	for i := range 9 {
		key := fmt.Sprintf("key-%02d", i)
		_, err := bp.InsertInterior([]byte(key), page.ID(i+10))
		if err != nil {
			t.Fatalf("InsertInterior failed: %v", err)
		}
	}

	right := NewBTreePage(page.PageTypeBTreeInterior)
	splitKey, err := bp.Split(right)
	if err != nil {
		t.Fatalf("Split interior failed: %v", err)
	}

	// Count: 9, mid is 4. Promoted key is key-04. Left gets 0-3 (4 items), right gets 5-8 (4 items).
	if bp.Count() != 4 {
		t.Errorf("left count = %d, expected 4", bp.Count())
	}
	if right.Count() != 4 {
		t.Errorf("right count = %d, expected 4", right.Count())
	}
	if string(splitKey) != "key-04" {
		t.Errorf("splitKey = %q, expected 'key-04'", splitKey)
	}
}
