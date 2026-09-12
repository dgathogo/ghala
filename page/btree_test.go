package page

import (
	"errors"
	"testing"
)

func TestBTreePage_Constants(t *testing.T) {
	if PageTypeBTreeLeaf != 2 {
		t.Fatalf("expected PageTypeBTreeLeaf to be 2, got %d", PageTypeBTreeLeaf)
	}
	if PageTypeBTreeInterior != 3 {
		t.Fatalf("expected PageTypeBTreeInterior to be 3, got %d", PageTypeBTreeInterior)
	}
}

func TestBTreePage_LeafInsertLookup(t *testing.T) {
	bp := NewBTreePage(PageTypeBTreeLeaf)

	// Insert (key, rowID) pairs in unsorted order; page must sort by key
	_, _ = bp.InsertLeaf([]byte("banana"), NewRowID(1, 0))
	_, _ = bp.InsertLeaf([]byte("apple"), NewRowID(2, 1))
	_, _ = bp.InsertLeaf([]byte("cherry"), NewRowID(3, 2))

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
	if rowID != NewRowID(2, 1) {
		t.Errorf("apple rowID = %v, expected %v", rowID, NewRowID(2, 1))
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
	bp := NewBTreePage(PageTypeBTreeLeaf)

	_, _ = bp.InsertLeaf([]byte("zebra"), NewRowID(1, 0))
	_, _ = bp.InsertLeaf([]byte("apple"), NewRowID(2, 0))
	_, _ = bp.InsertLeaf([]byte("mango"), NewRowID(3, 0))
	_, _ = bp.InsertLeaf([]byte("banana"), NewRowID(4, 0))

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
	bp := NewBTreePage(PageTypeBTreeLeaf)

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
	bp := NewBTreePage(PageTypeBTreeInterior)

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
	bp := NewBTreePage(PageTypeBTreeLeaf)
	_, _ = bp.InsertLeaf([]byte("alpha"), NewRowID(7, 3))

	key, rowID, err := bp.GetLeaf(0)
	if err != nil {
		t.Fatalf("GetLeaf failed: %v", err)
	}
	if string(key) != "alpha" {
		t.Errorf("key = %q, expected alpha", key)
	}
	if rowID != NewRowID(7, 3) {
		t.Errorf("rowID = %v, expected %v", rowID, NewRowID(7, 3))
	}

	// Out of range
	if _, _, err := bp.GetLeaf(5); !errors.Is(err, ErrInvalidSlotIndex) {
		t.Errorf("expected ErrInvalidSlotIndex, got %v", err)
	}
}

func TestBTreePage_EmptyLookup(t *testing.T) {
	bp := NewBTreePage(PageTypeBTreeLeaf)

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
	leaf := NewBTreePage(PageTypeBTreeLeaf)
	if _, _, err := leaf.LookupInterior([]byte("x")); !errors.Is(err, ErrWrongNodeType) {
		t.Errorf("expected ErrWrongNodeType on leaf LookupInterior, got %v", err)
	}

	interior := NewBTreePage(PageTypeBTreeInterior)
	if _, _, err := interior.LookupLeaf([]byte("x")); !errors.Is(err, ErrWrongNodeType) {
		t.Errorf("expected ErrWrongNodeType on interior LookupLeaf, got %v", err)
	}

	// Invalid page type
	bad := NewBTreePage(PageTypeHeap)
	if bad != nil {
		t.Error("expected nil for invalid page type")
	}
}

func TestBTreePage_EncodeDecodeRoundTrip(t *testing.T) {
	bp := NewBTreePage(PageTypeBTreeLeaf)
	_, _ = bp.InsertLeaf([]byte("one"), NewRowID(1, 0))
	_, _ = bp.InsertLeaf([]byte("two"), NewRowID(2, 0))
	bp.SetNextLeaf(99)

	buf := make([]byte, PageSize)
	if err := bp.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	decoded := NewBTreePage(PageTypeBTreeLeaf)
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
	if string(key) != "one" || rowID != NewRowID(1, 0) {
		t.Errorf("decoded entry mismatch: %q %v", key, rowID)
	}
}
