package index

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"testing"

	"ghala.dev/internal/page"
)

func makeTextCursorKey(tri [3]byte, rid page.RowID) []byte {
	k := make([]byte, 1+3+page.RowIDSize)
	k[0] = 0
	copy(k[1:4], tri[:])
	binary.BigEndian.PutUint64(k[4:12], uint64(rid))
	return k
}

func collectCursorEntries(t *testing.T, tree *Tree, lo, hi []byte) []KeyEntry {
	t.Helper()
	var c PrefixCursor
	if err := tree.InitPrefixCursor(&c, lo, hi); err != nil {
		t.Fatalf("InitPrefixCursor: %v", err)
	}
	var out []KeyEntry
	for c.Valid() {
		out = append(out, KeyEntry{
			Key:   slices.Clone(c.Key()),
			RowID: c.RowID(),
		})
		if err := c.Next(); err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	return out
}

func TestPrefixCursor_ParityWithLookupRange(t *testing.T) {
	nextID := uint32(10)
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}
	tree := NewTree(1, alloc)

	// Empty tree.
	if got := collectCursorEntries(t, tree, []byte{0, 'a'}, []byte{0, 'b'}); len(got) != 0 {
		t.Fatalf("empty tree cursor returned %d entries", len(got))
	}
	// Nil tree.
	var nilTree *Tree
	if got := collectCursorEntries(t, nilTree, nil, nil); len(got) != 0 {
		t.Fatalf("nil tree cursor returned %d entries", len(got))
	}

	// Build multi-level tree across several trigram prefixes and RowIDs.
	tris := [][3]byte{
		{'a', 'a', 'a'},
		{'a', 'b', 'c'},
		{'j', 'a', 'z'},
		{'r', 'o', 'c'},
		{'z', 'z', 'z'},
	}
	var entries []BulkEntry
	for _, tri := range tris {
		for r := uint32(1); r <= 250; r++ {
			rid := page.NewRowID(page.ID(r/10+1), uint16(r%10))
			entries = append(entries, BulkEntry{
				Key:   makeTextCursorKey(tri, rid),
				RowID: rid,
			})
		}
	}
	tree, err := BuildTreeSorted(1, alloc, entries)
	if err != nil {
		t.Fatalf("BuildTreeSorted: %v", err)
	}
	if len(tree.pages) < 4 {
		t.Fatalf("expected multi-leaf tree, got %d leaves", len(tree.pages))
	}

	// Delete the entire middle leaf range so empty leaf holes are exercised.
	for r := uint32(1); r <= 250; r++ {
		rid := page.NewRowID(page.ID(r/10+1), uint16(r%10))
		if err := tree.Delete(makeTextCursorKey([3]byte{'a', 'b', 'c'}, rid)); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}

	ranges := []struct {
		name   string
		lo, hi []byte
	}{
		{"all_open", nil, nil},
		{"open_hi", []byte{0, 'j', 'a', 'z'}, nil},
		{"open_lo", nil, []byte{0, 'j', 'a', 'z'}},
		{"single_tri_aaa", []byte{0, 'a', 'a', 'a'}, []byte{0, 'a', 'a', 'b'}},
		{"deleted_hole_abc", []byte{0, 'a', 'b', 'c'}, []byte{0, 'a', 'b', 'd'}},
		{"single_tri_jaz", []byte{0, 'j', 'a', 'z'}, []byte{0, 'j', 'b', '0'}},
		{"inverted_empty", []byte{0, 'z'}, []byte{0, 'a'}},
		{"after_last", []byte{1, 0, 0, 0}, nil},
	}

	for _, tc := range ranges {
		t.Run(tc.name, func(t *testing.T) {
			want, err := tree.LookupRangeEntriesInto(nil, tc.lo, tc.hi, true, false)
			if err != nil {
				t.Fatalf("LookupRangeEntriesInto: %v", err)
			}
			got := collectCursorEntries(t, tree, tc.lo, tc.hi)
			if len(got) != len(want) {
				t.Fatalf("len(got) = %d, want %d", len(got), len(want))
			}
			for i := range want {
				if !bytes.Equal(got[i].Key, want[i].Key) || got[i].RowID != want[i].RowID {
					t.Fatalf("entry %d = (%x, %v), want (%x, %v)",
						i, got[i].Key, got[i].RowID, want[i].Key, want[i].RowID)
				}
			}
		})
	}
}

func TestPrefixCursor_SeekGallopCrossLeafAndRandomizedParity(t *testing.T) {
	nextID := uint32(100)
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}

	const total = 1800
	entries := make([]BulkEntry, total)
	tri := [3]byte{'m', 'i', 'x'}
	for i := range total {
		rid := page.NewRowID(page.ID(i*3/10+1), uint16((i*3)%10))
		entries[i] = BulkEntry{
			Key:   makeTextCursorKey(tri, rid),
			RowID: rid,
		}
	}
	tree, err := BuildTreeSorted(2, alloc, entries)
	if err != nil {
		t.Fatalf("BuildTreeSorted: %v", err)
	}
	if len(tree.pages) < 5 {
		t.Fatalf("expected >= 5 leaves, got %d", len(tree.pages))
	}

	lo := []byte{0, 'm', 'i', 'x'}
	hi := []byte{0, 'm', 'i', 'y'}
	all, err := tree.LookupRangeEntriesInto(nil, lo, hi, true, false)
	if err != nil {
		t.Fatalf("LookupRangeEntriesInto: %v", err)
	}

	var c PrefixCursor
	if err := tree.InitPrefixCursor(&c, lo, hi); err != nil {
		t.Fatalf("InitPrefixCursor: %v", err)
	}

	// Seeking to an already-passed target must be a no-op.
	firstRID := c.RowID()
	if err := c.Seek(makeTextCursorKey(tri, page.NewRowID(0, 0))); err != nil {
		t.Fatalf("Seek backward no-op: %v", err)
	}
	if !c.Valid() || c.RowID() != firstRID {
		t.Fatalf("Seek backward changed cursor to valid=%v rid=%v, want %v", c.Valid(), c.RowID(), firstRID)
	}

	// Step through random forward leaps spanning intra-leaf, adjacent-leaf, and multi-leaf jumps.
	rng := rand.New(rand.NewPCG(42, 7))
	idx := 0
	for idx < len(all)-1 {
		jump := 1 + rng.IntN(120)
		targetIdx := min(idx+jump, len(all)-1)
		targetKey := all[targetIdx].Key
		if err := c.Seek(targetKey); err != nil {
			t.Fatalf("Seek(%d): %v", targetIdx, err)
		}
		if !c.Valid() {
			t.Fatalf("Seek(%d) unexpectedly invalidated cursor", targetIdx)
		}
		if c.RowID() != all[targetIdx].RowID || !bytes.Equal(c.Key(), all[targetIdx].Key) {
			t.Fatalf("Seek(%d) landed on %v, want %v", targetIdx, c.RowID(), all[targetIdx].RowID)
		}
		// Advance once via Next() as well.
		if targetIdx+1 < len(all) {
			if err := c.Next(); err != nil {
				t.Fatalf("Next after Seek: %v", err)
			}
			if !c.Valid() || c.RowID() != all[targetIdx+1].RowID {
				t.Fatalf("Next after Seek landed on valid=%v %v, want %v",
					c.Valid(), c.RowID(), all[targetIdx+1].RowID)
			}
			idx = targetIdx + 1
		} else {
			break
		}
	}

	// Seeking past upper bound invalidates cursor cleanly.
	if err := c.Seek(hi); err != nil {
		t.Fatalf("Seek(hi): %v", err)
	}
	if c.Valid() {
		t.Fatalf("expected cursor to be invalid after Seek(hi), got key %x", c.Key())
	}
	// Seek on invalid cursor is a safe no-op.
	if err := c.Seek(lo); err != nil || c.Valid() {
		t.Fatalf("Seek on exhausted cursor: valid=%v err=%v", c.Valid(), err)
	}
}

func TestPrefixCursor_SeekEdgeCases(t *testing.T) {
	nextID := uint32(500)
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}

	// 1. Single-leaf Seek + Seek(nil) + duplicate key spanning leaves + cross-hole Seek.
	single := NewTree(10, alloc)
	tri := [3]byte{'a', 'b', 'c'}
	for i := uint32(1); i <= 6; i++ {
		rid := page.NewRowID(1, uint16(i))
		if err := single.Insert(makeTextCursorKey(tri, rid), rid); err != nil {
			t.Fatalf("single.Insert: %v", err)
		}
	}
	var cs PrefixCursor
	if err := single.InitPrefixCursor(&cs, nil, nil); err != nil {
		t.Fatalf("single.InitPrefixCursor: %v", err)
	}
	if err := cs.Seek(nil); err != nil || !cs.Valid() {
		t.Fatalf("Seek(nil) unexpected: valid=%v err=%v", cs.Valid(), err)
	}
	if err := cs.Seek(makeTextCursorKey(tri, page.NewRowID(1, 5))); err != nil {
		t.Fatalf("single.Seek(5): %v", err)
	}
	if !cs.Valid() || cs.RowID() != page.NewRowID(1, 5) {
		t.Fatalf("single.Seek(5) got valid=%v rid=%v", cs.Valid(), cs.RowID())
	}
	// Open hi: seeking past final entry invalidates cursor.
	if err := cs.Seek([]byte{1}); err != nil || cs.Valid() {
		t.Fatalf("single.Seek past end: valid=%v err=%v", cs.Valid(), err)
	}

	// 2. Multi-leaf tree with duplicate keys across leaves, empty middle leaf hole,
	// target between leaves exercising d > start clamp, and target < hi landing >= hi.
	var entries []BulkEntry
	dupKey := makeTextCursorKey([3]byte{'d', 'u', 'p'}, page.NewRowID(2, 1))
	for i := range 900 {
		if i >= 200 && i < 450 {
			entries = append(entries, BulkEntry{Key: slices.Clone(dupKey), RowID: page.NewRowID(page.ID(10+i), 1)})
			continue
		}
		rid := page.NewRowID(page.ID(i+1), 0)
		t3 := [3]byte{'h', byte('a' + i/300), byte('a' + (i/30)%10)}
		entries = append(entries, BulkEntry{Key: makeTextCursorKey(t3, rid), RowID: rid})
	}
	multi, err := BuildTreeSorted(11, alloc, entries)
	if err != nil {
		t.Fatalf("BuildTreeSorted: %v", err)
	}
	// Delete leaf 2 entries to create an empty hole.
	l2cnt := int(multi.pages[2].bp.Count())
	var delKeys [][]byte
	for j := range l2cnt {
		k, _, err := multi.pages[2].bp.GetLeaf(uint16(j))
		if err != nil {
			t.Fatalf("GetLeaf: %v", err)
		}
		delKeys = append(delKeys, slices.Clone(k))
	}
	for _, dk := range delKeys {
		_ = multi.Delete(dk)
	}

	var cm PrefixCursor
	hiBound := []byte{0, 'h', 'b', 'a'}
	if err := multi.InitPrefixCursor(&cm, []byte{0, 'd', 'u', 'p'}, hiBound); err != nil {
		t.Fatalf("InitPrefixCursor multi: %v", err)
	}
	// Seek across empty hole to first entry >= [0, 'h', 'a', 'a'] < hiBound.
	if err := cm.Seek([]byte{0, 'h', 'a', 'z', 0xFF}); err != nil {
		t.Fatalf("Seek cross-hole: %v", err)
	}
	// target < hiBound that lands on key >= hiBound invalidates cleanly.
	if err := cm.Seek([]byte{0, 'h', 'a', 'z', 0xFF, 0xFF}); err != nil {
		t.Fatalf("Seek landing >= hiBound: %v", err)
	}
	if err := cm.Seek([]byte{0, 'h', 'b', '0'}); err != nil {
		t.Fatalf("Seek near hiBound: %v", err)
	}
	if cm.Valid() {
		t.Fatalf("expected invalid after crossing hiBound %x, got %x", hiBound, cm.Key())
	}
}
