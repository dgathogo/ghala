package index

import (
	"bytes"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the key-carrying range lookup: LookupRangeEntriesInto
// returns each matching entry's key alongside its RowID, in key order, matching
// LookupRangeInto's RowIDs exactly. A key-covered probe reads a trailing index
// column from the key, so the keys must be the tree's own bytes.

func TestLookupRangeEntriesInto_MatchesRowIDLookup(t *testing.T) {
	var nextID uint32 = 3800
	tree := newTestIndexTree(t, &nextID)

	const total = 6000
	for i := range int64(total) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	assertInteriorStructure(t, tree, true)

	cases := []struct {
		name           string
		lo, hi         []byte
		inclLo, inclHi bool
	}{
		{"bounded", wideKey(100), wideKey(200), true, true},
		{"open above", wideKey(5900), nil, true, false},
		{"open below", nil, wideKey(50), false, true},
		{"everything", nil, nil, false, false},
		{"empty", wideKey(9000), wideKey(9100), true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := tree.LookupRange(tc.lo, tc.hi, tc.inclLo, tc.inclHi)
			if err != nil {
				t.Fatalf("LookupRange: %v", err)
			}
			entries, err := tree.LookupRangeEntriesInto(nil, tc.lo, tc.hi, tc.inclLo, tc.inclHi)
			if err != nil {
				t.Fatalf("LookupRangeEntriesInto: %v", err)
			}
			if len(entries) != len(want) {
				t.Fatalf("entries = %d, rowIDs = %d", len(entries), len(want))
			}
			for i, e := range entries {
				if e.RowID != want[i] {
					t.Fatalf("entry %d RowID = %d, want %d", i, e.RowID, want[i])
				}
				// The key must be the tree's own bytes for the row: re-derive it
				// from the RowID (wideKey(i) -> RowID i+1) and compare.
				wantKey := wideKey(int64(e.RowID) - 1)
				if !bytes.Equal(e.Key, wantKey) {
					t.Fatalf("entry %d key = %X, want %X", i, e.Key, wantKey)
				}
			}
		})
	}
}

// Contract: the destination slice is reused, so a repeated probe allocates no
// new backing array once it is large enough.
func TestLookupRangeEntriesInto_ReusesDestination(t *testing.T) {
	var nextID uint32 = 3900
	tree := newTestIndexTree(t, &nextID)
	for i := range int64(100) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	dst := make([]KeyEntry, 0, 200)
	first, err := tree.LookupRangeEntriesInto(dst, wideKey(0), wideKey(99), true, true)
	if err != nil {
		t.Fatalf("first lookup: %v", err)
	}
	if len(first) != 100 {
		t.Fatalf("first lookup returned %d entries, want 100", len(first))
	}
	second, err := tree.LookupRangeEntriesInto(first, wideKey(0), wideKey(9), true, true)
	if err != nil {
		t.Fatalf("second lookup: %v", err)
	}
	if len(second) != 10 {
		t.Fatalf("second lookup returned %d entries, want 10", len(second))
	}
	if &second[0] != &first[0] {
		t.Fatal("second lookup did not reuse the destination backing array")
	}
}

func TestLookupOrdered_AscDescLimitAndTies(t *testing.T) {
	var nextID uint32 = 4100
	tree := newTestIndexTree(t, &nextID)

	// Insert 1200 entries with duplicate groups of size 7 across multiple leaves,
	// then delete group 50 to exercise empty slots and leaf holes.
	const total = 1400
	meta := KeyMeta{Name: "score", TypeID: encoding.TypeInt}
	for i := range int64(total) {
		k, _, err := EncodeIndexKey(meta, i/7)
		if err != nil {
			t.Fatalf("encode %d: %v", i, err)
		}
		if err := tree.Insert(k, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	holeKey, _, _ := EncodeIndexKey(meta, int64(50))
	for range 7 {
		_ = tree.Delete(holeKey)
	}

	if got, err := tree.LookupOrderedInto(nil, false, 0); err != nil || len(got) != 0 {
		t.Fatalf("limit 0 got %v, err=%v; want empty", got, err)
	}

	ascIDs, err := tree.LookupOrderedInto(nil, false, 15)
	if err != nil {
		t.Fatalf("LookupOrderedInto ASC: %v", err)
	}
	if len(ascIDs) != 15 {
		t.Fatalf("asc len = %d, want 15", len(ascIDs))
	}
	for i, id := range ascIDs {
		gotGroup := (int64(id) - 1) / 7
		wantGroup := int64(i) / 7
		if gotGroup != wantGroup {
			t.Fatalf("asc[%d] = RowID %d (group %d), want group %d", i, id, gotGroup, wantGroup)
		}
	}

	allEntries, err := tree.LookupOrderedEntriesInto(nil, false, -1)
	if err != nil {
		t.Fatalf("LookupOrderedEntriesInto full: %v", err)
	}
	descEntries, err := tree.LookupOrderedEntriesInto(nil, true, 12)
	if err != nil {
		t.Fatalf("LookupOrderedEntriesInto DESC: %v", err)
	}
	if len(descEntries) != 12 {
		t.Fatalf("desc len = %d, want 12", len(descEntries))
	}
	for i := range 12 {
		want := allEntries[len(allEntries)-1-i]
		if descEntries[i].RowID != want.RowID || !bytes.Equal(descEntries[i].Key, want.Key) {
			t.Fatalf("desc[%d] = (%X,%d), want (%X,%d)",
				i, descEntries[i].Key, descEntries[i].RowID, want.Key, want.RowID)
		}
	}

	// Limit 10 with groups of 7 returns 2 full groups (14 entries).
	tiesIDs, err := tree.LookupOrderedWithTiesInto(nil, true, 10, 1, 1)
	if err != nil {
		t.Fatalf("LookupOrderedWithTiesInto single: %v", err)
	}
	if len(tiesIDs) != 14 {
		t.Fatalf("single-col ties len = %d, want 14", len(tiesIDs))
	}

	var compNext uint32 = 4200
	compTree := newTestIndexTree(t, &compNext)
	compMetas := []KeyMeta{
		{Name: "a", TypeID: encoding.TypeInt},
		{Name: "b", TypeID: encoding.TypeVarchar},
	}
	for a := range int64(200) {
		for b := range 4 {
			ck, _, cerr := EncodeCompositeIndexKey(compMetas, []any{a, string(rune('a' + b))})
			if cerr != nil {
				t.Fatalf("encode composite: %v", cerr)
			}
			if ierr := compTree.Insert(ck, page.RowID(a*10+int64(b)+1)); ierr != nil {
				t.Fatalf("insert composite: %v", ierr)
			}
		}
	}
	compTies, err := compTree.LookupOrderedWithTiesInto(nil, true, 6, 1, 2)
	if err != nil {
		t.Fatalf("LookupOrderedWithTiesInto composite: %v", err)
	}
	if len(compTies) != 8 {
		t.Fatalf("composite ties len = %d, want 8", len(compTies))
	}
}
