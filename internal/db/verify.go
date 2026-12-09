package db

import (
	"context"
	"fmt"
	"reflect"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// IndexVerifierFunc validates an auxiliary index tree (such as FTS) rooted at root
// and returns all page IDs belonging to it.
type IndexVerifierFunc func(
	ctx context.Context,
	tx pager.PageReader,
	root page.ID,
	maxValueBytes uint32,
) ([]page.ID, error)

// VerifyOptions configures structural database verification.
type VerifyOptions struct {
	MaxValueBytes     uint32
	TextIndexVerifier IndexVerifierFunc
	Tx                pager.PageReader
}

// VerifyReport summarizes page accounting and verified structures from VerifyDatabase.
type VerifyReport struct {
	TotalPages          uint32
	FreePages           int
	TablePages          int
	IndexPages          int
	ToastPages          int
	SchemaPages         int
	TextIndexPages      int
	VerifiedTables      int
	VerifiedIndexes     int
	VerifiedTextIndexes int
}

// VerifyDatabase verifies Page 0, freelist, sys_schema, all tables, TOAST chains,
// B+Tree indexes, and text indexes, asserting 100% page accounting across [0, TotalPages).
func VerifyDatabase(
	ctx context.Context,
	p *pager.Pager,
	cat *catalog.Catalog,
	opts VerifyOptions,
) (VerifyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}
	if p == nil {
		return VerifyReport{}, fmt.Errorf("%w: nil pager", ErrInvalidArgument)
	}
	maxValBytes := opts.MaxValueBytes
	if maxValBytes == 0 {
		maxValBytes = record.DefaultMaxValueBytes
	} else if maxValBytes > record.MaxAllowedValueBytes {
		return VerifyReport{}, fmt.Errorf(
			"%w: maxValueBytes %d exceeds %d",
			ErrInvalidArgument,
			maxValBytes,
			record.MaxAllowedValueBytes,
		)
	}

	tx := opts.Tx
	if tx == nil {
		rtx, err := p.BeginRead()
		if err != nil {
			return VerifyReport{}, NormalizeError(err)
		}
		defer func() { _ = rtx.Close() }()
		tx = rtx
	} else if isNilPageReader(tx) {
		return VerifyReport{}, fmt.Errorf("%w: nil transaction", ErrTxState)
	}

	return verifyWithTx(ctx, p, tx, cat, maxValBytes, opts.TextIndexVerifier)
}

func isNilPageReader(tx pager.PageReader) bool {
	if tx == nil {
		return true
	}
	v := reflect.ValueOf(tx)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

type pageAccountant struct {
	totalPages uint32
	visited    []uint64
}

func newPageAccountant(totalPages uint32) (*pageAccountant, error) {
	if totalPages == 0 {
		return nil, fmt.Errorf("%w: superblock TotalPages is 0", ErrCorrupt)
	}
	words := (uint64(totalPages) + 63) / 64
	visited := make([]uint64, words)
	visited[0] |= 1 // Page 0 is the superblock.
	return &pageAccountant{
		totalPages: totalPages,
		visited:    visited,
	}, nil
}

func (a *pageAccountant) mark(id page.ID, label string) error {
	if id == page.SuperblockPageID || uint32(id) >= a.totalPages {
		return fmt.Errorf(
			"%w: %s references out-of-bounds page %d (total=%d)",
			ErrCorrupt,
			label,
			id,
			a.totalPages,
		)
	}
	word := uint32(id) >> 6
	bit := uint64(1) << (uint32(id) & 63)
	if a.visited[word]&bit != 0 {
		return fmt.Errorf("%w: page %d referenced multiple times (%s)", ErrCorrupt, id, label)
	}
	a.visited[word] |= bit
	return nil
}

func (a *pageAccountant) markAll(ids []page.ID, label string) error {
	for _, id := range ids {
		if err := a.mark(id, label); err != nil {
			return err
		}
	}
	return nil
}

func (a *pageAccountant) assertComplete() error {
	for id := uint32(1); id < a.totalPages; id++ {
		if a.visited[id>>6]&(uint64(1)<<(id&63)) == 0 {
			return fmt.Errorf("%w: unaccounted leaked page %d", ErrCorrupt, id)
		}
	}
	return nil
}

func verifyWithTx(
	ctx context.Context,
	p *pager.Pager,
	tx pager.PageReader,
	cat *catalog.Catalog,
	maxValBytes uint32,
	textVerifier IndexVerifierFunc,
) (VerifyReport, error) {
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}

	sb := tx.Superblock()
	totalPages := tx.TotalPages()
	acc, err := newPageAccountant(totalPages)
	if err != nil {
		return VerifyReport{}, err
	}
	report := VerifyReport{TotalPages: totalPages}

	if cat == nil {
		cat, err = catalog.LoadCatalogFromReader(ctx, tx)
		if err != nil {
			return report, NormalizeError(err)
		}
	} else if cat.Epoch() != sb.SchemaEpoch || cat.SchemaRootPageID() != sb.SchemaRootPageID {
		return report, fmt.Errorf(
			"%w: catalog snapshot (epoch=%d, root=%d) does not match superblock (epoch=%d, root=%d)",
			ErrInvalidArgument,
			cat.Epoch(),
			cat.SchemaRootPageID(),
			sb.SchemaEpoch,
			sb.SchemaRootPageID,
		)
	}

	freeIDs, err := p.VerifyFreeList(ctx, tx)
	if err != nil {
		return report, NormalizeError(err)
	}
	if err := acc.markAll(freeIDs, "freelist"); err != nil {
		return report, err
	}
	report.FreePages = len(freeIDs)

	if sb.SchemaRootPageID != 0 {
		schemaIDs, _, err := btree.Verify(ctx, tx, sb.SchemaRootPageID, btree.VerifyOptions{
			ExpectedKind:  page.KindTableLeaf,
			SkipOverflow:  false,
			MaxValueBytes: maxValBytes,
		})
		if err != nil {
			return report, NormalizeError(err)
		}
		if err := acc.markAll(schemaIDs, "sys_schema"); err != nil {
			return report, err
		}
		report.SchemaPages = len(schemaIDs)
	}

	for _, tbl := range cat.Tables() {
		if err := verifyTable(ctx, tx, acc, tbl, maxValBytes, textVerifier, &report); err != nil {
			return report, err
		}
	}

	if err := acc.assertComplete(); err != nil {
		return report, err
	}
	return report, nil
}

func verifyTable(
	ctx context.Context,
	tx pager.PageReader,
	acc *pageAccountant,
	tbl *catalog.TableDef,
	maxValBytes uint32,
	textVerifier IndexVerifierFunc,
	report *VerifyReport,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tblIDs, tblStats, err := btree.Verify(ctx, tx, tbl.RootPageID, btree.VerifyOptions{
		ExpectedKind:  page.KindTableLeaf,
		SkipOverflow:  false,
		MaxValueBytes: maxValBytes,
	})
	if err != nil {
		return NormalizeError(err)
	}
	if err := acc.markAll(tblIDs, "table "+tbl.Name); err != nil {
		return err
	}
	report.TablePages += tblStats.LeafPages + tblStats.InteriorPages
	report.ToastPages += tblStats.OverflowPages
	report.VerifiedTables++

	if err := verifyTableColumnToasts(ctx, tx, acc, tbl, maxValBytes, report); err != nil {
		return err
	}

	for _, idx := range tbl.Indexes {
		idxIDs, idxStats, err := btree.Verify(ctx, tx, idx.RootPageID, btree.VerifyOptions{
			ExpectedKind:    page.KindIndexLeaf,
			CheckUniqueKeys: idx.Unique,
			MaxValueBytes:   maxValBytes,
		})
		if err != nil {
			return NormalizeError(err)
		}
		if err := acc.markAll(idxIDs, "index "+idx.Name); err != nil {
			return err
		}
		report.IndexPages += idxStats.LeafPages + idxStats.InteriorPages
		report.ToastPages += idxStats.OverflowPages
		report.VerifiedIndexes++
	}

	for _, tidx := range tbl.TextIndexes {
		if textVerifier == nil {
			return fmt.Errorf("%w: text index %q requires TextIndexVerifier", ErrInvalidArgument, tidx.Name)
		}
		tidxIDs, err := textVerifier(ctx, tx, tidx.RootPageID, maxValBytes)
		if err != nil {
			return NormalizeError(err)
		}
		if err := acc.markAll(tidxIDs, "text index "+tidx.Name); err != nil {
			return err
		}
		report.TextIndexPages += len(tidxIDs)
		report.VerifiedTextIndexes++
	}
	return nil
}

func verifyTableColumnToasts(
	ctx context.Context,
	tx pager.PageReader,
	acc *pageAccountant,
	tbl *catalog.TableDef,
	maxValBytes uint32,
	report *VerifyReport,
) error {
	cur, err := (btree.Table{Root: tbl.RootPageID, MaxValueBytes: maxValBytes}).OpenCursor(ctx, tx)
	if err != nil {
		return NormalizeError(err)
	}
	defer func() { _ = cur.Close() }()

	recSchema := tbl.RecordSchema()
	ok, err := cur.First(ctx)
	if err != nil {
		return NormalizeError(err)
	}
	for ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		rowBytes, err := cur.Value(ctx)
		if err != nil {
			return NormalizeError(err)
		}
		toasts, err := record.InspectToastPointers(rowBytes, recSchema)
		if err != nil {
			return NormalizeError(err)
		}
		for _, tc := range toasts {
			ovfIDs, err := record.VerifyToast(ctx, tx, tc.Pointer, maxValBytes)
			if err != nil {
				return NormalizeError(err)
			}
			label := fmt.Sprintf("toast %s col %d", tbl.Name, tc.ColIdx)
			if err := acc.markAll(ovfIDs, label); err != nil {
				return err
			}
			report.ToastPages += len(ovfIDs)
		}
		ok, err = cur.Next(ctx)
		if err != nil {
			return NormalizeError(err)
		}
	}
	if err := cur.Close(); err != nil {
		return NormalizeError(err)
	}
	return nil
}
