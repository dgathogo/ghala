package index

import (
	"bytes"
	"testing"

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
