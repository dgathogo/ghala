package index

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for range scans through the index tree:
//
// - LookupRange returns every entry with lo <= key <= hi (bounds inclusive by
//   the inclusivity flags), in key order, resolving the start leaf through the
//   interior and stopping once the chain passes the range's upper bound.
// - A delete that empties a page mid-run leaves a hole in the chain; scans
//   must step over holes and still find the run's remaining entries on later
//   pages.
// - Open/closed bounds are honored exactly at the boundary keys, including
//   boundary keys that are absent from the tree.
// - FirstAtOrAfter / LastAtOrBefore locate the smallest key >= probe and the
//   largest key <= probe for the planner's seek hints.
// - Empty trees and single-page trees behave sanely.

// bruteForceRange scans every leaf page for keys in the range with the given
// inclusivity. A nil bound is open on that side.
func bruteForceRange(
	t *testing.T,
	tree *Tree,
	lo, hi []byte,
	inclLo, inclHi bool,
) []page.RowID {
	t.Helper()
	var out []page.RowID
	for _, ip := range tree.pages {
		for i := range ip.bp.Count() {
			k, rid, err := ip.bp.GetLeaf(i)
			if err != nil {
				t.Fatalf("GetLeaf failed: %v", err)
			}
			loOK := lo == nil || bytes.Compare(k, lo) > 0 || (inclLo && bytes.Equal(k, lo))
			hiOK := hi == nil || bytes.Compare(k, hi) < 0 || (inclHi && bytes.Equal(k, hi))
			if loOK && hiOK {
				out = append(out, rid)
			}
		}
	}
	return out
}

// assertRangeParity checks LookupRange against the brute-force scan.
func assertRangeParity(
	t *testing.T,
	tree *Tree,
	lo, hi []byte,
	inclLo, inclHi bool,
	label string,
) {
	t.Helper()
	got, err := tree.LookupRange(lo, hi, inclLo, inclHi)
	if err != nil {
		t.Fatalf("%s: LookupRange failed: %v", label, err)
	}
	want := bruteForceRange(t, tree, lo, hi, inclLo, inclHi)
	if len(got) != len(want) {
		t.Fatalf("%s: range returned %d rows, chain scan %d", label, len(got), len(want))
	}
	for j := range want {
		if got[j] != want[j] {
			t.Fatalf("%s: row %d is %d, want %d", label, j, got[j], want[j])
		}
	}
}

func TestIndexTree_LookupRangeParity(t *testing.T) {
	var nextID uint32 = 3000
	tree := newTestIndexTree(t, &nextID)

	const total = 6000
	for i := range int64(total) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	assertInteriorStructure(t, tree, true)
	assertSortedChain(t, tree)

	rng := rand.New(rand.NewSource(42))
	for range 100 {
		a := rng.Int63n(total+100) - 50
		b := rng.Int63n(total+100) - 50
		if a > b {
			a, b = b, a
		}
		inclLo, inclHi := rng.Intn(2) == 0, rng.Intn(2) == 0
		assertRangeParity(t, tree, wideKey(a), wideKey(b), inclLo, inclHi,
			fmt.Sprintf("range [%d,%d] incl=%v/%v", a, b, inclLo, inclHi))
	}
}

func TestIndexTree_LookupRangeDuplicateRuns(t *testing.T) {
	capacity := wideLeafCapacity(t)
	var nextID uint32 = 3200
	tree := newTestIndexTree(t, &nextID)

	// A duplicate run far larger than one leaf, between distinct keys.
	dups := 2*capacity + 10
	for i := range int64(dups) {
		if err := tree.Insert(wideKey(1000), page.RowID(i+1)); err != nil {
			t.Fatalf("duplicate insert %d failed: %v", i, err)
		}
	}
	for i := range int64(50) {
		if err := tree.Insert(wideKey(i), page.RowID(dups+int(i)+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
		if err := tree.Insert(wideKey(2000+i), page.RowID(dups+50+int(i)+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	assertInteriorStructure(t, tree, true)

	// Range endpoints inside the run, at its edges, and straddling it.
	assertRangeParity(t, tree, wideKey(1000), wideKey(1000), true, true, "exact run")
	assertRangeParity(t, tree, wideKey(999), wideKey(1001), true, true, "straddle run")
	assertRangeParity(t, tree, wideKey(1000), wideKey(1000), false, true, "open lo at run")
	assertRangeParity(t, tree, wideKey(1000), wideKey(1000), true, false, "open hi at run")
	assertRangeParity(t, tree, wideKey(1000), wideKey(1000), false, false, "open both at run")
	assertRangeParity(t, tree, wideKey(10), wideKey(2020), true, true, "wide over run")
	assertRangeParity(t, tree, wideKey(25), wideKey(30), true, true, "inside low keys")
	assertRangeParity(t, tree, wideKey(3000), wideKey(4000), true, true, "beyond tree")

	// The full run comes back in one scan.
	got, err := tree.LookupRange(wideKey(1000), wideKey(1000), true, true)
	if err != nil {
		t.Fatalf("run scan failed: %v", err)
	}
	if len(got) != dups {
		t.Fatalf("run scan returned %d rows, want %d", len(got), dups)
	}
}

func TestIndexTree_LookupRangeOverDeleteHoles(t *testing.T) {
	capacity := wideLeafCapacity(t)
	var nextID uint32 = 3300
	tree := newTestIndexTree(t, &nextID)

	// Three keys whose runs each fill an entire leaf, inserted into an empty
	// tree so each run owns exactly one page. Deleting the middle run leaves
	// a full-page hole between two live pages.
	h0, h1, h2 := int64(1000), int64(2000), int64(3000)
	for _, k := range []int64{h0, h1, h2} {
		for i := range int64(capacity) {
			if err := tree.Insert(wideKey(k), page.RowID(uint64(k)+uint64(i)+1)); err != nil {
				t.Fatalf("run insert %d/%d failed: %v", k, i, err)
			}
		}
	}
	// Distinct keys around the runs, then padding to force the interior.
	for i := range int64(50) {
		if err := tree.Insert(wideKey(i), page.RowID(uint64(i)+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
		if err := tree.Insert(wideKey(4000+i), page.RowID(4000+uint64(i)+1)); err != nil {
			t.Fatalf("insert %d failed: %v", 4000+i, err)
		}
	}
	for i := range int64(4000) {
		if err := tree.Insert(wideKey(10_000+i), page.RowID(10_000+uint64(i)+1)); err != nil {
			t.Fatalf("pad insert %d failed: %v", i, err)
		}
	}
	if len(tree.pages) < 4 {
		t.Fatalf("expected a multi-page tree, got %d pages", len(tree.pages))
	}

	// Empty the middle run: each Delete removes one entry per page holding
	// the key, so the run's page empties on the final call.
	for i := range int64(capacity) {
		if err := tree.Delete(wideKey(h1)); err != nil {
			t.Fatalf("delete %d failed: %v", i, err)
		}
	}
	if got := len(bruteForceLookup(t, tree, wideKey(h1))); got != 0 {
		t.Fatalf("middle run retains %d entries after full deletion", got)
	}

	assertSortedChain(t, tree)

	// The emptied key is gone; the neighbors survive the hole.
	got, err := tree.LookupAll(wideKey(h1))
	if err != nil {
		t.Fatalf("lookup of emptied key failed: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("emptied key returned %v", got)
	}
	assertRangeParity(t, tree, wideKey(h0), wideKey(h2), true, true, "range across hole")
	assertRangeParity(t, tree, wideKey(0), wideKey(4050), true, true, "wide across hole")
	assertRangeParity(t, tree, wideKey(h0), wideKey(h0), true, true, "exact at hole edge")

	// Random ranges over the hole-riddled tree.
	rng := rand.New(rand.NewSource(7))
	for range 100 {
		a := rng.Int63n(14_100) - 50
		b := rng.Int63n(14_100) - 50
		if a > b {
			a, b = b, a
		}
		inclLo, inclHi := rng.Intn(2) == 0, rng.Intn(2) == 0
		assertRangeParity(t, tree, wideKey(a), wideKey(b), inclLo, inclHi,
			fmt.Sprintf("post-delete range [%d,%d] incl=%v/%v", a, b, inclLo, inclHi))
	}
}

// Contract: a nil bound is open on that side — (key, +inf) and (-inf, key]
// scans resolve through the tree like bounded ranges do.
func TestIndexTree_LookupRangeOpenBounds(t *testing.T) {
	var nextID uint32 = 3600
	tree := newTestIndexTree(t, &nextID)

	const total = 6000
	for i := range int64(total) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	assertInteriorStructure(t, tree, true)

	probe := int64(2950)
	cases := []struct {
		name           string
		lo, hi         []byte
		inclLo, inclHi bool
	}{
		{"strictly above", wideKey(probe), nil, false, false},
		{"at or above", wideKey(probe), nil, true, false},
		{"strictly below", nil, wideKey(probe), false, false},
		{"at or below", nil, wideKey(probe), false, true},
		{"everything", nil, nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tree.LookupRange(tc.lo, tc.hi, tc.inclLo, tc.inclHi)
			if err != nil {
				t.Fatalf("LookupRange failed: %v", err)
			}
			want := bruteForceRange(t, tree, tc.lo, tc.hi, tc.inclLo, tc.inclHi)
			if len(got) != len(want) {
				t.Fatalf("open-bound scan returned %d rows, chain scan %d", len(got), len(want))
			}
			for j := range want {
				if got[j] != want[j] {
					t.Fatalf("row %d is %d, want %d", j, got[j], want[j])
				}
			}
		})
	}

	// Open bounds over the duplicate-run tree: the run's tail must survive
	// the open side.
	var nextID2 uint32 = 3700
	runTree := newTestIndexTree(t, &nextID2)
	for i := range int64(50) {
		if err := runTree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
		if err := runTree.Insert(wideKey(1000), page.RowID(100+uint64(i)+1)); err != nil {
			t.Fatalf("dup insert %d failed: %v", i, err)
		}
	}
	got, err := runTree.LookupRange(wideKey(1000), nil, true, false)
	if err != nil {
		t.Fatalf("open-above run scan failed: %v", err)
	}
	if len(got) != 50 {
		t.Fatalf("open-above scan returned %d rows, want the 50 run entries", len(got))
	}
	got, err = runTree.LookupRange(nil, wideKey(1000), false, true)
	if err != nil {
		t.Fatalf("open-below run scan failed: %v", err)
	}
	// At-or-below-1000 takes the 50 low keys AND the 50 run entries.
	if len(got) != 100 {
		t.Fatalf(
			"open-below scan returned %d rows, want 100 (50 low keys + 50 run entries)",
			len(got),
		)
	}
}

func TestIndexTree_LookupRangeEmptyAndSinglePage(t *testing.T) {
	var nextID uint32 = 3400

	empty := newTestIndexTree(t, &nextID)
	got, err := empty.LookupRange(wideKey(0), wideKey(10), true, true)
	if err != nil {
		t.Fatalf("empty tree range failed: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("empty tree returned %v", got)
	}

	single := newTestIndexTree(t, &nextID)
	for i := range int64(10) {
		if err := single.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	if len(single.pages) != 1 {
		t.Fatalf("expected single page, got %d", len(single.pages))
	}
	assertRangeParity(t, single, wideKey(2), wideKey(7), true, true, "single page")
	assertRangeParity(t, single, wideKey(20), wideKey(30), true, true, "single page beyond")
}

func TestIndexTree_SeekBoundaries(t *testing.T) {
	capacity := wideLeafCapacity(t)
	var nextID uint32 = 3500
	tree := newTestIndexTree(t, &nextID)

	// Duplicates spanning a boundary + unique keys around them.
	dups := 2*capacity + 10
	for i := range int64(dups) {
		if err := tree.Insert(wideKey(1000), page.RowID(i+1)); err != nil {
			t.Fatalf("duplicate insert %d failed: %v", i, err)
		}
	}
	for i := range int64(20) {
		if err := tree.Insert(wideKey(i), page.RowID(dups+int(i)+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
		if err := tree.Insert(wideKey(3000+i), page.RowID(dups+20+int(i)+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	cases := []struct {
		probe      int64
		firstAt    int64 // smallest key >= probe; -1 signals none
		firstFound bool
		lastAt     int64 // largest key <= probe; -1 signals none
		lastFound  bool
	}{
		{probe: 5, firstAt: 5, firstFound: true, lastAt: 5, lastFound: true},
		{probe: 1000, firstAt: 1000, firstFound: true, lastAt: 1000, lastFound: true},
		{probe: 999, firstAt: 1000, firstFound: true, lastAt: 19, lastFound: true},
		{probe: 1500, firstAt: 3000, firstFound: true, lastAt: 1000, lastFound: true},
		{probe: -10, firstAt: 0, firstFound: true, lastFound: false, lastAt: 0},
		{probe: 5000, firstFound: false, firstAt: 0, lastAt: 3019, lastFound: true},
	}
	for _, tc := range cases {
		k, ok, err := tree.FirstAtOrAfter(wideKey(tc.probe))
		if err != nil {
			t.Fatalf("FirstAtOrAfter(%d) failed: %v", tc.probe, err)
		}
		if ok != tc.firstFound {
			t.Fatalf("FirstAtOrAfter(%d) found=%v, want %v", tc.probe, ok, tc.firstFound)
		}
		if ok && !bytes.Equal(k, wideKey(tc.firstAt)) {
			t.Fatalf("FirstAtOrAfter(%d) = %x, want key %d", tc.probe, k, tc.firstAt)
		}
		k, ok, err = tree.LastAtOrBefore(wideKey(tc.probe))
		if err != nil {
			t.Fatalf("LastAtOrBefore(%d) failed: %v", tc.probe, err)
		}
		if ok != tc.lastFound {
			t.Fatalf("LastAtOrBefore(%d) found=%v, want %v", tc.probe, ok, tc.lastFound)
		}
		if ok && !bytes.Equal(k, wideKey(tc.lastAt)) {
			t.Fatalf("LastAtOrBefore(%d) = %x, want key %d", tc.probe, k, tc.lastAt)
		}
	}

	// Empty tree: no boundaries exist.
	empty := newTestIndexTree(t, &nextID)
	if _, ok, err := empty.FirstAtOrAfter(wideKey(1)); err != nil || ok {
		t.Fatalf("empty FirstAtOrAfter found=%v err=%v, want false/nil", ok, err)
	}
	if _, ok, err := empty.LastAtOrBefore(wideKey(1)); err != nil || ok {
		t.Fatalf("empty LastAtOrBefore found=%v err=%v, want false/nil", ok, err)
	}
}
