package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"ghala.dev/internal/page"
)

func TestIndexTree_BuildTreeSorted(t *testing.T) {
	for _, n := range []int{0, 1, 100, 10000, 30000} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			nextID := uint32(10)
			alloc := func() (uint32, error) {
				id := nextID
				nextID++
				return id, nil
			}
			entries := make([]BulkEntry, n)
			for i := range n {
				// Include duplicates (i/3) and variable lengths via suffix on every 5th key.
				var k []byte
				if i%5 == 0 {
					k = make([]byte, 24)
					binary.BigEndian.PutUint64(k, uint64(i/3)^0x8000000000000000)
					copy(k[8:], "0123456789abcdef")
				} else {
					k = make([]byte, 8)
					binary.BigEndian.PutUint64(k, uint64(i/3)^0x8000000000000000)
				}
				entries[i] = BulkEntry{
					Key:   k,
					RowID: page.RowID(i + 1),
				}
			}
			// Keep entries sorted in byte order (since i%5==0 keys with longer length come after 8-byte keys of same keyGroup, sort explicitly).
			for i := 1; i < len(entries); i++ {
				if bytes.Compare(entries[i-1].Key, entries[i].Key) > 0 {
					// Swap local group so entries remain sorted for all key lengths.
					j := i
					for j > 0 && bytes.Compare(entries[j-1].Key, entries[j].Key) > 0 {
						entries[j-1], entries[j] = entries[j], entries[j-1]
						j--
					}
				}
			}

			tree, err := BuildTreeSorted(5, alloc, entries)
			if err != nil {
				t.Fatalf("BuildTreeSorted(%d): %v", n, err)
			}
			if err := tree.Verify(); err != nil {
				t.Fatalf("tree.Verify(): %v", err)
			}

			// Every page must be marked dirty for WAL DDL framing & checkpointing.
			wantPages := tree.PageIDs()
			dirty := tree.DirtyPageIDs()
			if len(dirty) != len(wantPages) {
				t.Fatalf("dirty pages = %d, want %d", len(dirty), len(wantPages))
			}

			// Verify Flush -> LoadTree round-trip preserves exact structure & contents.
			disk := make(map[uint32][]byte, len(wantPages))
			if err := tree.Flush(func(pid uint32, buf []byte) error {
				cp := make([]byte, len(buf))
				copy(cp, buf)
				disk[pid] = cp
				return nil
			}); err != nil {
				t.Fatalf("Flush: %v", err)
			}
			loaded, err := LoadTree(tree.HeadID(), func(pid uint32, buf []byte) error {
				src, ok := disk[pid]
				if !ok {
					return fmt.Errorf("missing page %d", pid)
				}
				copy(buf, src)
				return nil
			}, alloc)
			if err != nil {
				t.Fatalf("LoadTree: %v", err)
			}
			if err := loaded.Verify(); err != nil {
				t.Fatalf("loaded.Verify(): %v", err)
			}

			gotCount := 0
			if err := loaded.VisitEntries(func(k []byte, rid page.RowID) error {
				if gotCount >= len(entries) {
					return fmt.Errorf("too many entries: %d", gotCount)
				}
				if !bytes.Equal(k, entries[gotCount].Key) || rid != entries[gotCount].RowID {
					return fmt.Errorf("entry %d mismatch", gotCount)
				}
				gotCount++
				return nil
			}); err != nil {
				t.Fatalf("VisitEntries: %v", err)
			}
			if gotCount != n {
				t.Fatalf("VisitEntries count = %d, want %d", gotCount, n)
			}

			// Mutate post-load (Insert + LookupAll) to verify split/descent paths remain intact.
			probeKey := make([]byte, 8)
			binary.BigEndian.PutUint64(probeKey, uint64(999999)^0x8000000000000000)
			if err := loaded.Insert(probeKey, page.RowID(999999)); err != nil {
				t.Fatalf("post-bulk Insert: %v", err)
			}
			if err := loaded.Verify(); err != nil {
				t.Fatalf("Verify after Insert: %v", err)
			}
			ids, err := loaded.LookupAll(probeKey)
			if err != nil || len(ids) != 1 || ids[0] != page.RowID(999999) {
				t.Fatalf("LookupAll probeKey = (%v, %v), want [999999]", ids, err)
			}
		})
	}
}

func TestIndexTree_BuildTreeSorted_MultiLevelAndBorrow(t *testing.T) {
	// Wide 300-byte keys force many leaves (~25 entries/leaf) so leaf parents fill (~25 entries/parent):
	// - 1,500 entries (~60 leaves, ~3 parents) -> height 3 (root != nil)
	// - 20,000 entries (~800 leaves, ~32 parents -> multiple upper levels) -> height 4 (upperLevels != nil)
	for _, tc := range []struct {
		name      string
		n         int
		wantRoot  bool
		wantUpper bool
	}{
		{name: "height3_root", n: 1500, wantRoot: true, wantUpper: false},
		{name: "height4_upper_levels", n: 20000, wantRoot: true, wantUpper: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nextID := uint32(100)
			alloc := func() (uint32, error) {
				id := nextID
				nextID++
				return id, nil
			}
			pad := make([]byte, 292)
			for i := range pad {
				pad[i] = byte('a' + (i % 26))
			}
			entries := make([]BulkEntry, tc.n)
			for i := range tc.n {
				k := make([]byte, 300)
				binary.BigEndian.PutUint64(k[:8], uint64(i)^0x8000000000000000)
				copy(k[8:], pad)
				entries[i] = BulkEntry{Key: k, RowID: page.RowID(i + 1)}
			}

			tree, err := BuildTreeSorted(99, alloc, entries)
			if err != nil {
				t.Fatalf("BuildTreeSorted: %v", err)
			}
			if (tree.root != nil) != tc.wantRoot {
				t.Fatalf("root!=nil is %v, want %v (leaves=%d parents=%d upper=%d)",
					tree.root != nil, tc.wantRoot, len(tree.pages), len(tree.parents), len(tree.upperLevels))
			}
			if (len(tree.upperLevels) > 0) != tc.wantUpper {
				t.Fatalf("upperLevels>0 is %v, want %v (leaves=%d parents=%d upper=%d)",
					len(tree.upperLevels) > 0, tc.wantUpper, len(tree.pages), len(tree.parents), len(tree.upperLevels))
			}
			if err := tree.Verify(); err != nil {
				t.Fatalf("tree.Verify(): %v", err)
			}

			disk := make(map[uint32][]byte)
			if err := tree.Flush(func(pid uint32, buf []byte) error {
				cp := make([]byte, len(buf))
				copy(cp, buf)
				disk[pid] = cp
				return nil
			}); err != nil {
				t.Fatalf("Flush: %v", err)
			}
			loaded, err := LoadTree(tree.HeadID(), func(pid uint32, buf []byte) error {
				copy(buf, disk[pid])
				return nil
			}, alloc)
			if err != nil {
				t.Fatalf("LoadTree: %v", err)
			}
			if err := loaded.Verify(); err != nil {
				t.Fatalf("loaded.Verify(): %v", err)
			}

			lo := entries[tc.n/2].Key
			hi := entries[tc.n/2+10].Key
			ids, err := loaded.LookupRange(lo, hi, true, true)
			if err != nil || len(ids) != 11 {
				t.Fatalf("LookupRange len = %d (err=%v), want 11", len(ids), err)
			}

			extra := make([]byte, 300)
			binary.BigEndian.PutUint64(extra[:8], uint64(tc.n+100)^0x8000000000000000)
			copy(extra[8:], pad)
			if err := loaded.Insert(extra, page.RowID(tc.n+101)); err != nil {
				t.Fatalf("post-load Insert: %v", err)
			}
			if err := loaded.Verify(); err != nil {
				t.Fatalf("loaded.Verify after Insert: %v", err)
			}
		})
	}
}

func TestIndexTree_SortedBatchOperations(t *testing.T) {
	makeAlloc := func(start uint32) func() (uint32, error) {
		next := start
		return func() (uint32, error) {
			id := next
			next++
			return id, nil
		}
	}
	makeKey := func(v int) []byte {
		k := make([]byte, 32)
		binary.BigEndian.PutUint64(k[:8], uint64(v)^0x8000000000000000)
		copy(k[8:], "0123456789abcdef01234567")
		return k
	}

	t.Run("IsFreshEmpty and ReplaceFromSorted dirty tracking", func(t *testing.T) {
		tree := NewTree(5, makeAlloc(10))
		if !tree.IsFreshEmpty() {
			t.Fatal("new tree must report IsFreshEmpty=true")
		}

		entries := make([]BulkEntry, 600)
		for i := range entries {
			entries[i] = BulkEntry{Key: makeKey(i * 2), RowID: page.RowID(i + 1)}
		}
		if err := tree.InsertSorted(entries); err != nil {
			t.Fatalf("InsertSorted on fresh empty: %v", err)
		}
		if tree.IsFreshEmpty() {
			t.Fatal("populated tree must report IsFreshEmpty=false")
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify: %v", err)
		}

		wantPages := tree.PageIDs()
		if len(wantPages) <= 1 {
			t.Fatalf("expected multi-page tree, got %d pages", len(wantPages))
		}
		dirty := tree.DirtyPageIDs()
		cpDirty := tree.CheckpointDirtyPageIDs()
		if len(dirty) != len(wantPages) || len(cpDirty) != len(wantPages) {
			t.Fatalf("dirty=%d cpDirty=%d, want %d", len(dirty), len(cpDirty), len(wantPages))
		}

		// Clearing a multi-page tree must NOT report IsFreshEmpty (retired pages exist).
		if err := tree.Clear(); err != nil {
			t.Fatalf("Clear: %v", err)
		}
		if tree.IsFreshEmpty() {
			t.Fatal("cleared multi-page tree must report IsFreshEmpty=false")
		}
		if err := tree.ReplaceFromSorted(entries[:20]); err == nil {
			t.Fatal("expected ReplaceFromSorted to refuse non-fresh tree")
		}
	})

	t.Run("InsertSorted DeleteSorted DeleteEntrySorted on populated multi-leaf tree", func(t *testing.T) {
		tree := NewTree(5, makeAlloc(20))

		// Seed initial 400 keys via InsertSorted (fresh-empty bulk build).
		seed := make([]BulkEntry, 400)
		for i := range seed {
			seed[i] = BulkEntry{Key: makeKey(i * 4), RowID: page.RowID(i + 1)}
		}
		if err := tree.InsertSorted(seed); err != nil {
			t.Fatalf("seed InsertSorted: %v", err)
		}

		// Interleave odd keys + duplicates via InsertSorted (strictly ascending key order).
		more := make([]BulkEntry, 0, 450)
		for i := range 400 {
			if i%20 == 0 {
				// Duplicate key with second RowID (4*i <= 4*i+2).
				more = append(more, BulkEntry{Key: makeKey(i * 4), RowID: page.RowID(2000 + i)})
			}
			more = append(more, BulkEntry{Key: makeKey(i*4 + 2), RowID: page.RowID(1000 + i)})
		}
		if err := tree.InsertSorted(more); err != nil {
			t.Fatalf("populated InsertSorted: %v", err)
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify after populated InsertSorted: %v", err)
		}

		// DeleteEntrySorted removes ONLY the targeted duplicate RowID, leaving sibling intact.
		var delEntries []BulkEntry
		for i := 0; i < 400; i += 20 {
			delEntries = append(delEntries, BulkEntry{
				Key:   makeKey(i * 4),
				RowID: page.RowID(2000 + i),
			})
		}
		if err := tree.DeleteEntrySorted(delEntries); err != nil {
			t.Fatalf("DeleteEntrySorted: %v", err)
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify after DeleteEntrySorted: %v", err)
		}
		for i := 0; i < 400; i += 20 {
			ids, lerr := tree.LookupAll(makeKey(i * 4))
			if lerr != nil || len(ids) != 1 || ids[0] != page.RowID(i+1) {
				t.Fatalf("LookupAll(%d) = (%v, %v), want [%d]", i*4, ids, lerr, i+1)
			}
		}

		// DeleteSorted removes every odd key batch cleanly across multiple leaves.
		delKeys := make([][]byte, 400)
		for i := range delKeys {
			delKeys[i] = makeKey(i*4 + 2)
		}
		if err := tree.DeleteSorted(delKeys); err != nil {
			t.Fatalf("DeleteSorted: %v", err)
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify after DeleteSorted: %v", err)
		}
		if tree.Count() != 400 {
			t.Fatalf("Count after DeleteSorted = %d, want 400", tree.Count())
		}
	})

	t.Run("post-delete leaf boundary gap does not violate interior separator", func(t *testing.T) {
		tree := NewTree(5, makeAlloc(20))
		// Build a multi-leaf tree where each leaf has >= 10 keys.
		seed := make([]BulkEntry, 1200)
		for i := range seed {
			seed[i] = BulkEntry{Key: makeKey(i * 10), RowID: page.RowID(i + 1)}
		}
		if err := tree.InsertSorted(seed); err != nil {
			t.Fatalf("seed InsertSorted: %v", err)
		}
		if len(tree.pages) < 3 || len(tree.parents) == 0 {
			t.Fatalf(
				"expected multi-leaf tree with parents, got pages=%d parents=%d",
				len(tree.pages), len(tree.parents),
			)
		}
		// Delete first key of leaf 1 (the separator key held in parents[0]).
		sepKey, _, err := tree.pages[1].bp.GetLeaf(0)
		if err != nil {
			t.Fatalf("GetLeaf(1,0): %v", err)
		}
		sepKeyCopy := append([]byte(nil), sepKey...)
		if err := tree.Delete(sepKeyCopy); err != nil {
			t.Fatalf("Delete sepKey: %v", err)
		}

		// Now insert a key strictly less than leaf 0's end (sets leafHint = 0),
		// followed by keys sitting between sepKey (excluded) and leaf 1's new first key.
		// Decode key numeric base from seed pattern and insert +1/+2 just past sepKey.
		leaf0Last, _, err := tree.pages[0].bp.GetLeaf(tree.pages[0].bp.Count() - 1)
		if err != nil {
			t.Fatalf("GetLeaf(0,last): %v", err)
		}
		batch := []BulkEntry{
			{Key: append([]byte(nil), leaf0Last...), RowID: page.RowID(9001)},
			{Key: sepKeyCopy, RowID: page.RowID(9002)},
		}
		// Also insert an interior key right at sepKey with modified last byte +1 before nextFirst.
		gapKey := append([]byte(nil), sepKeyCopy...)
		gapKey[len(gapKey)-1]++
		batch = append(batch, BulkEntry{Key: gapKey, RowID: page.RowID(9003)})

		if err := tree.InsertSorted(batch); err != nil {
			t.Fatalf("InsertSorted across gap: %v", err)
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify after gap InsertSorted: %v", err)
		}
		// Deleting gapKey via DeleteSorted / DeleteEntrySorted must leave zero ghost entries.
		if err := tree.Delete(gapKey); err != nil {
			t.Fatalf("Delete(gapKey): %v", err)
		}
		if ids, lerr := tree.LookupAll(gapKey); lerr != nil || len(ids) != 0 {
			t.Fatalf("ghost gapKey remained after Delete: ids=%v err=%v", ids, lerr)
		}
		if err := tree.Verify(); err != nil {
			t.Fatalf("Verify after Delete(gapKey): %v", err)
		}
	})

	t.Run("oversized and wide keys and mid-build alloc failure never leak or corrupt", func(t *testing.T) {
		var allocatedCount int
		failingAlloc := func(limit int) func() (uint32, error) {
			next := uint32(100)
			return func() (uint32, error) {
				if allocatedCount >= limit {
					return 0, errors.New("injected alloc failure")
				}
				allocatedCount++
				id := next
				next++
				return id, nil
			}
		}

		// 1. Oversized key fails BEFORE allocating any page.
		treeOver := NewTree(1, failingAlloc(100))
		treeOver.pages[0].bp.SetPageLSN(77)
		entriesOver := make([]BulkEntry, 20)
		for i := range 19 {
			entriesOver[i] = BulkEntry{Key: makeKey(i), RowID: page.RowID(i + 1)}
		}
		big := make([]byte, page.MaxRowSize)
		big[0] = 'z'
		entriesOver[19] = BulkEntry{Key: big, RowID: page.RowID(20)}
		if err := treeOver.ReplaceFromSorted(entriesOver); !errors.Is(err, page.ErrRowTooLarge) {
			t.Fatalf("expected ErrRowTooLarge, got %v", err)
		}
		if allocatedCount != 0 {
			t.Fatalf("oversized key pre-check leaked %d alloc calls", allocatedCount)
		}

		// 2. Alloc failure mid-ReplaceFromSorted retains allocated pages in retired (no leaked IDs) & preserves PageLSN.
		allocatedCount = 0
		treeFail := NewTree(2, failingAlloc(2))
		treeFail.pages[0].bp.SetPageLSN(55)
		wide := make([]BulkEntry, 20)
		for i := range 20 {
			k := make([]byte, 3000)
			k[0] = byte('a' + i)
			wide[i] = BulkEntry{Key: k, RowID: page.RowID(i + 1)}
		}
		if err := treeFail.ReplaceFromSorted(wide); err == nil {
			t.Fatal("expected alloc failure")
		}
		if ids := treeFail.PageIDs(); len(ids) != 1+allocatedCount {
			t.Fatalf("PageIDs() = %d, want 1+%d (no leaked pages)", len(ids), allocatedCount)
		}
		if treeFail.pages[0].bp.PageLSN() != 55 {
			t.Fatalf("PageLSN lost on failed ReplaceFromSorted: got %d", treeFail.pages[0].bp.PageLSN())
		}

		// 3. Odd count of 4100-byte keys (exceeds 2-per-page B+Tree node invariant) fails loudly
		// without creating an empty parent page, while 2800-byte multi-parent keys succeed.
		treeTooWide := NewTree(3, makeAlloc(500))
		wide17 := make([]BulkEntry, 17)
		for i := range 17 {
			k := make([]byte, 4100)
			k[0] = byte('a' + i)
			wide17[i] = BulkEntry{Key: k, RowID: page.RowID(i + 1)}
		}
		if err := treeTooWide.InsertSorted(wide17); err == nil {
			t.Fatal("expected error for 4100-byte keys that cannot fit 2 entries per split page")
		}
		if _, err := BuildTreeSorted(4, makeAlloc(600), wide17); !errors.Is(err, page.ErrRowTooLarge) {
			t.Fatalf("expected ErrRowTooLarge for 4100-byte BuildTreeSorted, got %v", err)
		}

		treeOddMulti := NewTree(5, makeAlloc(700))
		odd2800 := make([]BulkEntry, 17)
		for i := range 17 {
			k := make([]byte, 2800)
			k[0] = byte('a' + i)
			odd2800[i] = BulkEntry{Key: k, RowID: page.RowID(i + 1)}
		}
		if err := treeOddMulti.InsertSorted(odd2800); err != nil {
			t.Fatalf("InsertSorted odd2800: %v", err)
		}
		if err := treeOddMulti.Verify(); err != nil {
			t.Fatalf("Verify odd2800: %v", err)
		}
	})
}
