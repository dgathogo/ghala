package index

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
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
