package btree

import (
	"context"
	"errors"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func TestTable_EstimateStats(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		return err
	}); err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	// 1. Empty depth-1 table.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		st, err := tbl.EstimateStats(ctx, rtx)
		if err != nil {
			return err
		}
		if st.RowCount != 0 || st.LeafPages != 1 || st.Depth != 1 {
			t.Fatalf("empty stats = %+v, want {RowCount:0 LeafPages:1 Depth:1}", st)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount = %d after EstimateStats", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatalf("View empty: %v", err)
	}

	// 2. Small 4-row depth-1 table has exact counts.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		for k := int64(1); k <= 4; k++ {
			if err := tbl.Put(ctx, rw, k, makeRowPayload(k, 40)); err != nil {
				return err
			}
		}
		assertPinnedZero(t, rw)
		return nil
	}); err != nil {
		t.Fatalf("Update 4 rows: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		st, err := tbl.EstimateStats(ctx, rtx)
		if err != nil {
			return err
		}
		if st.RowCount != 4 || st.LeafPages != 1 || st.Depth != 1 {
			t.Fatalf("4-row stats = %+v, want {RowCount:4 LeafPages:1 Depth:1}", st)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount = %d after 4-row EstimateStats", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatalf("View 4 rows: %v", err)
	}

	// 3. Multi-level table (~1000 rows, depth >= 2).
	const totalRows = 1000
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		for k := int64(5); k <= totalRows; k++ {
			if err := tbl.Put(ctx, rw, k, makeRowPayload(k, 160)); err != nil {
				return err
			}
		}
		assertPinnedZero(t, rw)
		return nil
	}); err != nil {
		t.Fatalf("Update 1000 rows: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		st, err := tbl.EstimateStats(ctx, rtx)
		if err != nil {
			return err
		}
		if st.Depth < 2 || st.LeafPages < 2 {
			t.Fatalf("multi-level stats = %+v, want Depth>=2 and LeafPages>=2", st)
		}
		if st.RowCount < totalRows/3 || st.RowCount > totalRows*3 {
			t.Fatalf("multi-level RowCount = %d, want within [total/3, total*3] for %d", st.RowCount, totalRows)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount = %d after multi-level EstimateStats", rtx.PinnedCount())
		}

		// 4. Error paths release all pins cleanly.
		cCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := tbl.EstimateStats(cCtx, rtx); err == nil {
			t.Fatal("expected error for canceled ctx")
		}
		if _, err := (Table{Root: page.SuperblockPageID}).EstimateStats(ctx, rtx); err == nil {
			t.Fatal("expected error for root 0")
		}
		if _, err := (Table{Root: page.ID(999999)}).EstimateStats(ctx, rtx); err == nil {
			t.Fatal("expected error for out-of-range root")
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount = %d after error paths", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatalf("View multi-level: %v", err)
	}

	// 5. Corrupt page kind and 0-cell interior self/root cycle must return ErrCorruptTree without leaking pins.
	var badKindRoot, cycleRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w1, err := rw.AllocPage(ctx, page.KindIndexLeaf)
		if err != nil {
			return err
		}
		badKindRoot = w1.ID()
		if err := initSlottedLeafPage(w1, page.KindIndexLeaf, 0, 0); err != nil {
			w1.Release()
			return err
		}
		w1.Release()

		wRoot, err := rw.AllocPage(ctx, page.KindTableInterior)
		if err != nil {
			return err
		}
		cycleRoot = wRoot.ID()
		wChild, err := rw.AllocPage(ctx, page.KindTableInterior)
		if err != nil {
			wRoot.Release()
			return err
		}
		childID := wChild.ID()
		if err := initSlottedInteriorPage(wRoot, page.KindTableInterior, childID); err != nil {
			wRoot.Release()
			wChild.Release()
			return err
		}
		wRoot.Release()
		// 0-cell interior child whose auxID1 cycles back to cycleRoot!
		if err := initSlottedInteriorPage(wChild, page.KindTableInterior, cycleRoot); err != nil {
			wChild.Release()
			return err
		}
		wChild.Release()
		return nil
	}); err != nil {
		t.Fatalf("Update corrupt trees: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := (Table{Root: badKindRoot}).EstimateStats(ctx, rtx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("bad kind err = %v, want ErrCorruptTree", err)
		}
		if _, err := (Table{Root: cycleRoot}).EstimateStats(ctx, rtx); !errors.Is(err, ErrCorruptTree) {
			t.Fatalf("0-cell root cycle err = %v, want ErrCorruptTree", err)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("PinnedCount = %d after corrupt EstimateStats", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatalf("View corrupt: %v", err)
	}
}
