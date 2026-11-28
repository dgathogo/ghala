package index

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the interior-page index layer:
//
// - Once an index grows beyond one leaf, an interior page indexes the leaves:
//   each entry's separator is a lower bound for the child leaf's keys and the
//   child is the leaf that owns the key range. Lookups, inserts, and deletes
//   descend through it instead of scanning every leaf.
// - Duplicate keys may span leaf boundaries; a lookup must still return every
//   copy regardless of which leaf the descent lands on.
// - When the leaf-parent page fills, it splits and a root page is grown above
//   it; descent works through both levels.
// - Flush stamps the head leaf's reserved header field with the interior
//   entry point; loading reconstructs the interior structure and verifies it
//   against the leaf chain. Re-flushing is byte-identical.
// - Clear empties the interior along with the leaves; refilling rebuilds a
//   correct interior through the normal split path.

// wideKey builds a 100-byte order-preserving key: an 8-byte ordered int64
// encoding plus constant padding, so byte order matches numeric order while
// filling pages ~4x faster than 8-byte keys.
func wideKey(i int64) []byte {
	k := make([]byte, 100)
	EncodeInt64KeyBytes(k, i)
	return k[:100]
}

// bruteForceLookup scans every leaf page for the key.
func bruteForceLookup(t *testing.T, tree *Tree, key []byte) []page.RowID {
	t.Helper()
	var out []page.RowID
	for _, ip := range tree.pages {
		bp := ip.bp
		for i := range bp.Count() {
			k, rid, err := bp.GetLeaf(i)
			if err != nil {
				t.Fatalf("GetLeaf failed: %v", err)
			}
			if bytes.Equal(k, key) {
				out = append(out, rid)
			}
		}
	}
	return out
}

// assertSortedChain asserts the leaf chain is globally key-sorted.
func assertSortedChain(t *testing.T, tree *Tree) {
	t.Helper()
	var prev []byte
	for _, ip := range tree.pages {
		for i := range ip.bp.Count() {
			k, _, err := ip.bp.GetLeaf(i)
			if err != nil {
				t.Fatalf("GetLeaf failed: %v", err)
			}
			if prev != nil && bytes.Compare(k, prev) < 0 {
				t.Fatalf("chain not sorted: %x after %x", k, prev)
			}
			prev = append([]byte(nil), k...)
		}
	}
}

// assertInteriorStructure verifies the interior invariants against the leaf
// chain. exact requires separators to equal the child leaf's first key
// (insert-only trees); otherwise separators must merely be lower bounds
// (deletes can raise a leaf's first key). Parents must tile every leaf up to
// and including the last non-empty one; empty leaves beyond it are unclaimed
// until a split reuses them.
func assertInteriorStructure(t *testing.T, tree *Tree, exact bool) {
	t.Helper()
	lastNonEmpty := -1
	for i := range tree.pages {
		if tree.pages[i].bp.Count() > 0 {
			lastNonEmpty = i
		}
	}
	if len(tree.parents) == 0 {
		if lastNonEmpty > 0 {
			t.Fatalf("%d leaves with content but no interior pages", lastNonEmpty+1)
		}
		return
	}

	covered := 0 // leaves covered so far; next parent starts here
	for pi := range tree.parents {
		p := &tree.parents[pi]
		if p.firstLeaf != covered {
			t.Fatalf("parent %d covers leaves from %d, want %d", pi, p.firstLeaf, covered)
		}
		for j := range p.bp.Count() {
			sep, child, err := p.bp.GetInterior(j)
			if err != nil {
				t.Fatalf("parent %d entry %d: %v", pi, j, err)
			}
			leafIdx := p.firstLeaf + int(j) + 1
			if leafIdx >= len(tree.pages) {
				t.Fatalf("parent %d entry %d points past the leaf chain", pi, j)
			}
			leaf := tree.pages[leafIdx].bp
			if leaf.Count() == 0 {
				// A delete hole keeps its entry with a stale-but-plausible
				// separator; only the child reference is checkable.
				continue
			}
			firstKey, _, err := leaf.GetLeaf(0)
			if err != nil {
				t.Fatalf("leaf %d first key: %v", leafIdx, err)
			}
			if uint32(child) != tree.pages[leafIdx].id {
				t.Fatalf("parent %d entry %d child %d != leaf %d id %d",
					pi, j, child, leafIdx, tree.pages[leafIdx].id)
			}
			cmp := bytes.Compare(sep, firstKey)
			if exact && cmp != 0 {
				t.Fatalf("parent %d entry %d separator %x != leaf %d first key %x",
					pi, j, sep, leafIdx, firstKey)
			}
			if !exact && cmp > 0 {
				t.Fatalf("parent %d entry %d separator %x exceeds leaf %d first key %x",
					pi, j, sep, leafIdx, firstKey)
			}
		}
		covered = p.firstLeaf + int(p.bp.Count()) + 1
	}
	if covered != lastNonEmpty+1 {
		t.Fatalf("interior covers %d leaves, want %d (last non-empty + 1)", covered, lastNonEmpty+1)
	}

	if tree.root != nil {
		if tree.root.bp.Count() < 1 {
			t.Fatal("root exists but holds no entries")
		}
		sep0, child0, err := tree.root.bp.GetInterior(0)
		if err != nil {
			t.Fatalf("root entry 0: %v", err)
		}
		if len(sep0) != 0 {
			t.Fatalf("root entry 0 separator %x, want the empty key", sep0)
		}
		if uint32(child0) != tree.parents[0].id {
			t.Fatalf("root entry 0 child %d != first parent id %d", child0, tree.parents[0].id)
		}
		for j := range tree.root.bp.Count() {
			_, child, err := tree.root.bp.GetInterior(j)
			if err != nil {
				t.Fatalf("root entry %d: %v", j, err)
			}
			found := false
			for pi := range tree.parents {
				if tree.parents[pi].id == uint32(child) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("root entry %d references unknown parent %d", j, child)
			}
		}
	}
}

// assertLookupParity checks descent-based LookupAll against a full chain scan.
// The chain scan is O(entries) per probe, so large probe sets are sampled evenly
// (always covering the tail, where callers append boundary keys) to keep the
// check sub-quadratic.
func assertLookupParity(t *testing.T, tree *Tree, probes [][]byte) {
	t.Helper()
	check := func(i int) {
		key := probes[i]
		want := bruteForceLookup(t, tree, key)
		got, err := tree.LookupAll(key)
		if err != nil {
			t.Fatalf("probe %d LookupAll failed: %v", i, err)
		}
		if len(got) != len(want) {
			t.Fatalf("probe %d: descent returned %d rows, chain scan %d", i, len(got), len(want))
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("probe %d: descent row %d is %d, want %d", i, j, got[j], want[j])
			}
		}
	}

	const maxProbes = 256
	step := 1
	if len(probes) > maxProbes {
		step = (len(probes) + maxProbes - 1) / maxProbes
	}
	for i := 0; i < len(probes); i += step {
		check(i)
	}
	for i := max(0, len(probes)-4); i < len(probes); i++ {
		if i%step != 0 {
			check(i)
		}
	}
}

// wideLeafCapacity measures how many 100-byte entries fit in one leaf page.
func wideLeafCapacity(t *testing.T) int {
	t.Helper()
	bp := NewBTreePage(page.PageTypeBTreeLeaf)
	for i := 0; ; i++ {
		if _, err := bp.InsertLeaf(wideKey(int64(i)), page.RowID(i+1)); err != nil {
			if errors.Is(err, page.ErrPageFull) {
				return i
			}
			t.Fatalf("unexpected insert error: %v", err)
		}
	}
}

func TestIndexTree_InteriorMaintainedAcrossSplits(t *testing.T) {
	capacity := wideLeafCapacity(t)
	total := 3*capacity + 20 // at least three leaves
	var nextID uint32 = 500
	tree := newTestIndexTree(t, &nextID)

	for i := range int64(total) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	if len(tree.pages) < 3 {
		t.Fatalf("expected >= 3 leaves after %d inserts, got %d", total, len(tree.pages))
	}
	assertInteriorStructure(t, tree, true)
	assertSortedChain(t, tree)

	probes := make([][]byte, 0, total+2)
	for i := range int64(total) {
		probes = append(probes, wideKey(i))
	}
	probes = append(probes, wideKey(-1), wideKey(int64(total)+100)) // absent keys
	assertLookupParity(t, tree, probes)
}

func TestIndexTree_LookupDuplicatesSpanningLeaves(t *testing.T) {
	capacity := wideLeafCapacity(t)
	var nextID uint32 = 600
	tree := newTestIndexTree(t, &nextID)

	// A duplicate run far larger than one leaf, inserted between distinct
	// keys, so the run necessarily spans several leaves.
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
	assertSortedChain(t, tree)

	probes := [][]byte{wideKey(1000), wideKey(0), wideKey(25), wideKey(49), wideKey(2049)}
	probes = append(probes, wideKey(999), wideKey(1001), wideKey(3000)) // absent
	assertLookupParity(t, tree, probes)

	got, err := tree.LookupAll(wideKey(1000))
	if err != nil {
		t.Fatalf("duplicate lookup failed: %v", err)
	}
	if len(got) != dups {
		t.Fatalf("spanning duplicate run returned %d rows, want %d", len(got), dups)
	}
}

func TestIndexTree_RootGrowsWhenParentFull(t *testing.T) {
	// Wide keys fill leaves at ~72 entries and the leaf-parent at ~75 child
	// entries, so a few thousand inserts grow a root above the split parents.
	var nextID uint32 = 700
	tree := newTestIndexTree(t, &nextID)

	const total = 6000
	for i := range int64(total) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	if tree.root == nil {
		t.Fatal("expected a root interior page after parent split")
	}
	assertInteriorStructure(t, tree, true)
	assertSortedChain(t, tree)

	probes := make([][]byte, 0, total+2)
	for i := range int64(total) {
		probes = append(probes, wideKey(i))
	}
	probes = append(probes, wideKey(-5), wideKey(int64(total)+7))
	assertLookupParity(t, tree, probes)
}

func TestIndexTree_FlushLoadRoundTripWithInteriors(t *testing.T) {
	var nextID uint32 = 800
	tree := newTestIndexTree(t, &nextID)

	const total = 6000
	for i := range int64(total) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	if tree.root == nil {
		t.Fatal("expected a root interior page")
	}

	images := make(map[uint32][]byte)
	write := func(pageID uint32, buf []byte) error {
		images[pageID] = append([]byte(nil), buf...)
		return nil
	}
	if err := tree.Flush(write); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	// The head leaf's reserved field names the interior entry point.
	head := tree.Page(tree.headID)
	if head == nil {
		t.Fatal("head page missing")
	}
	entryPoint := head.Reserved()
	if entryPoint == 0 {
		t.Fatal("head leaf's reserved field does not name the interior entry point")
	}
	if _, ok := images[entryPoint]; !ok {
		t.Fatalf("interior entry point %d was not flushed", entryPoint)
	}

	read := func(pageID uint32, buf []byte) error {
		img, ok := images[pageID]
		if !ok {
			return fmt.Errorf("page %d not found", pageID)
		}
		copy(buf, img)
		return nil
	}
	loaded, err := LoadTree(tree.headID, read, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}

	if len(loaded.parents) != len(tree.parents) {
		t.Fatalf("loaded tree has %d parent pages, want %d", len(loaded.parents), len(tree.parents))
	}
	if (loaded.root == nil) != (tree.root == nil) {
		t.Fatalf("loaded root presence %v, want %v", loaded.root != nil, tree.root != nil)
	}
	assertInteriorStructure(t, loaded, true)
	assertSortedChain(t, loaded)

	probes := make([][]byte, 0, total+2)
	for i := range int64(total) {
		probes = append(probes, wideKey(i))
	}
	probes = append(probes, wideKey(-5), wideKey(int64(total)+7))
	assertLookupParity(t, loaded, probes)

	// Re-flushing the loaded tree reproduces the original images byte for
	// byte: the encoding is deterministic.
	rewritten := make(map[uint32][]byte)
	if err := loaded.Flush(func(pageID uint32, buf []byte) error {
		rewritten[pageID] = append([]byte(nil), buf...)
		return nil
	}); err != nil {
		t.Fatalf("re-flush failed: %v", err)
	}
	if len(rewritten) != len(images) {
		t.Fatalf("re-flush wrote %d pages, original %d", len(rewritten), len(images))
	}
	for id, img := range images {
		if !bytes.Equal(rewritten[id], img) {
			t.Fatalf("page %d image changed across flush/load/flush", id)
		}
	}
}

func TestIndexTree_ClearRefillRebuildsInterior(t *testing.T) {
	var nextID uint32 = 900
	tree := newTestIndexTree(t, &nextID)

	for i := range int64(3000) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	pagesBefore := len(tree.pages)
	if err := tree.Clear(); err != nil {
		t.Fatalf("clear failed: %v", err)
	}
	if tree.Count() != 0 {
		t.Fatalf("tree holds %d entries after clear", tree.Count())
	}

	// Refill with a different key set; the interior must be rebuilt through
	// the normal split path.
	for i := range int64(2500) {
		if err := tree.Insert(wideKey(10_000+i), page.RowID(i+1)); err != nil {
			t.Fatalf("refill insert %d failed: %v", i, err)
		}
	}

	if len(tree.pages) != pagesBefore {
		t.Fatalf("chain length changed from %d to %d, want stable", pagesBefore, len(tree.pages))
	}
	assertInteriorStructure(t, tree, true)
	assertSortedChain(t, tree)

	probes := make([][]byte, 0, 2500)
	for i := range int64(2500) {
		probes = append(probes, wideKey(10_000+i))
	}
	probes = append(probes, wideKey(50)) // from the cleared generation: absent
	assertLookupParity(t, tree, probes)
}

func TestIndexTree_DeleteKeepsDescentCorrect(t *testing.T) {
	var nextID uint32 = 1000
	tree := newTestIndexTree(t, &nextID)

	const total = 3000
	for i := range int64(total) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	// Delete every third key, plus absent keys (no-ops).
	for i := range int64(total) {
		if i%3 != 0 {
			continue
		}
		if err := tree.Delete(wideKey(i)); err != nil {
			t.Fatalf("delete %d failed: %v", i, err)
		}
	}
	for _, absent := range []int64{-1, 5, 2999, 5000} {
		if err := tree.Delete(wideKey(absent)); err != nil {
			t.Fatalf("absent delete %d failed: %v", absent, err)
		}
	}

	// Separators remain valid lower bounds; exact equality may be lost when a
	// leaf's smallest key was deleted.
	assertInteriorStructure(t, tree, false)
	assertSortedChain(t, tree)

	var probes [][]byte
	for i := range int64(total) {
		probes = append(probes, wideKey(i))
	}
	probes = append(probes, wideKey(-1), wideKey(5000))
	assertLookupParity(t, tree, probes)
}

// corruptTreeFixture builds a healthy tree with a root and multiple parents,
// flushes it, and returns the page images plus the structural facts needed by
// the corruption cases.
func corruptTreeFixture(t *testing.T) (map[uint32][]byte, *Tree, []byte) {
	t.Helper()
	var nextID uint32 = 2000
	tree := newTestIndexTree(t, &nextID)
	for i := range int64(6000) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	if tree.root == nil || len(tree.parents) < 2 {
		t.Fatalf("fixture needs a root and multiple parents, got root=%v parents=%d",
			tree.root != nil, len(tree.parents))
	}
	images := make(map[uint32][]byte)
	if err := tree.Flush(func(id uint32, buf []byte) error {
		images[id] = append([]byte(nil), buf...)
		return nil
	}); err != nil {
		t.Fatalf("flush failed: %v", err)
	}
	// A valid wide key for probing lookups after a bad load.
	return images, tree, wideKey(100)
}

// loadWith reads the fixture images through a per-load hook that may mutate
// a decoded page before it is wrapped.
func loadWith(
	t *testing.T,
	images map[uint32][]byte,
	headID uint32,
	mutate func(pageID uint32, bp *BTreePage),
) (*Tree, error) {
	t.Helper()
	read := func(pageID uint32, buf []byte) error {
		img, ok := images[pageID]
		if !ok {
			return fmt.Errorf("page %d not found", pageID)
		}
		copy(buf, img)
		return nil
	}
	// Hook by decoding first when a mutation is requested.
	if mutate == nil {
		return LoadTree(headID, read, func() (uint32, error) { return 0, errors.New("no alloc") })
	}
	mutated := make(map[uint32][]byte, len(images))
	for id, img := range images {
		sp, err := page.WrapSlottedPage(append([]byte(nil), img...))
		if err != nil {
			t.Fatalf("fixture image %d does not decode: %v", id, err)
		}
		bp, err := WrapBTreePage(sp)
		if err != nil {
			mutated[id] = img
			continue
		}
		mutate(id, bp)
		out := make([]byte, page.PageSize)
		if err := bp.Encode(out); err != nil {
			t.Fatalf("re-encode page %d failed: %v", id, err)
		}
		mutated[id] = out
	}
	read2 := func(pageID uint32, buf []byte) error {
		img, ok := mutated[pageID]
		if !ok {
			return fmt.Errorf("page %d not found", pageID)
		}
		copy(buf, img)
		return nil
	}
	return LoadTree(headID, read2, func() (uint32, error) { return 0, errors.New("no alloc") })
}

// Contract: a load whose interior disagrees with the leaf chain — a child
// that is not a known page, a separator exceeding its leaf's first key, an
// interior page where a leaf is expected, a truncated structure, or a root
// whose leftmost separator is not the empty key — fails with
// ErrCorruptedIndex instead of building a tree that would misdescend.
func TestIndexTree_LoadRejectsCorruptInterior(t *testing.T) {
	images, tree, _ := corruptTreeFixture(t)
	headID := tree.headID
	rootID := tree.root.id
	parent0ID := tree.parents[0].id
	parent1ID := tree.parents[1].id
	leaf2ID := tree.pages[2].id

	cases := []struct {
		name   string
		mutate func(pageID uint32, bp *BTreePage)
	}{
		{
			name: "root child references unknown page",
			mutate: func(pageID uint32, bp *BTreePage) {
				if pageID != rootID {
					return
				}
				_, _, _ = bp.GetInterior(0) // keep entry 0 intact
				_ = bp.DeleteInteriorAt(1)
				_, _ = bp.InsertInteriorAt(1, []byte{0xFF, 0xFF}, page.ID(999999))
			},
		},
		{
			name: "parent separator exceeds leaf first key",
			mutate: func(pageID uint32, bp *BTreePage) {
				if pageID != parent1ID {
					return
				}
				_ = bp.DeleteInteriorAt(0)
				_, _ = bp.InsertInteriorAt(0, wideKey(5900), bp.NextLeaf())
			},
		},
		{
			name: "parent child reference points at the wrong leaf",
			mutate: func(pageID uint32, bp *BTreePage) {
				if pageID != parent0ID {
					return
				}
				sep, _, err := bp.GetInterior(0)
				if err != nil {
					return
				}
				_ = bp.DeleteInteriorAt(0)
				_, _ = bp.InsertInteriorAt(0, sep, page.ID(leaf2ID))
			},
		},
		{
			name: "interior entry point is a leaf page",
			mutate: func(pageID uint32, bp *BTreePage) {
				if pageID != headID {
					return
				}
				// Point the reserved field at leaf 2 instead of the root.
				bp.SetReserved(leaf2ID)
			},
		},
		{
			name: "interior entry point missing from storage",
			mutate: func(pageID uint32, bp *BTreePage) {
				if pageID != headID {
					return
				}
				bp.SetReserved(888888)
			},
		},
		{
			name: "root leftmost separator is not the empty key",
			mutate: func(pageID uint32, bp *BTreePage) {
				if pageID != rootID {
					return
				}
				_ = bp.DeleteInteriorAt(0)
				_, _ = bp.InsertInteriorAt(0, wideKey(1), page.ID(parent0ID))
			},
		},
		{
			name: "parent entry points past the leaf chain",
			mutate: func(pageID uint32, bp *BTreePage) {
				if pageID != parent0ID {
					return
				}
				// Reposition entry 0 to the LAST leaf: its child resolves to a
				// firstLeaf near the chain end, pushing later entries past it.
				lastID := tree.pages[len(tree.pages)-1].id
				sep, _, err := bp.GetInterior(0)
				if err != nil {
					return
				}
				_ = bp.DeleteInteriorAt(0)
				_, _ = bp.InsertInteriorAt(0, sep, page.ID(lastID))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadWith(t, images, headID, tc.mutate)
			if !errors.Is(err, ErrCorruptedIndex) {
				t.Fatalf("expected ErrCorruptedIndex, got %v", err)
			}
		})
	}
}

// Contract: a healthy tree reloads with ErrCorruptedIndex absent even when
// the mutation hook runs, proving the corruption cases fail on their specific
// mutation rather than the hook machinery.
func TestIndexTree_LoadAcceptsHealthyInterior(t *testing.T) {
	images, tree, probe := corruptTreeFixture(t)

	loaded, err := loadWith(t, images, tree.headID, func(uint32, *BTreePage) {})
	if err != nil {
		t.Fatalf("healthy load failed: %v", err)
	}
	ids, err := loaded.LookupAll(probe)
	if err != nil {
		t.Fatalf("lookup failed: %v", err)
	}
	if len(ids) != 1 || ids[0] != page.RowID(101) {
		t.Fatalf("lookup returned %v, want the single row 101", ids)
	}
}

// Contract: clearing a multi-leaf tree and flushing must produce a valid image
// that LoadTree reloads cleanly with 0 entries.
func TestIndexTree_ClearMultiLeafAndReload(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	for i := range 600 {
		k := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(k, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if len(tree.parents) == 0 {
		t.Fatal("fixture did not split into multiple leaves")
	}
	if err := tree.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	images := make(map[uint32][]byte)
	if err := tree.Flush(func(id uint32, buf []byte) error {
		cp := make([]byte, len(buf))
		copy(cp, buf)
		images[id] = cp
		return nil
	}); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	loaded, err := LoadTree(tree.HeadID(), func(id uint32, dst []byte) error {
		copy(dst, images[id])
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("LoadTree after Clear failed: %v", err)
	}
	if loaded.Count() != 0 {
		t.Fatalf("reloaded Count = %d, want 0", loaded.Count())
	}
}

// Contract: deleting all keys from the trailing leaf of a multi-leaf tree and
// flushing must still reload cleanly via LoadTree.
func TestIndexTree_DeleteTrailingLeafAndReload(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)
	const n = 600
	for i := range n {
		k := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(k, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if len(tree.pages) < 2 {
		t.Fatal("fixture did not split into multiple leaves")
	}
	// Delete every key residing in the last leaf.
	lastLeaf := tree.pages[len(tree.pages)-1].bp
	var toDelete [][]byte
	for j := range int(lastLeaf.Count()) {
		k, _, err := lastLeaf.GetLeaf(uint16(j))
		if err != nil {
			t.Fatalf("GetLeaf: %v", err)
		}
		toDelete = append(toDelete, append([]byte(nil), k...))
	}
	for _, k := range toDelete {
		if err := tree.Delete(k); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if lastLeaf.Count() != 0 {
		t.Fatalf("last leaf still has %d entries", lastLeaf.Count())
	}

	images := make(map[uint32][]byte)
	if err := tree.Flush(func(id uint32, buf []byte) error {
		cp := make([]byte, len(buf))
		copy(cp, buf)
		images[id] = cp
		return nil
	}); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	loaded, err := LoadTree(tree.HeadID(), func(id uint32, dst []byte) error {
		copy(dst, images[id])
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("LoadTree after emptying trailing leaf failed: %v", err)
	}
	if loaded.Count() != n-len(toDelete) {
		t.Fatalf("reloaded Count = %d, want %d", loaded.Count(), n-len(toDelete))
	}
}

// Contract: splitting an interior node that holds duplicate separators must
// preserve the exact positional order of child page IDs in rightSibling.
func TestBTreePage_SplitInteriorPreservesDuplicateChildOrder(t *testing.T) {
	left := NewBTreePage(page.PageTypeBTreeInterior)
	sep := []byte("dup_sep")
	const count = 6
	for i := range count {
		if _, err := left.InsertInteriorAt(uint16(i), sep, page.ID(100+i)); err != nil {
			t.Fatalf("InsertInteriorAt %d: %v", i, err)
		}
	}
	right := NewBTreePage(page.PageTypeBTreeInterior)
	if _, err := left.Split(right); err != nil {
		t.Fatalf("Split: %v", err)
	}
	// mid = 3; right must contain entries 4 and 5 in order: child 104, then 105.
	wantChildren := []page.ID{104, 105}
	if int(right.Count()) != len(wantChildren) {
		t.Fatalf("right.Count() = %d, want %d", right.Count(), len(wantChildren))
	}
	for i, want := range wantChildren {
		_, got, err := right.GetInterior(uint16(i))
		if err != nil {
			t.Fatalf("GetInterior(%d): %v", i, err)
		}
		if got != want {
			t.Fatalf("right[%d] child = %d, want %d (duplicate separator order reversed)", i, got, want)
		}
	}
}

// Contract: replacing a separator on a full parent page with a larger key must
// split cleanly without losing or shifting parent coverage.
func TestIndexTree_AddLeafSeparatorReplaceOnFullParent(t *testing.T) {
	var nextID uint32 = 200
	tree := newTestIndexTree(t, &nextID)
	parent := NewBTreePage(page.PageTypeBTreeInterior)
	smallKey := []byte("aaaa")
	// Fill the parent until one more smallKey won't fit.
	leafCount := 1
	for {
		_, err := parent.InsertInteriorAt(parent.Count(), smallKey, page.ID(1000+leafCount))
		if errors.Is(err, page.ErrPageFull) {
			break
		}
		if err != nil {
			t.Fatalf("fill parent: %v", err)
		}
		leafCount++
	}
	// Create matching dummy leaves so tree.pages has leafCount entries.
	tree.pages = make([]indexPage, leafCount)
	for i := range leafCount {
		tree.pages[i] = indexPage{id: uint32(1000 + i), bp: NewBTreePage(page.PageTypeBTreeLeaf)}
	}
	tree.parents = []indexPage{{id: 199, bp: parent, firstLeaf: 0}}

	// Replace slot 2 (covering leafIdx 3) with a much larger separator so
	// InsertInteriorAt hits ErrPageFull and triggers splitParent.
	bigSep := make([]byte, 200)
	for i := range bigSep {
		bigSep[i] = 'b'
	}
	if err := tree.addLeafSeparator(bigSep, uint32(1003), 2, true); err != nil {
		t.Fatalf("addLeafSeparator(replace=true): %v", err)
	}
	// Verify parents still tile [0, leafCount) contiguously without overlap/gap.
	covered := 0
	for i, p := range tree.parents {
		if p.firstLeaf != covered {
			t.Fatalf("parent %d firstLeaf = %d, want %d", i, p.firstLeaf, covered)
		}
		covered = p.firstLeaf + int(p.bp.Count()) + 1
	}
	if covered != leafCount {
		t.Fatalf("parents cover %d leaves, want %d", covered, leafCount)
	}
}
