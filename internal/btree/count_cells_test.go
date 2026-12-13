package btree

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func countTableViaCursor(t *testing.T, ctx context.Context, r pager.PageReader, tbl Table) int64 {
	t.Helper()
	cur, err := tbl.OpenCursor(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cur.Close() }()
	var count int64
	ok, err := cur.First(ctx)
	for err == nil && ok {
		count++
		ok, err = cur.Next(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func countIndexViaCursor(t *testing.T, ctx context.Context, r pager.PageReader, idx Index) int64 {
	t.Helper()
	cur, err := idx.OpenCursor(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cur.Close() }()
	var count int64
	ok, err := cur.First(ctx)
	for err == nil && ok {
		count++
		ok, err = cur.Next(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func makeTestIndexKey(k int64) []byte {
	buf := make([]byte, 9)
	buf[0] = 0x01
	binary.BigEndian.PutUint64(buf[1:], uint64(k)^uint64(1<<63))
	return buf
}

func TestCountCells_TableAndIndexAccuracyAndLifecycle(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	var uniqIdx, dupIdx Index
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		uniqIdx, err = CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		dupIdx, err = CreateIndex(ctx, rw, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	assertCounts := func(want int64) {
		t.Helper()
		if err := p.View(ctx, func(rtx *pager.ReadTx) error {
			tc, err := tbl.CountCells(ctx, rtx)
			if err != nil {
				return err
			}
			uc, err := uniqIdx.CountCells(ctx, rtx)
			if err != nil {
				return err
			}
			dc, err := dupIdx.CountCells(ctx, rtx)
			if err != nil {
				return err
			}
			if tc != want || uc != want || dc != want {
				t.Fatalf("CountCells = (table:%d, uniq:%d, dup:%d), want %d", tc, uc, dc, want)
			}
			if rtx.PinnedCount() != 0 {
				t.Fatalf("PinnedCount = %d after CountCells", rtx.PinnedCount())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Empty table and empty indexes -> 0.
	assertCounts(0)

	// 2. Single-leaf 5 rows.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		for i := int64(1); i <= 5; i++ {
			if err := tbl.Put(ctx, rw, i, makeRowPayload(i, 40)); err != nil {
				return err
			}
			if err := uniqIdx.Insert(ctx, rw, makeTestIndexKey(i), false, i, nil); err != nil {
				return err
			}
			if err := dupIdx.Insert(ctx, rw, makeTestIndexKey(i%2), false, i, nil); err != nil {
				return err
			}
		}
		assertPinnedZero(t, rw)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertCounts(5)

	// 3. Multi-level trees (~1500 rows) + deletes + reinserts + savepoint rollback.
	const n = 1500
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		for i := int64(6); i <= n; i++ {
			if err := tbl.Put(ctx, rw, i, makeRowPayload(i, 180)); err != nil {
				return err
			}
			if err := uniqIdx.Insert(ctx, rw, makeTestIndexKey(i), i%11 == 0, i, nil); err != nil {
				return err
			}
			if err := dupIdx.Insert(ctx, rw, makeTestIndexKey(i%7), i%11 == 0, i, nil); err != nil {
				return err
			}
		}
		for i := int64(10); i <= 400; i += 3 {
			if _, err := tbl.Delete(ctx, rw, i); err != nil {
				return err
			}
			hasNull := i%11 == 0
			if _, err := uniqIdx.Delete(ctx, rw, makeTestIndexKey(i), hasNull, i); err != nil {
				return err
			}
			if _, err := dupIdx.Delete(ctx, rw, makeTestIndexKey(i%7), hasNull, i); err != nil {
				return err
			}
		}

		// Live uncommitted CountCells before savepoint + after savepoint rollback!
		liveBefore, err := tbl.CountCells(ctx, rw)
		if err != nil {
			return err
		}
		if err := rw.Savepoint(ctx, "sp"); err != nil {
			return err
		}
		for i := int64(2000); i < 2010; i++ {
			if err := tbl.Put(ctx, rw, i, makeRowPayload(i, 100)); err != nil {
				return err
			}
		}
		liveDuring, err := tbl.CountCells(ctx, rw)
		if err != nil {
			return err
		}
		if liveDuring != liveBefore+10 {
			t.Fatalf("uncommitted CountCells = %d, want %d", liveDuring, liveBefore+10)
		}
		if err := rw.RollbackTo(ctx, "sp"); err != nil {
			return err
		}
		liveAfter, err := tbl.CountCells(ctx, rw)
		if err != nil {
			return err
		}
		if liveAfter != liveBefore {
			t.Fatalf("post-rollback CountCells = %d, want %d", liveAfter, liveBefore)
		}
		assertPinnedZero(t, rw)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		want := countTableViaCursor(t, ctx, rtx, tbl)
		wantU := countIndexViaCursor(t, ctx, rtx, uniqIdx)
		wantD := countIndexViaCursor(t, ctx, rtx, dupIdx)
		if want != wantU || want != wantD {
			t.Fatalf("cursor mismatch: %d / %d / %d", want, wantU, wantD)
		}
		got, err := tbl.CountCells(ctx, rtx)
		if err != nil || got != want {
			t.Fatalf("Table.CountCells = (%d, %v), want %d", got, err, want)
		}
		gotU, err := uniqIdx.CountCells(ctx, rtx)
		if err != nil || gotU != wantU {
			t.Fatalf("uniq Index.CountCells = (%d, %v), want %d", gotU, err, wantU)
		}
		gotD, err := dupIdx.CountCells(ctx, rtx)
		if err != nil || gotD != wantD {
			t.Fatalf("dup Index.CountCells = (%d, %v), want %d", gotD, err, wantD)
		}

		// Zero-allocation check on warm leaf scan.
		tblAllocs := testing.AllocsPerRun(5, func() {
			c, err := tbl.CountCells(ctx, rtx)
			if err != nil || c != want {
				t.Fatalf("alloc CountCells err=%v c=%d", err, c)
			}
		})
		idxAllocs := testing.AllocsPerRun(5, func() {
			c, err := dupIdx.CountCells(ctx, rtx)
			if err != nil || c != wantD {
				t.Fatalf("alloc Index.CountCells err=%v c=%d", err, c)
			}
		})
		if tblAllocs != 0 || idxAllocs != 0 {
			t.Fatalf("expected 0 allocs for CountCells, got tbl=%.1f idx=%.1f", tblAllocs, idxAllocs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCountCells_CorruptionAndErrors(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	var idx Index
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		idx, err = CreateIndex(ctx, rw, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Nil reader / invalid root / canceled context.
	if _, err := tbl.CountCells(ctx, nil); err == nil {
		t.Fatal("expected error for nil reader")
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := (Table{Root: page.SuperblockPageID}).CountCells(ctx, rtx); err == nil {
			t.Fatal("expected error for root 0")
		}
		if _, err := (Index{Root: page.ID(999999)}).CountCells(ctx, rtx); err == nil {
			t.Fatal("expected error for out-of-range root")
		}
		cCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := tbl.CountCells(cCtx, rtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled table err = %v, want context.Canceled", err)
		}
		if _, err := idx.CountCells(cCtx, rtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled index err = %v, want context.Canceled", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Build corrupt leaf chains for both Table and Index:
	// 1. Self-loop / 2-leaf cycle (A -> B -> A)
	// 2. Broken PrevLeaf back-link (non-leftmost leaf has auxID1 != prevID)
	// 3. Non-zero PrevLeaf on leftmost leaf
	// 4. Empty non-root leaf (cellCount == 0 with root != leaf)
	// 5. Empty root leaf with auxID2 != 0
	// 6. Wrong kind inside leaf chain
	payloadLen := p.UsableSize() - page.EnvelopeSize
	corruptHeader := func(rw pager.PageReadWriter, id page.ID, fn func(*slottedHeader)) error {
		w, err := rw.WritePage(ctx, id)
		if err != nil {
			return err
		}
		defer w.Release()
		h, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, id, rw.TotalPages())
		if err != nil {
			return err
		}
		fn(&h)
		writeSlottedHeader(w.TypeHeader(), h)
		return nil
	}

	insertOneCell := func(w pager.WritablePage, totalPages uint32, kind page.Kind, keyVal int64) error {
		h, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, w.ID(), totalPages)
		if err != nil {
			return err
		}
		if kind == page.KindIndexLeaf {
			_, err = indexLeafInsertInPlace(w, h, 0, makeTestIndexKey(keyVal), keyVal, 0, nil)
			return err
		}
		_, err = leafInsertInPlace(w, h, 0, keyVal, cellFlagInline, makeRowPayload(keyVal, 16))
		return err
	}

	buildAndBreak := func(name string, isIndex bool, mut func(rw pager.PageReadWriter, root, leafA, leafB page.ID) error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			p2 := openMemPager(t, false, 0)
			var rootID, leafA, leafB page.ID
			if err := p2.Update(ctx, func(rw pager.PageReadWriter) error {
				kind := page.KindTableLeaf
				intKind := page.KindTableInterior
				if isIndex {
					kind = page.KindIndexLeaf
					intKind = page.KindIndexInterior
				}
				wRoot, err := rw.AllocPage(ctx, intKind)
				if err != nil {
					return err
				}
				rootID = wRoot.ID()
				wA, err := rw.AllocPage(ctx, kind)
				if err != nil {
					wRoot.Release()
					return err
				}
				leafA = wA.ID()
				wB, err := rw.AllocPage(ctx, kind)
				if err != nil {
					wRoot.Release()
					wA.Release()
					return err
				}
				leafB = wB.ID()

				if err := initSlottedLeafPage(wA, kind, 0, leafB); err != nil {
					wA.Release()
					wB.Release()
					wRoot.Release()
					return err
				}
				if err := insertOneCell(wA, rw.TotalPages(), kind, 1); err != nil {
					wA.Release()
					wB.Release()
					wRoot.Release()
					return err
				}
				wA.Release()

				if err := initSlottedLeafPage(wB, kind, leafA, 0); err != nil {
					wB.Release()
					wRoot.Release()
					return err
				}
				if err := insertOneCell(wB, rw.TotalPages(), kind, 2); err != nil {
					wB.Release()
					wRoot.Release()
					return err
				}
				wB.Release()

				if err := initSlottedInteriorPage(wRoot, intKind, leafA); err != nil {
					wRoot.Release()
					return err
				}
				wRoot.Release()

				return mut(rw, rootID, leafA, leafB)
			}); err != nil {
				t.Fatal(err)
			}

			if err := p2.View(ctx, func(rtx *pager.ReadTx) error {
				var err error
				if isIndex {
					_, err = (Index{Root: rootID}).CountCells(ctx, rtx)
				} else {
					_, err = (Table{Root: rootID}).CountCells(ctx, rtx)
				}
				if !errors.Is(err, ErrCorruptTree) {
					t.Fatalf("%s err = %v, want ErrCorruptTree", name, err)
				}
				if rtx.PinnedCount() != 0 {
					t.Fatalf("PinnedCount = %d after corrupt %s", rtx.PinnedCount(), name)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, isIdx := range []bool{false, true} {
		prefix := "table_"
		if isIdx {
			prefix = "index_"
		}
		buildAndBreak(prefix+"cycle_A_B_A", isIdx, func(rw pager.PageReadWriter, _, leafA, leafB page.ID) error {
			return corruptHeader(rw, leafB, func(h *slottedHeader) { h.auxID2 = leafA })
		})
		buildAndBreak(prefix+"broken_prev_link", isIdx, func(rw pager.PageReadWriter, _, _, leafB page.ID) error {
			return corruptHeader(rw, leafB, func(h *slottedHeader) { h.auxID1 = leafB })
		})
		buildAndBreak(
			prefix+"leftmost_nonzero_prev",
			isIdx,
			func(rw pager.PageReadWriter, _, leafA, leafB page.ID) error {
				return corruptHeader(rw, leafA, func(h *slottedHeader) { h.auxID1 = leafB })
			},
		)
		buildAndBreak(prefix+"empty_non_root_leaf", isIdx, func(rw pager.PageReadWriter, _, _, leafB page.ID) error {
			return corruptHeader(rw, leafB, func(h *slottedHeader) { h.cellCount = 0 })
		})
		buildAndBreak(prefix+"wrong_kind_in_chain", isIdx, func(rw pager.PageReadWriter, root, leafA, _ page.ID) error {
			return corruptHeader(rw, leafA, func(h *slottedHeader) { h.auxID2 = root })
		})
	}

	// Empty root leaf with non-zero auxID2.
	p3 := openMemPager(t, false, 0)
	var emptyRootT, emptyRootI page.ID
	if err := p3.Update(ctx, func(rw pager.PageReadWriter) error {
		wt, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		emptyRootT = wt.ID()
		_ = initSlottedLeafPage(wt, page.KindTableLeaf, 0, emptyRootT)
		wt.Release()

		wi, err := rw.AllocPage(ctx, page.KindIndexLeaf)
		if err != nil {
			return err
		}
		emptyRootI = wi.ID()
		_ = initSlottedLeafPage(wi, page.KindIndexLeaf, 0, emptyRootI)
		wi.Release()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p3.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := (Table{Root: emptyRootT}).CountCells(ctx, rtx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("empty root table nonzero auxID2 err = %v, want ErrCorruptTree", err)
		}
		if _, err := (Index{Root: emptyRootI}).CountCells(ctx, rtx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("empty root index nonzero auxID2 err = %v, want ErrCorruptTree", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 0-cell interior node with valid child, corrupt self/out-of-range auxID1, and > MaxTreeDepth.
	p4 := openMemPager(t, false, 0)
	var validZeroIntT, validZeroIntI, badZeroIntT, deepRootT page.ID
	if err := p4.Update(ctx, func(rw pager.PageReadWriter) error {
		makeZeroInt := func(isIdx bool) (page.ID, error) {
			lk := page.KindTableLeaf
			ik := page.KindTableInterior
			if isIdx {
				lk = page.KindIndexLeaf
				ik = page.KindIndexInterior
			}
			wL, err := rw.AllocPage(ctx, lk)
			if err != nil {
				return 0, err
			}
			lID := wL.ID()
			if err := initSlottedLeafPage(wL, lk, 0, 0); err != nil {
				wL.Release()
				return 0, err
			}
			if err := insertOneCell(wL, rw.TotalPages(), lk, 1); err != nil {
				wL.Release()
				return 0, err
			}
			wL.Release()
			wI, err := rw.AllocPage(ctx, ik)
			if err != nil {
				return 0, err
			}
			iID := wI.ID()
			if err := initSlottedInteriorPage(wI, ik, lID); err != nil {
				wI.Release()
				return 0, err
			}
			wI.Release()
			return iID, nil
		}
		var err error
		if validZeroIntT, err = makeZeroInt(false); err != nil {
			return err
		}
		if validZeroIntI, err = makeZeroInt(true); err != nil {
			return err
		}

		// Out-of-range auxID1 on 0-cell interior.
		wBad, err := rw.AllocPage(ctx, page.KindTableInterior)
		if err != nil {
			return err
		}
		badZeroIntT = wBad.ID()
		if err := initSlottedInteriorPage(wBad, page.KindTableInterior, page.ID(999999)); err != nil {
			wBad.Release()
			return err
		}
		wBad.Release()

		// Depth > MaxTreeDepth (MaxTreeDepth+1 interior nodes).
		var prev page.ID
		for range MaxTreeDepth + 1 {
			wD, err := rw.AllocPage(ctx, page.KindTableInterior)
			if err != nil {
				return err
			}
			cur := wD.ID()
			if prev == 0 {
				wL, err := rw.AllocPage(ctx, page.KindTableLeaf)
				if err != nil {
					wD.Release()
					return err
				}
				prev = wL.ID()
				_ = initSlottedLeafPage(wL, page.KindTableLeaf, 0, 0)
				wL.Release()
			}
			_ = initSlottedInteriorPage(wD, page.KindTableInterior, prev)
			wD.Release()
			prev = cur
		}
		deepRootT = prev
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p4.View(ctx, func(rtx *pager.ReadTx) error {
		if c, err := (Table{Root: validZeroIntT}).CountCells(ctx, rtx); err != nil || c != 1 {
			t.Fatalf("valid 0-cell interior table = (%d, %v), want 1", c, err)
		}
		if c, err := (Index{Root: validZeroIntI}).CountCells(ctx, rtx); err != nil || c != 1 {
			t.Fatalf("valid 0-cell interior index = (%d, %v), want 1", c, err)
		}
		if _, err := (Table{Root: badZeroIntT}).CountCells(ctx, rtx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("bad 0-cell interior err = %v, want ErrCorruptTree", err)
		}
		if _, err := (Table{Root: deepRootT}).CountCells(ctx, rtx); !errors.Is(err, ErrDepthExceeded) {
			t.Fatalf("depth exceeded err = %v, want ErrDepthExceeded", err)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount = %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
