package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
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

type failPageIDReader struct {
	pager.PageReader
	targetID page.ID
	err      error
}

func (f *failPageIDReader) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	if id == f.targetID {
		return pager.PageView{}, f.err
	}
	return f.PageReader.ReadPage(ctx, id)
}

func TestToastVerifyPreservesNonCorruptErrors(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	var ovfPageID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		tbl, err = CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		large := makeRowPayload(1, 5000)
		if err := tbl.Insert(ctx, rw, 1, large); err != nil {
			return err
		}
		v, err := rw.ReadPage(ctx, tbl.Root)
		if err != nil {
			return err
		}
		defer v.Release()
		hdr, err := readSlottedHeader(
			v.Kind(),
			v.Flags(),
			v.TypeHeader(),
			page.PageSize-page.EnvelopeSize,
			tbl.Root,
			rw.TotalPages(),
		)
		if err != nil {
			return err
		}
		_, flags, data, _, err := readLeafCellAt(v.Payload(), hdr, 0)
		if err != nil {
			return err
		}
		if flags != cellFlagOverflow {
			return errors.New("expected overflow cell")
		}
		ptr, err := record.DecodeToastPointer(data)
		if err != nil {
			return err
		}
		ovfPageID = ptr.FirstPageID
		return nil
	}); err != nil {
		t.Fatalf("seed overflow table: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		// 1. Smaller maxValueBytes -> record.ErrValueTooLarge must NOT be wrapped as ErrCorruptTree.
		if _, err := CollectStorageStats(ctx, rtx, tbl.Root, page.KindTableLeaf, 1024, true); !errors.Is(
			err,
			record.ErrValueTooLarge,
		) ||
			errors.Is(err, ErrCorruptTree) {
			t.Fatalf("CollectStorageStats(small maxVal) = %v, want record.ErrValueTooLarge only", err)
		}
		if _, _, err := Verify(ctx, rtx, tbl.Root, VerifyOptions{MaxValueBytes: 1024}); !errors.Is(
			err,
			record.ErrValueTooLarge,
		) ||
			errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Verify(small maxVal) = %v, want record.ErrValueTooLarge only", err)
		}

		// 2. Transient I/O error reading overflow page must NOT be wrapped as ErrCorruptTree.
		ioErr := errors.New("injected overflow read io error")
		fr := &failPageIDReader{PageReader: rtx, targetID: ovfPageID, err: ioErr}
		if _, err := CollectStorageStats(ctx, fr, tbl.Root, page.KindTableLeaf, 0, true); !errors.Is(
			err,
			ioErr,
		) ||
			errors.Is(err, ErrCorruptTree) {
			t.Fatalf("CollectStorageStats(io err) = %v, want ioErr only", err)
		}
		if _, _, err := Verify(ctx, fr, tbl.Root, VerifyOptions{}); !errors.Is(err, ioErr) ||
			errors.Is(err, ErrCorruptTree) {
			t.Fatalf("Verify(io err) = %v, want ioErr only", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}
