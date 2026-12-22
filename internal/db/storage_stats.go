package db

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// StorageStatsOptions configures per-object storage statistics collection.
type StorageStatsOptions struct {
	IncludeToast  bool
	MaxValueBytes uint32
}

// StorageObjectStats summarizes page counts and fill metrics for one database
// table, secondary index, FTS index, or TOAST/overflow rollup.
type StorageObjectStats struct {
	ObjectName     string
	TableName      string
	Kind           string
	RootPageID     page.ID
	PageCount      int
	LeafPages      int
	InteriorPages  int
	TreeHeight     int
	ApproxFillPct  float64
	HasTreeMetrics bool
	Bytes          int64
}

// StorageStats returns per-object page and fill-factor metrics as of a consistent
// MVCC read snapshot.
func (e *Engine) StorageStats(ctx context.Context, opts StorageStatsOptions) ([]StorageObjectStats, error) {
	if err := e.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.MaxValueBytes == 0 {
		opts.MaxValueBytes = e.maxValueBytes
	}

	var out []StorageObjectStats
	err := e.View(ctx, func(rtx *ReadTx) error {
		var cerr error
		out, cerr = CollectStorageStats(ctx, rtx.tx, rtx.cat, opts)
		return cerr
	})
	if err != nil {
		return nil, NormalizeError(err)
	}
	return out, nil
}

// CollectStorageStats computes per-object storage statistics against caller-supplied
// PageReader r and catalog snapshot cat without opening extra transactions.
func CollectStorageStats(
	ctx context.Context,
	r pager.PageReader,
	cat *catalog.Catalog,
	opts StorageStatsOptions,
) ([]StorageObjectStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("%w: nil PageReader", ErrInvalidArgument)
	}
	if cat == nil {
		return nil, nil
	}
	maxValBytes := opts.MaxValueBytes
	if maxValBytes == 0 {
		maxValBytes = record.DefaultMaxValueBytes
	}

	tables := cat.Tables()
	slices.SortFunc(tables, func(a, b *catalog.TableDef) int {
		return cmp.Compare(a.Name, b.Name)
	})

	out := make([]StorageObjectStats, 0, len(tables)*2)
	for _, tbl := range tables {
		if tbl == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		tStats, err := btree.CollectStorageStats(
			ctx,
			r,
			tbl.RootPageID,
			page.KindTableLeaf,
			maxValBytes,
			opts.IncludeToast,
		)
		if err != nil {
			return nil, NormalizeError(err)
		}
		toastPages := tStats.OverflowPages

		out = append(out, StorageObjectStats{
			ObjectName:     tbl.Name,
			TableName:      tbl.Name,
			Kind:           "table",
			RootPageID:     tbl.RootPageID,
			PageCount:      tStats.PageCount,
			LeafPages:      tStats.LeafPages,
			InteriorPages:  tStats.InteriorPages,
			TreeHeight:     tStats.TreeHeight,
			ApproxFillPct:  calcFillPct(tStats.UsedBytes, tStats.UsableBytes),
			HasTreeMetrics: true,
			Bytes:          int64(tStats.PageCount) * int64(page.PageSize),
		})

		indexes := slices.Clone(tbl.Indexes)
		slices.SortFunc(indexes, func(a, b catalog.IndexDef) int {
			return cmp.Compare(a.Name, b.Name)
		})
		for _, idx := range indexes {
			iStats, err := btree.CollectStorageStats(
				ctx,
				r,
				idx.RootPageID,
				page.KindIndexLeaf,
				maxValBytes,
				opts.IncludeToast,
			)
			if err != nil {
				return nil, NormalizeError(err)
			}
			toastPages += iStats.OverflowPages
			out = append(out, StorageObjectStats{
				ObjectName:     idx.Name,
				TableName:      tbl.Name,
				Kind:           "index",
				RootPageID:     idx.RootPageID,
				PageCount:      iStats.PageCount,
				LeafPages:      iStats.LeafPages,
				InteriorPages:  iStats.InteriorPages,
				TreeHeight:     iStats.TreeHeight,
				ApproxFillPct:  calcFillPct(iStats.UsedBytes, iStats.UsableBytes),
				HasTreeMetrics: true,
				Bytes:          int64(iStats.PageCount) * int64(page.PageSize),
			})
		}

		tidxs := slices.Clone(tbl.TextIndexes)
		slices.SortFunc(tidxs, func(a, b catalog.TextIndexDef) int {
			return cmp.Compare(a.Name, b.Name)
		})
		for _, tidx := range tidxs {
			pageCount, err := ftsindex.CountPages(ctx, r, tidx.RootPageID)
			if err != nil {
				return nil, NormalizeError(err)
			}
			out = append(out, StorageObjectStats{
				ObjectName:     tidx.Name,
				TableName:      tbl.Name,
				Kind:           "fts",
				RootPageID:     tidx.RootPageID,
				PageCount:      pageCount,
				HasTreeMetrics: false,
				Bytes:          int64(pageCount) * int64(page.PageSize),
			})
		}

		if opts.IncludeToast {
			colToastPages, err := countTableColumnToastPages(ctx, r, tbl, maxValBytes)
			if err != nil {
				return nil, err
			}
			toastPages += colToastPages
			if toastPages > 0 {
				out = append(out, StorageObjectStats{
					ObjectName:     tbl.Name + ":toast",
					TableName:      tbl.Name,
					Kind:           "toast",
					RootPageID:     0,
					PageCount:      toastPages,
					HasTreeMetrics: false,
					Bytes:          int64(toastPages) * int64(page.PageSize),
				})
			}
		}
	}
	return out, nil
}

const maxToastRowScratchBytes = 64 * 1024

func forEachTableToast(
	ctx context.Context,
	r pager.PageReader,
	tbl *catalog.TableDef,
	maxValBytes uint32,
	fn func(colIdx int, ovfIDs []page.ID) error,
) (retErr error) {
	recSchema := tbl.RecordSchema()
	if !schemaHasVariableColumns(recSchema) {
		return nil
	}
	cur, err := (btree.Table{Root: tbl.RootPageID, MaxValueBytes: maxValBytes}).OpenCursor(ctx, r)
	if err != nil {
		return NormalizeError(err)
	}
	defer func() {
		if cerr := cur.Close(); cerr != nil && retErr == nil {
			retErr = NormalizeError(cerr)
		}
	}()

	var rowScratch []byte
	ok, err := cur.First(ctx)
	if err != nil {
		return NormalizeError(err)
	}
	for ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		rowBytes, err := cur.ValueInto(ctx, rowScratch[:0])
		if err != nil {
			return NormalizeError(err)
		}
		if cap(rowBytes) <= maxToastRowScratchBytes {
			rowScratch = rowBytes
		}
		toasts, err := record.InspectToastPointers(rowBytes, recSchema)
		if err != nil {
			return NormalizeError(err)
		}
		for _, tc := range toasts {
			ovfIDs, err := record.VerifyToast(ctx, r, tc.Pointer, maxValBytes)
			if err != nil {
				return NormalizeError(err)
			}
			if err := fn(tc.ColIdx, ovfIDs); err != nil {
				return err
			}
		}
		ok, err = cur.Next(ctx)
		if err != nil {
			return NormalizeError(err)
		}
	}
	return nil
}

func countTableColumnToastPages(
	ctx context.Context,
	r pager.PageReader,
	tbl *catalog.TableDef,
	maxValBytes uint32,
) (int, error) {
	seen := make(map[page.ID]struct{})
	err := forEachTableToast(ctx, r, tbl, maxValBytes, func(_ int, ovfIDs []page.ID) error {
		for _, oid := range ovfIDs {
			seen[oid] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(seen), nil
}

func schemaHasVariableColumns(recSchema *record.Schema) bool {
	if recSchema == nil {
		return false
	}
	for i := range recSchema.NumColumns() {
		switch recSchema.Column(i).Type {
		case record.TypeText, record.TypeBlob, record.TypeJSON, record.TypeStruct:
			return true
		}
	}
	return false
}

func calcFillPct(used, usable int64) float64 {
	if usable <= 0 {
		return 0
	}
	pct := (float64(used) * 100.0) / float64(usable)
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}
