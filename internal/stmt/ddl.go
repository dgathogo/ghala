package stmt

import (
	"fmt"
	"math"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

const (
	ddlToastBatchLimit         = 256
	ddlRowBatchLimit           = 64
	indexBackfillEntryOverhead = 64
)

func executeDDL(st *execState, stmt prql.Statement) error {
	wcat := st.sctx.WCat
	ctx := st.ctx

	switch s := stmt.(type) {
	case *prql.CreateEnumStmt:
		_, err := wcat.CreateEnum(ctx, s)
		return err
	case *prql.CreateTypeStmt:
		_, err := wcat.CreateType(ctx, s)
		return err
	case *prql.CreateTableStmt:
		_, err := wcat.CreateTable(ctx, s)
		return err
	case *prql.CreateViewStmt:
		_, err := wcat.CreateView(ctx, s)
		return err
	case *prql.DropViewStmt:
		return wcat.DropView(ctx, s.Name, s.IfExists)
	case *prql.CreateIndexStmt:
		return createIndexDDL(st, s)
	case *prql.DropStmt:
		switch s.Kind {
		case "enum":
			return wcat.DropEnum(ctx, s.Name, s.IfExists)
		case "type":
			return wcat.DropType(ctx, s.Name, s.IfExists)
		case "table":
			return dropTableDDL(st, s.Name, s.IfExists)
		case "index":
			return dropIndexDDL(st, s.Name, s.IfExists)
		default:
			return fmt.Errorf("%w: unknown drop kind %q", ErrInvalidArgument, s.Kind)
		}
	case *prql.AlterTableStmt:
		if s.Drop != "" {
			return dropColumnDDL(st, s.Table, s.Drop)
		}
		if s.Rename != nil {
			return renameAlterDDL(st, s)
		}
		if s.Add != nil {
			return addColumnDDL(st, s)
		}
		if s.Restart != nil {
			return restartSequenceDDL(st, s)
		}
		return fmt.Errorf("%w: alter table requires add, drop, rename, or restart", ErrInvalidArgument)
	case *prql.ImportTableStmt:
		return importTableDDL(st, s)
	default:
		return fmt.Errorf("%w: %T is not a DDL statement", ErrInvalidArgument, stmt)
	}
}

func createIndexDDL(st *execState, s *prql.CreateIndexStmt) error {
	if s.IsText {
		tbl, ok := st.sctx.WCat.Current().Table(s.Table)
		if !ok {
			return fmt.Errorf("%w: table %q", ErrNotFound, s.Table)
		}
		if s.IfNotExists {
			if _, owner, exists := st.sctx.WCat.Current().TextIndex(s.Name); exists &&
				strings.EqualFold(owner.Name, tbl.Name) {
				return nil
			}
		}
		var (
			rootID page.ID
			err    error
		)
		if st.sctx.FTSHooks != nil {
			rootID, err = st.sctx.FTSHooks.CreateTextIndex(st.ctx, st.sctx.RW, tbl, s)
		} else {
			rootID, err = createTextIndexBuiltin(st, tbl, s)
		}
		if err != nil {
			return err
		}
		_, err = st.sctx.WCat.CreateTextIndex(st.ctx, s, rootID)
		return err
	}

	alreadyExisted := false
	if s.IfNotExists {
		if _, owner, exists := st.sctx.WCat.Current().Index(s.Name); exists {
			if tbl, ok := st.sctx.WCat.Current().Table(s.Table); ok && strings.EqualFold(owner.Name, tbl.Name) {
				alreadyExisted = true
			}
		}
	}

	idxDef, err := st.sctx.WCat.CreateIndex(st.ctx, s)
	if err != nil {
		return err
	}
	if alreadyExisted {
		return nil
	}

	cat := st.sctx.WCat.Current()
	tbl, ok := cat.Table(s.Table)
	if !ok {
		return fmt.Errorf("%w: table %q", ErrNotFound, s.Table)
	}
	return backfillIndex(st, cat, tbl, idxDef)
}

func dropIndexDDL(st *execState, name string, ifExists bool) error {
	droppedIdx, droppedText, err := st.sctx.WCat.DropIndex(st.ctx, name, ifExists)
	if err != nil {
		return err
	}
	if droppedIdx != nil {
		idxBT := btree.Index{
			Root:          droppedIdx.RootPageID,
			Unique:        droppedIdx.Unique,
			MaxValueBytes: st.maxValueBytes,
		}
		if err := idxBT.Drop(st.ctx, st.sctx.RW); err != nil {
			return err
		}
	}
	if droppedText != nil {
		if st.sctx.FTSHooks != nil {
			if err := st.sctx.FTSHooks.DropTextIndex(st.ctx, st.sctx.RW, droppedText); err != nil {
				return err
			}
		} else if err := ftsindex.Drop(st.ctx, st.sctx.RW, droppedText.RootPageID); err != nil {
			return err
		}
	}
	return nil
}

func dropTableDDL(st *execState, name string, ifExists bool) error {
	dropped, err := st.sctx.WCat.DropTable(st.ctx, name, ifExists)
	if err != nil || dropped == nil {
		return err
	}

	tblBT := btree.Table{
		Root:          dropped.RootPageID,
		MaxValueBytes: st.maxValueBytes,
	}
	if err := freeTablePerColumnToasts(st, tblBT, dropped.RecordSchema()); err != nil {
		return err
	}
	for _, idx := range dropped.Indexes {
		idxBT := btree.Index{
			Root:          idx.RootPageID,
			Unique:        idx.Unique,
			MaxValueBytes: st.maxValueBytes,
		}
		if err := idxBT.Drop(st.ctx, st.sctx.RW); err != nil {
			return err
		}
	}
	for i := range dropped.TextIndexes {
		if st.sctx.FTSHooks != nil {
			if err := st.sctx.FTSHooks.DropTextIndex(st.ctx, st.sctx.RW, &dropped.TextIndexes[i]); err != nil {
				return err
			}
		} else if err := ftsindex.Drop(st.ctx, st.sctx.RW, dropped.TextIndexes[i].RootPageID); err != nil {
			return err
		}
	}
	return tblBT.Drop(st.ctx, st.sctx.RW)
}

func freeTablePerColumnToasts(st *execState, tblBT btree.Table, schema *record.Schema) error {
	var nextKey int64
	seekFromNext := false
	ptrs := make([]record.ToastPointer, 0, ddlToastBatchLimit)

	for {
		ptrs = ptrs[:0]
		cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
		if err != nil {
			return err
		}
		var ok bool
		if seekFromNext {
			ok, err = cur.Seek(st.ctx, nextKey)
		} else {
			ok, err = cur.First(st.ctx)
		}
		if err != nil {
			_ = cur.Close()
			return err
		}
		if !ok {
			_ = cur.Close()
			return nil
		}

		var lastKey int64
		hitBatch := false
		for ok {
			lastKey = cur.Key()
			rowBytes, err := cur.Value(st.ctx)
			if err != nil {
				_ = cur.Close()
				return err
			}
			rowToasts, err := record.InspectToastPointers(rowBytes, schema)
			if err != nil {
				_ = cur.Close()
				return err
			}
			for _, tc := range rowToasts {
				ptrs = append(ptrs, tc.Pointer)
			}
			ok, err = cur.Next(st.ctx)
			if err != nil {
				_ = cur.Close()
				return err
			}
			if ok && len(ptrs) >= ddlToastBatchLimit {
				hitBatch = true
				break
			}
		}
		_ = cur.Close()

		for _, ptr := range ptrs {
			if err := record.FreeToast(st.ctx, st.sctx.RW, ptr); err != nil {
				return err
			}
		}
		if !hitBatch || lastKey == math.MaxInt64 {
			return nil
		}
		nextKey = lastKey + 1
		seekFromNext = true
	}
}

type dropColBatchItem struct {
	rowKey      int64
	newRowBytes []byte
	hasToast    bool
	dropPtr     record.ToastPointer
}

func dropColumnDDL(st *execState, tableName, colName string) error {
	oldTbl, ok := st.sctx.WCat.Current().Table(tableName)
	var droppedIdx int
	if ok {
		_, droppedIdx, ok = oldTbl.Column(colName)
	}
	_, droppedIndexes, err := st.sctx.WCat.DropColumn(st.ctx, tableName, colName)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: column %s.%s", ErrNotFound, tableName, colName)
	}
	newTbl, ok := st.sctx.WCat.Current().Table(tableName)
	if !ok {
		return fmt.Errorf("%w: table %q", ErrNotFound, tableName)
	}

	oldSchema := oldTbl.RecordSchema()
	newSchema := newTbl.RecordSchema()
	tblBT := btree.Table{
		Root:          newTbl.RootPageID,
		MaxValueBytes: st.maxValueBytes,
	}

	if err := rewriteRowsForDropColumn(st, tblBT, oldSchema, newSchema, droppedIdx); err != nil {
		return err
	}
	for _, idx := range droppedIndexes {
		idxBT := btree.Index{
			Root:          idx.RootPageID,
			Unique:        idx.Unique,
			MaxValueBytes: st.maxValueBytes,
		}
		if err := idxBT.Drop(st.ctx, st.sctx.RW); err != nil {
			return err
		}
	}
	return nil
}

func rewriteRowsForDropColumn(
	st *execState,
	tblBT btree.Table,
	oldSchema, newSchema *record.Schema,
	droppedIdx int,
) error {
	var nextKey int64
	seekFromNext := false
	batch := make([]dropColBatchItem, 0, ddlRowBatchLimit)
	valsBuf := make([]record.Value, 0, oldSchema.NumColumns())
	newVals := make([]record.Value, newSchema.NumColumns())

	for {
		batch = batch[:0]
		cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
		if err != nil {
			return err
		}
		var ok bool
		if seekFromNext {
			ok, err = cur.Seek(st.ctx, nextKey)
		} else {
			ok, err = cur.First(st.ctx)
		}
		if err != nil {
			_ = cur.Close()
			return err
		}
		if !ok {
			_ = cur.Close()
			return nil
		}

		var lastKey int64
		hitBatch := false
		for ok {
			lastKey = cur.Key()
			rowBytes, err := cur.Value(st.ctx)
			if err != nil {
				_ = cur.Close()
				return err
			}
			vals, err := record.DecodeRow(rowBytes, oldSchema, valsBuf[:0])
			if err != nil {
				_ = cur.Close()
				return err
			}
			valsBuf = vals

			item := dropColBatchItem{rowKey: lastKey}
			if vals[droppedIdx].IsToast() {
				item.hasToast = true
				item.dropPtr = vals[droppedIdx].Toast()
			}
			outPos := 0
			for i, v := range vals {
				if i == droppedIdx {
					continue
				}
				newVals[outPos] = v
				outPos++
			}
			enc, err := record.EncodeRow(nil, newSchema, newVals)
			if err != nil {
				_ = cur.Close()
				return err
			}
			item.newRowBytes = enc
			batch = append(batch, item)

			ok, err = cur.Next(st.ctx)
			if err != nil {
				_ = cur.Close()
				return err
			}
			if ok && len(batch) >= ddlRowBatchLimit {
				hitBatch = true
				break
			}
		}
		_ = cur.Close()

		for _, item := range batch {
			if err := tblBT.Put(st.ctx, st.sctx.RW, item.rowKey, item.newRowBytes); err != nil {
				return err
			}
			if item.hasToast {
				if err := record.FreeToast(st.ctx, st.sctx.RW, item.dropPtr); err != nil {
					return err
				}
			}
		}
		if !hitBatch || lastKey == math.MaxInt64 {
			return nil
		}
		nextKey = lastKey + 1
		seekFromNext = true
	}
}
