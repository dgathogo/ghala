package btree

import (
	"bytes"
	"encoding/binary"
	"testing"

	"ghala.dev/internal/pager"
)

func makeSeqIndexKey(k int64) []byte {
	var buf [9]byte
	buf[0] = 0x01 // non-null int tag
	binary.BigEndian.PutUint64(buf[1:], uint64(k)^(1<<63))
	return buf[:]
}

func makePaddedIndexKey(k int64, totalLen int) []byte {
	b := make([]byte, totalLen)
	copy(b, makeSeqIndexKey(k))
	return b
}

func TestTableAndIndex_RightmostAppendHighFillFactorAndMaxCellSafety(t *testing.T) {
	ctx := t.Context()

	// 1. Sequential 100B rows: 2,000 rows should pack tightly (>= 85% average fill, <= 36 leaves).
	p := openMemPager(t, false, 0)
	var tbl Table
	var idx Index
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		idx, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		row := bytes.Repeat([]byte("R"), 100)
		for k := int64(1); k <= 2000; k++ {
			if err := tbl.Insert(ctx, rw, k, row); err != nil {
				return err
			}
			if err := idx.Insert(ctx, rw, makeSeqIndexKey(k), false, k, row[:40]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("sequential insert: %v", err)
	}

	if err := p.View(ctx, func(r *pager.ReadTx) error {
		_, tStats, err := Verify(ctx, r, tbl.Root, VerifyOptions{})
		if err != nil {
			t.Fatalf("Verify table: %v", err)
		}
		if tStats.Entries != 2000 {
			t.Fatalf("table entries = %d, want 2000", tStats.Entries)
		}
		// 2000 * (100+13) = 226KB -> at 85%+ fill factor inside 8160B payload, <= 35 leaf pages
		// (vs ~58+ leaf pages under 50/50 split).
		if tStats.LeafPages > 35 {
			t.Fatalf("sequential table LeafPages = %d, want <= 35 (fill factor < 85%%)", tStats.LeafPages)
		}

		_, iStats, err := Verify(ctx, r, idx.Root, VerifyOptions{CheckUniqueKeys: true})
		if err != nil {
			t.Fatalf("Verify index: %v", err)
		}
		if iStats.Entries != 2000 {
			t.Fatalf("index entries = %d, want 2000", iStats.Entries)
		}
		// 2000 * (9 + 40 + 15) = 128KB -> at 85%+ fill factor, <= 21 leaf pages (vs ~33+ under 50/50).
		if iStats.LeafPages > 21 {
			t.Fatalf("sequential index LeafPages = %d, want <= 21 (fill factor < 85%%)", iStats.LeafPages)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Sequential MaxInlineCellSize (1900B) rows and large index keys must never overflow wLeft.
	pMax := openMemPager(t, false, 0)
	var tblMax Table
	var idxMax Index
	if err := pMax.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tblMax, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		idxMax, err = CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		maxRow := make([]byte, MaxInlineCellSize)
		maxKey := make([]byte, 512)
		maxInc := make([]byte, 1200)
		for k := int64(1); k <= 200; k++ {
			maxRow[0] = byte(k)
			if err := tblMax.Insert(ctx, rw, k, maxRow); err != nil {
				return err
			}
			binary.BigEndian.PutUint64(maxKey[1:], uint64(k)^(1<<63))
			maxKey[0] = 0x01
			if err := idxMax.Insert(ctx, rw, maxKey, false, k, maxInc); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("max-cell sequential insert: %v", err)
	}
	if err := pMax.View(ctx, func(r *pager.ReadTx) error {
		if _, st, err := Verify(ctx, r, tblMax.Root, VerifyOptions{}); err != nil || st.Entries != 200 {
			t.Fatalf("Verify maxRow table = (%+v, %v)", st, err)
		}
		if _, st, err := Verify(ctx, r, idxMax.Root, VerifyOptions{}); err != nil || st.Entries != 200 {
			t.Fatalf("Verify maxKey index = (%+v, %v)", st, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Reverse inserts and Put replacements must continue splitting safely without overflow.
	pRev := openMemPager(t, false, 0)
	var tblRev Table
	if err := pRev.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tblRev, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		small := bytes.Repeat([]byte("s"), 60)
		big := bytes.Repeat([]byte("B"), 1800)
		for k := int64(300); k >= 1; k-- {
			if err := tblRev.Insert(ctx, rw, k, small); err != nil {
				return err
			}
		}
		for k := int64(1); k <= 300; k += 2 {
			if err := tblRev.Put(ctx, rw, k, big); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("reverse+Put: %v", err)
	}
	if err := pRev.View(ctx, func(r *pager.ReadTx) error {
		if _, st, err := Verify(ctx, r, tblRev.Root, VerifyOptions{}); err != nil || st.Entries != 300 {
			t.Fatalf("Verify rev table = (%+v, %v)", st, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTableAndIndex_RightmostTailDeleteAndEagerMerge(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	var idx Index
	row := bytes.Repeat([]byte("M"), 1800) // ~4 cells fit per 8160B leaf
	inc := bytes.Repeat([]byte("I"), 1800)

	// Insert 10 rows sequentially: leaf 1 has 4 rows (1..4), leaf 2 has 4 rows (5..8), leaf 3 has 2 rows (9..10).
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		idx, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		for k := int64(1); k <= 10; k++ {
			if err := tbl.Insert(ctx, rw, k, row); err != nil {
				return err
			}
			if err := idx.Insert(ctx, rw, makePaddedIndexKey(k, 40), false, k, inc); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Delete 1 cell from rightmost leaf (key 10): leaves key 9 (~22% fill on rightmost leaf).
	// Left sibling (leaf 2) is ~90% full and MUST NOT be borrowed down to 50/50.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if ok, err := tbl.Delete(ctx, rw, 10); err != nil || !ok {
			t.Fatalf("tbl.Delete(10) = (%v, %v)", ok, err)
		}
		if ok, err := idx.Delete(ctx, rw, makePaddedIndexKey(10, 40), false, 10); err != nil || !ok {
			t.Fatalf("idx.Delete(10) = (%v, %v)", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := p.View(ctx, func(r *pager.ReadTx) error {
		cur, err := tbl.OpenCursor(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := cur.Last(ctx)
		if err != nil || !ok {
			t.Fatalf("Last = (%v, %v)", ok, err)
		}
		cellCount := cur.leafHdr.cellCount
		_ = cur.Close()
		if cellCount != 1 {
			t.Fatalf("rightmost leaf after 1 delete has %d cells, want 1 (left sibling must not borrow)", cellCount)
		}

		if _, st, err := Verify(ctx, r, tbl.Root, VerifyOptions{}); err != nil || st.LeafPages != 3 {
			t.Fatalf("table stats after tail delete = (%+v, %v)", st, err)
		}
		if _, st, err := Verify(ctx, r, idx.Root, VerifyOptions{CheckUniqueKeys: true}); err != nil ||
			st.LeafPages != 3 {
			t.Fatalf("index stats after tail delete = (%+v, %v)", st, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Deleting key 9 empties the rightmost leaf -> must merge/free it down to 2 leaves.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if ok, err := tbl.Delete(ctx, rw, 9); err != nil || !ok {
			t.Fatalf("tbl.Delete(9) = (%v, %v)", ok, err)
		}
		if ok, err := idx.Delete(ctx, rw, makePaddedIndexKey(9, 40), false, 9); err != nil || !ok {
			t.Fatalf("idx.Delete(9) = (%v, %v)", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.View(ctx, func(r *pager.ReadTx) error {
		if _, st, err := Verify(ctx, r, tbl.Root, VerifyOptions{}); err != nil || st.LeafPages != 2 {
			t.Fatalf("table leaves after empty tail delete = %d (err=%v), want 2", st.LeafPages, err)
		}
		if _, st, err := Verify(ctx, r, idx.Root, VerifyOptions{CheckUniqueKeys: true}); err != nil ||
			st.LeafPages != 2 {
			t.Fatalf("index leaves after empty tail delete = %d (err=%v), want 2", st.LeafPages, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Eager delete merge: build 3 full leaves of 7 cells each (~96%), then delete 4 cells
	// from L1 (3 left = 41.2% >= 40%) and 4 cells from L2 (3 left = 41.2% >= 40%).
	// Combined 82.4% <= 85% eagerly merges L1+L2 without waiting for <40%.
	p2 := openMemPager(t, false, 0)
	var tbl2 Table
	var idx2 Index
	cRow := bytes.Repeat([]byte("C"), 1100) // ~1120B cell -> 7/leaf (7840B), 3 cells = 3360B (41.2% >= 40%)
	cInc := bytes.Repeat([]byte("c"), 1100)
	if err := p2.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl2, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		idx2, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		for k := int64(1); k <= 21; k++ {
			if err := tbl2.Insert(ctx, rw, k, cRow); err != nil {
				return err
			}
			if err := idx2.Insert(ctx, rw, makePaddedIndexKey(k, 40), false, k, cInc); err != nil {
				return err
			}
		}
		// 3 leaves: L1(1..7), L2(8..14), L3(15..21).
		// Delete 4 from L1 (1..4 -> 3 left, 41.2% >= 40%) and 4 from L2 (8..11 -> 3 left, 41.2% >= 40%).
		for _, k := range []int64{1, 2, 3, 4, 8, 9, 10, 11} {
			if ok, err := tbl2.Delete(ctx, rw, k); err != nil || !ok {
				t.Fatalf("tbl2.Delete(%d) = (%v, %v)", k, ok, err)
			}
			if ok, err := idx2.Delete(ctx, rw, makePaddedIndexKey(k, 40), false, k); err != nil || !ok {
				t.Fatalf("idx2.Delete(%d) = (%v, %v)", k, ok, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p2.View(ctx, func(r *pager.ReadTx) error {
		if _, st, err := Verify(ctx, r, tbl2.Root, VerifyOptions{}); err != nil || st.LeafPages > 2 {
			t.Fatalf("eager merge table leaves = %d (err=%v), want <= 2", st.LeafPages, err)
		}
		if _, st, err := Verify(ctx, r, idx2.Root, VerifyOptions{CheckUniqueKeys: true}); err != nil ||
			st.LeafPages > 2 {
			t.Fatalf("eager merge index leaves = %d (err=%v), want <= 2", st.LeafPages, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
