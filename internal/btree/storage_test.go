package btree

import (
	"bytes"
	"fmt"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
)

func TestCollectStorageStats_MultiLevelOverflowAndMinCacheFrames(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "storage_stats.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: int64(pager.MinCacheFrames) * int64(page.PageSize),
	})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	var tableRoot, indexRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var tbl Table
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tableRoot = tbl.Root

		// Insert enough large rows to build multi-level tree + cellFlagOverflow pages.
		largePayload := bytes.Repeat([]byte("A"), 2400)
		smallPayload := bytes.Repeat([]byte("B"), 180)
		for i := int64(1); i <= 120; i++ {
			val := smallPayload
			if i%20 == 0 {
				val = largePayload
			}
			if ierr := tbl.Insert(ctx, rw, i, val); ierr != nil {
				return ierr
			}
		}

		var idx Index
		idx, err = CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		indexRoot = idx.Root
		inc := bytes.Repeat([]byte("X"), 2200)
		for i := int64(1); i <= 240; i++ {
			key := fmt.Appendf(nil, "key_%04d", i)
			val := inc[:32]
			if i%60 == 0 {
				val = inc
			}
			if ierr := idx.Insert(ctx, rw, key, false, i, val); ierr != nil {
				return ierr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed btree: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		tStats, cerr := CollectStorageStats(ctx, rtx, tableRoot, page.KindTableLeaf, 0, true)
		if cerr != nil {
			return fmt.Errorf("table CollectStorageStats: %w", cerr)
		}
		if tStats.TreeHeight < 2 || tStats.InteriorPages == 0 || tStats.LeafPages < 2 {
			t.Fatalf("expected multi-level table stats, got %+v", tStats)
		}
		if tStats.PageCount != tStats.LeafPages+tStats.InteriorPages {
			t.Fatalf(
				"table PageCount = %d != Leaf(%d)+Interior(%d)",
				tStats.PageCount,
				tStats.LeafPages,
				tStats.InteriorPages,
			)
		}
		if tStats.OverflowPages == 0 {
			t.Fatalf("expected table cell OverflowPages > 0, got %+v", tStats)
		}
		if tStats.UsedBytes <= 0 || tStats.UsableBytes <= 0 || tStats.UsedBytes > tStats.UsableBytes {
			t.Fatalf("invalid table bytes used=%d usable=%d", tStats.UsedBytes, tStats.UsableBytes)
		}

		iStats, cerr := CollectStorageStats(ctx, rtx, indexRoot, page.KindIndexLeaf, 0, true)
		if cerr != nil {
			return fmt.Errorf("index CollectStorageStats: %w", cerr)
		}
		if iStats.TreeHeight < 2 || iStats.InteriorPages == 0 || iStats.LeafPages < 2 {
			t.Fatalf("expected multi-level index stats, got %+v", iStats)
		}
		if iStats.OverflowPages == 0 {
			t.Fatalf("expected index cell OverflowPages > 0, got %+v", iStats)
		}
		if iStats.UsedBytes <= 0 || iStats.UsableBytes <= 0 || iStats.UsedBytes > iStats.UsableBytes {
			t.Fatalf("invalid index bytes used=%d usable=%d", iStats.UsedBytes, iStats.UsableBytes)
		}
		tNoOvf, cerr := CollectStorageStats(ctx, rtx, tableRoot, page.KindTableLeaf, 0, false)
		if cerr != nil {
			return fmt.Errorf("table CollectStorageStats(no overflow): %w", cerr)
		}
		if tNoOvf.OverflowPages != 0 ||
			tNoOvf.PageCount != tStats.PageCount ||
			tNoOvf.TreeHeight != tStats.TreeHeight {
			t.Fatalf("unexpected no-overflow stats: got %+v vs full %+v", tNoOvf, tStats)
		}
		return nil
	}); err != nil {
		t.Fatalf("View CollectStorageStats: %v", err)
	}
}
