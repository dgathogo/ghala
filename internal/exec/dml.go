package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/sema"
	"github.com/dgathogo/zenithdb/internal/telemetry"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// DMLExecutor executes insert, pipelined update, and pipelined delete against table storage.
// DMLExecutor executes insert, update, and delete statements.
type DMLExecutor struct {
	Provider  TableProvider
	WALWriter *wal.Writer
	TxID      uint32

	// Catalog resolves declared enum values for composite leaf index keys;
	// may be nil (leaf enum keys then fail loudly rather than silently
	// mis-ordering).
	Catalog *catalog.Catalog

	// DeferCommit, when set, keeps the executor from writing the WAL terminal
	// commit mark: the enclosing transaction's own Commit/Rollback terminates
	// the transaction's frames, so a rollback discards them at recovery.
	DeferCommit bool
}

// NewDMLExecutor creates a DMLExecutor.
func NewDMLExecutor(provider TableProvider, w *wal.Writer, txID uint32) *DMLExecutor {
	return &DMLExecutor{
		Provider:  provider,
		WALWriter: w,
		TxID:      txID,
	}
}

// schemaProvider adapts the executor's table provider to sema.SchemaProvider.
func (e *DMLExecutor) schemaProvider() sema.SchemaProvider {
	return NewSchemaProvider(e.Provider, e.Catalog)
}

// columnExists reports whether a column name matches a schema column exactly
// (case-insensitively).
func columnExists(schema []string, col string) bool {
	for _, c := range schema {
		if strings.EqualFold(c, col) {
			return true
		}
	}
	return false
}

// Execute applies a DML statement (insert, update, delete) and returns the number of affected rows.
func (e *DMLExecutor) Execute(stmt prql.Statement, params ...any) (int64, error) {
	if stmt == nil {
		return 0, errors.New("cannot execute nil DML statement")
	}
	if e.Provider == nil {
		return 0, errors.New("cannot execute DML without table provider")
	}

	switch s := stmt.(type) {
	case *prql.InsertStmt:
		return e.executeInsert(s, params...)
	case *prql.UpdateStmt:
		return e.executeUpdate(s, params...)
	case *prql.DeleteStmt:
		return e.executeDelete(s, params...)
	default:
		return 0, fmt.Errorf("unsupported DML statement type %T", stmt)
	}
}

// indexKeyForValues encodes the index key an index sees for the given row.
// ok is false for NULL values, which indexes exclude by contract.
func indexKeyForValues(
	table *TableData,
	cat *catalog.Catalog,
	idx IndexMeta,
	row []any,
) ([]byte, bool, error) {
	val, meta, err := ResolveIndexedValue(table, row, idx.Column, cat)
	if err != nil {
		return nil, false, err
	}
	return index.EncodeIndexKey(meta.KeyMeta(), val)
}

// rebuildIndexTree refills an existing index tree from the table's current
// rows. Delete compaction shifts row positions, so surgical maintenance by
// row index is incorrect after a delete; clearing and re-inserting is. The
// tree keeps its page chain and allocator, so a rebuild that outgrows the
// chain still splits cleanly.
func rebuildIndexTree(
	table *TableData,
	cat *catalog.Catalog,
	idx IndexMeta,
	tree *index.Tree,
) error {
	if err := tree.Clear(); err != nil {
		return err
	}
	for i, row := range table.Rows {
		key, ok, err := indexKeyForValues(table, cat, idx, row)
		if err != nil || !ok {
			continue
		}
		if err := tree.Insert(key, page.RowID(uint64(i+1))); err != nil {
			return err
		}
	}
	return nil
}

func (e *DMLExecutor) executeInsert(stmt *prql.InsertStmt, params ...any) (int64, error) {
	table, err := e.Provider.GetTable(stmt.Table)
	if err != nil {
		return 0, err
	}

	cols, err := e.schemaProvider().Schema(stmt.Table)
	if err != nil {
		return 0, err
	}

	evalCtx := &EvalContext{Params: params}
	var newRows [][]any

	for _, row := range stmt.Rows {
		rowSlice := make([]any, len(table.Schema))
		// First pass: collect direct and dotted field assignments
		for colName, expr := range row.Fields {
			resolved, err := sema.ResolveExpr(expr, cols)
			if err != nil {
				return 0, err
			}
			val, err := Eval(resolved, evalCtx)
			if err != nil {
				return 0, err
			}

			// Direct column match first
			colIdx := -1
			for i, col := range table.Schema {
				if strings.EqualFold(col, colName) {
					colIdx = i
					break
				}
			}
			if colIdx >= 0 {
				rowSlice[colIdx] = val
				continue
			}

			if strings.Contains(colName, ".") {
				parts := strings.SplitN(colName, ".", 2)
				parentName := parts[0]
				leafName := parts[1]

				parentIdx := -1
				for i, col := range table.Schema {
					if strings.EqualFold(col, parentName) {
						parentIdx = i
						break
					}
				}
				if parentIdx == -1 {
					return 0, fmt.Errorf("column %q not found in table %q", colName, stmt.Table)
				}

				var meta ColumnMeta
				if parentIdx < len(table.ColumnMeta) {
					meta = table.ColumnMeta[parentIdx]
				}
				// Find field ID in composite metadata
				var fid catalog.FieldID
				for _, f := range meta.CompositeFields {
					if strings.EqualFold(f.Name, leafName) {
						fid = f.ID
						break
					}
				}

				cv, ok := rowSlice[parentIdx].(*CompositeValue)
				if !ok || cv == nil {
					fnMap := make(map[string]catalog.FieldID, len(meta.CompositeFields))
					for _, f := range meta.CompositeFields {
						fnMap[strings.ToLower(f.Name)] = f.ID
					}
					cv = &CompositeValue{
						TypeID:     meta.TypeID,
						Fields:     make(map[catalog.FieldID]any),
						FieldNames: fnMap,
					}
					rowSlice[parentIdx] = cv
				}
				if fid != 0 {
					cv.Fields[fid] = val
				}
				continue
			}

			return 0, fmt.Errorf("column %q not found in table %q", colName, stmt.Table)
		}

		// Enforce schema constraints and type validation if column metadata is configured
		for i, colName := range table.Schema {
			val := rowSlice[i]
			var meta ColumnMeta
			if i < len(table.ColumnMeta) {
				meta = table.ColumnMeta[i]
			} else {
				meta = ColumnMeta{Name: colName, IsNullable: true}
			}

			convertedVal, err := ValidateAndConvertValue(meta, val)
			if err != nil {
				return 0, err
			}
			rowSlice[i] = convertedVal
			val = convertedVal

			isPrimary := meta.IsPrimary
			if isPrimary {
				// Check against existing rows
				table.ReadLock()
				for _, existingRow := range table.Rows {
					if i < len(existingRow) && compareValues(existingRow[i], val) == 0 {
						table.ReadUnlock()
						return 0, fmt.Errorf(
							"%w: duplicate primary key value %v for column %q",
							ErrConstraintViolation,
							val,
							colName,
						)
					}
				}
				table.ReadUnlock()

				// Check against prior rows in this batch
				for _, priorRow := range newRows {
					if i < len(priorRow) && compareValues(priorRow[i], val) == 0 {
						return 0, fmt.Errorf(
							"%w: duplicate primary key value %v in insert batch for column %q",
							ErrConstraintViolation,
							val,
							colName,
						)
					}
				}
			}
		}

		newRows = append(newRows, rowSlice)
	}

	table.WriteLock()
	// Unique validation against live indexes before any mutation.
	for _, r := range newRows {
		for _, idx := range table.Indexes {
			if !idx.IsUnique {
				continue
			}
			tree := table.IndexTrees[idx.Name]
			if tree == nil {
				continue
			}
			key, ok, kerr := indexKeyForValues(table, e.Catalog, idx, r)
			if kerr != nil {
				table.WriteUnlock()
				return 0, kerr
			}
			if !ok {
				continue
			}
			ids, lerr := tree.LookupAll(key)
			if lerr != nil {
				table.WriteUnlock()
				return 0, lerr
			}
			if len(ids) > 0 {
				table.WriteUnlock()
				return 0, fmt.Errorf(
					"%w: duplicate value for unique index %q",
					ErrConstraintViolation,
					idx.Name,
				)
			}
		}
	}

	// Serialize all payloads first, then append to the heap chain with
	// overflow. Each touched page is framed so WAL replay restores it.
	payloads := make([][]byte, 0, len(newRows))
	for _, r := range newRows {
		payload, err := serializeRow(table, r)
		if err != nil {
			table.WriteUnlock()
			return 0, err
		}
		payloads = append(payloads, payload)
	}
	touched, err := table.heapAppendPayloads(payloads)
	if err != nil {
		table.WriteUnlock()
		return 0, err
	}
	// The appended rows land at indices len(Rows)..len(Rows)+n-1; capture the
	// base BEFORE the append (evaluate-before-append) so key maintenance
	// assigns each row its 1-based position.
	firstNew := len(table.Rows)
	table.Rows = append(table.Rows, newRows...)

	// Key maintenance for the appended rows.
	for i := range newRows {
		rowID := page.RowID(uint64(firstNew + i + 1))
		for _, idx := range table.Indexes {
			tree := table.IndexTrees[idx.Name]
			if tree == nil {
				continue
			}
			key, ok, kerr := indexKeyForValues(table, e.Catalog, idx, newRows[i])
			if kerr != nil {
				table.WriteUnlock()
				return 0, kerr
			}
			if !ok {
				continue
			}
			if ierr := tree.Insert(key, rowID); ierr != nil {
				table.WriteUnlock()
				return 0, ierr
			}
		}
	}
	inserted := int64(len(newRows))
	table.WriteUnlock()

	if e.WALWriter != nil {
		for _, pos := range touched {
			sp := table.Heaps[pos]
			frame := wal.NewFrame(
				0,
				e.TxID,
				page.ID(table.HeapIDs[pos]),
				wal.FrameTypePageWrite,
				page.PageSize,
			)
			lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
			if err != nil {
				return 0, err
			}
			sp.SetPageLSN(lsn)
		}

		if e.DeferCommit {
			return inserted, nil
		}
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return inserted, nil
}

func (e *DMLExecutor) executeUpdate(stmt *prql.UpdateStmt, params ...any) (int64, error) {
	table, err := e.Provider.GetTable(stmt.Source.Source)
	if err != nil {
		return 0, err
	}

	// Validate target column names
	for _, assign := range stmt.Assignments {
		if !columnExists(table.Schema, assign.Name) {
			return 0, fmt.Errorf("column %q not found in table %q", assign.Name, stmt.Source.Source)
		}
	}

	cols, err := e.schemaProvider().Schema(stmt.Source.Source)
	if err != nil {
		return 0, err
	}
	resolvedAssigns := make([]ir.Assignment, len(stmt.Assignments))
	for i, assign := range stmt.Assignments {
		v, err := sema.ResolveExpr(assign.Value, cols)
		if err != nil {
			return 0, err
		}
		resolvedAssigns[i] = ir.Assignment{Name: assign.Name, Value: v}
	}

	p, err := sema.Resolve(&stmt.Source, e.schemaProvider())
	if err != nil {
		return 0, err
	}
	plan, err := BuildPlan(p, e.Provider, params)
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	evalCtx := &EvalContext{Params: params}

	type cellUpdate struct {
		rowIdx int
		colIdx int
		newVal any
	}
	var cellUpdates []cellUpdate
	var updated int64

	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return 0, err
		}

		rowIDVal := uint64(tup.RowID)
		if rowIDVal == 0 || rowIDVal > uint64(len(table.Rows)) || rowIDVal > math.MaxInt {
			continue
		}
		rowIdx := int(rowIDVal) - 1

		evalCtx.Tuple = tup
		for _, assign := range resolvedAssigns {
			colIdx := -1
			for i, col := range table.Schema {
				if strings.EqualFold(col, assign.Name) {
					colIdx = i
					break
				}
			}
			if colIdx >= 0 {
				newVal, err := Eval(assign.Value, evalCtx)
				if err != nil {
					return 0, err
				}
				var meta ColumnMeta
				if colIdx < len(table.ColumnMeta) {
					meta = table.ColumnMeta[colIdx]
				} else {
					meta = ColumnMeta{Name: assign.Name, IsNullable: true}
				}
				convertedVal, err := ValidateAndConvertUpdateValue(meta, newVal)
				if err != nil {
					return 0, err
				}
				cellUpdates = append(
					cellUpdates,
					cellUpdate{rowIdx: rowIdx, colIdx: colIdx, newVal: convertedVal},
				)
			}
		}
		updated++
	}

	table.WriteLock()
	// Surgical index key maintenance: capture old values before mutation,
	// validate unique conflicts before any change, then apply key changes
	// after the row mutation. Row positions are stable under update.
	type keyChange struct {
		idxName string
		rowID   page.RowID
		oldKey  []byte
		oldOK   bool
		newKey  []byte
		newOK   bool
	}
	var keyChanges []keyChange
	for _, cu := range cellUpdates {
		if cu.rowIdx >= len(table.Rows) || cu.colIdx >= len(table.Schema) {
			continue
		}
		for _, idx := range table.Indexes {
			if !strings.EqualFold(idx.Column, table.Schema[cu.colIdx]) {
				continue
			}
			tree := table.IndexTrees[idx.Name]
			if tree == nil {
				continue
			}
			oldKey, oldOK, oerr := indexKeyForValues(table, e.Catalog, idx, table.Rows[cu.rowIdx])
			if oerr != nil {
				table.WriteUnlock()
				return 0, oerr
			}
			newRow := append([]any(nil), table.Rows[cu.rowIdx]...)
			newRow[cu.colIdx] = cu.newVal
			newKey, newOK, nerr := indexKeyForValues(table, e.Catalog, idx, newRow)
			if nerr != nil {
				table.WriteUnlock()
				return 0, nerr
			}
			rowID := page.RowID(uint64(cu.rowIdx + 1))
			if newOK && idx.IsUnique {
				if existingIDs, lerr := tree.LookupAll(newKey); lerr == nil {
					conflict := false
					for _, ex := range existingIDs {
						if ex != rowID {
							conflict = true
							break
						}
					}
					if conflict {
						table.WriteUnlock()
						return 0, fmt.Errorf(
							"%w: duplicate value for unique index %q",
							ErrConstraintViolation,
							idx.Name,
						)
					}
				}
			}
			keyChanges = append(keyChanges, keyChange{
				idxName: idx.Name,
				rowID:   rowID,
				oldKey:  oldKey,
				oldOK:   oldOK,
				newKey:  newKey,
				newOK:   newOK,
			})
		}
	}

	for _, cu := range cellUpdates {
		if cu.rowIdx < len(table.Rows) {
			// If target column is composite and partial composite update is provided, preserve other leaves
			targetMeta := ColumnMeta{}
			if cu.colIdx < len(table.ColumnMeta) {
				targetMeta = table.ColumnMeta[cu.colIdx]
			}
			if len(targetMeta.CompositeFields) > 0 {
				oldComp, okOld := table.Rows[cu.rowIdx][cu.colIdx].(*CompositeValue)
				newComp, okNew := cu.newVal.(*CompositeValue)
				if okOld && oldComp != nil && okNew && newComp != nil && !newComp.Null {
					merged := &CompositeValue{
						TypeID: targetMeta.TypeID,
						Fields: make(map[catalog.FieldID]any, len(targetMeta.CompositeFields)),
					}
					for _, f := range targetMeta.CompositeFields {
						merged.Fields[f.ID] = oldComp.Fields[f.ID]
					}
					for fid, v := range newComp.Fields {
						merged.Fields[fid] = v
					}
					table.Rows[cu.rowIdx][cu.colIdx] = merged
					continue
				}
			}
			table.Rows[cu.rowIdx][cu.colIdx] = cu.newVal
		}
	}
	payloads := make([][]byte, 0, len(table.Rows))
	for _, r := range table.Rows {
		payload, err := serializeRow(table, r)
		if err != nil {
			table.WriteUnlock()
			return 0, err
		}
		payloads = append(payloads, payload)
	}
	if err := table.heapReplaceAll(payloads); err != nil {
		table.WriteUnlock()
		return 0, err
	}

	// Apply surgical key changes captured before the mutation.
	for _, kc := range keyChanges {
		tree := table.IndexTrees[kc.idxName]
		if tree == nil {
			continue
		}
		if kc.oldOK {
			if err := tree.Delete(kc.oldKey); err != nil {
				table.WriteUnlock()
				return 0, err
			}
		}
		if kc.newOK {
			if ierr := tree.Insert(kc.newKey, kc.rowID); ierr != nil {
				table.WriteUnlock()
				return 0, ierr
			}
		}
	}
	table.WriteUnlock()

	if e.WALWriter != nil {
		for i, sp := range table.Heaps {
			frame := wal.NewFrame(
				0,
				e.TxID,
				page.ID(table.HeapIDs[i]),
				wal.FrameTypePageWrite,
				page.PageSize,
			)
			lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
			if err != nil {
				return 0, err
			}
			sp.SetPageLSN(lsn)
		}

		if e.DeferCommit {
			return updated, nil
		}
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return updated, nil
}

func (e *DMLExecutor) executeDelete(stmt *prql.DeleteStmt, params ...any) (int64, error) {
	table, err := e.Provider.GetTable(stmt.Source.Source)
	if err != nil {
		return 0, err
	}

	// Unconditional delete
	if len(stmt.Source.Transforms) == 0 {
		table.WriteLock()
		deleted := int64(len(table.Rows))
		table.Rows = nil
		if err := table.heapReplaceAll(nil); err != nil {
			table.WriteUnlock()
			return 0, err
		}
		for name := range table.IndexTrees {
			old := table.IndexTrees[name]
			table.IndexTrees[name] = index.NewTree(old.HeadID(), old.Allocator())
		}
		table.WriteUnlock()
		if e.WALWriter != nil {
			for i, sp := range table.Heaps {
				frame := wal.NewFrame(
					0,
					e.TxID,
					page.ID(table.HeapIDs[i]),
					wal.FrameTypePageWrite,
					page.PageSize,
				)
				lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
				if err != nil {
					return 0, err
				}
				sp.SetPageLSN(lsn)
			}

			if e.DeferCommit {
				return deleted, nil
			}
			if err := e.WALWriter.Commit(e.TxID); err != nil {
				return 0, err
			}
		}
		return deleted, nil
	}

	// Filtered delete
	p, err := sema.Resolve(&stmt.Source, e.schemaProvider())
	if err != nil {
		return 0, err
	}
	plan, err := BuildPlan(p, e.Provider, params)
	if err != nil {
		return 0, err
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	toDelete := make(map[int]bool)
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return 0, err
		}
		rowIDVal := uint64(tup.RowID)
		if rowIDVal > 0 && rowIDVal <= uint64(len(table.Rows)) && rowIDVal <= math.MaxInt {
			rowIdx := int(rowIDVal) - 1
			toDelete[rowIdx] = true
		}
	}

	table.WriteLock()
	var newRows [][]any
	for i, r := range table.Rows {
		if !toDelete[i] {
			newRows = append(newRows, r)
		}
	}
	deleted := int64(len(toDelete))
	table.Rows = newRows
	payloads := make([][]byte, 0, len(newRows))
	for _, r := range newRows {
		payload, err := serializeRow(table, r)
		if err != nil {
			table.WriteUnlock()
			return 0, err
		}
		payloads = append(payloads, payload)
	}
	if err := table.heapReplaceAll(payloads); err != nil {
		table.WriteUnlock()
		return 0, err
	}
	// Delete compaction shifts row positions, so index trees are rebuilt
	// rather than surgically maintained.
	for _, idx := range table.Indexes {
		if table.IndexTrees == nil {
			break
		}
		if _, live := table.IndexTrees[idx.Name]; live {
			if err := rebuildIndexTree(
				table,
				e.Catalog,
				idx,
				table.IndexTrees[idx.Name],
			); err != nil {
				table.WriteUnlock()
				return 0, err
			}
		}
	}
	table.WriteUnlock()

	if e.WALWriter != nil {
		for i, sp := range table.Heaps {
			frame := wal.NewFrame(
				0,
				e.TxID,
				page.ID(table.HeapIDs[i]),
				wal.FrameTypePageWrite,
				page.PageSize,
			)
			lsn, err := e.WALWriter.AppendFrame(frame, sp.Data())
			if err != nil {
				return 0, err
			}
			sp.SetPageLSN(lsn)
		}

		if e.DeferCommit {
			return deleted, nil
		}
		if err := e.WALWriter.Commit(e.TxID); err != nil {
			return 0, err
		}
	}

	return deleted, nil
}

// RebuildPage re-serializes the table's rows into the heap chain. Used by
// transaction rollback: the aborted WAL frames are discarded at recovery, so
// the page images that reach disk must not retain uncommitted slots. A row
// that fails re-serialization was serialized successfully at write time, so
// failure here is a corruption signal, not a normal path.
func (t *TableData) RebuildPage() {
	payloads := make([][]byte, 0, len(t.Rows))
	for _, r := range t.Rows {
		payload, err := serializeRow(t, r)
		if err != nil {
			telemetry.Default.RecordError()
			continue
		}
		payloads = append(payloads, payload)
	}
	if err := t.heapReplaceAll(payloads); err != nil {
		telemetry.Default.RecordError()
	}
}

func serializeRow(table *TableData, values []any) ([]byte, error) {
	// Preallocate exact physical capacity: composites expand to one leaf per
	// declared field, scalars contribute one leaf each. serializeRow runs per
	// row on insert/update/delete, so per-row growth reallocations add up.
	leafCap := len(values)
	parentCap := 0
	if len(table.ColumnMeta) == len(values) {
		leafCap = 0
		for _, cm := range table.ColumnMeta {
			if len(cm.CompositeFields) > 0 {
				leafCap += len(cm.CompositeFields)
				parentCap++
			} else {
				leafCap++
			}
		}
	}
	colTypes := make([]encoding.TypeID, 0, leafCap)
	encodedValues := make([]any, 0, leafCap)
	var parentNulls []bool
	if parentCap > 0 {
		parentNulls = make([]bool, 0, parentCap)
	}

	if len(table.ColumnMeta) == len(values) {
		for i, val := range values {
			if i >= len(table.ColumnMeta) {
				break
			}
			cm := table.ColumnMeta[i]

			// Composite columns flatten into one physical leaf per declared field,
			// in declaration order. A NULL parent contributes NULL leaves plus a
			// parent-null flag so parent-NULL vs leaf-NULL survives the round trip.
			if len(cm.CompositeFields) > 0 {
				cv, _ := val.(*CompositeValue)
				parentNull := cv == nil || cv.Null
				parentNulls = append(parentNulls, parentNull)
				for _, f := range cm.CompositeFields {
					colTypes = append(colTypes, f.TypeID)
					if parentNull {
						encodedValues = append(encodedValues, nil)
					} else {
						encodedValues = append(encodedValues, cv.Fields[f.ID])
					}
				}
				continue
			}

			typeID := cm.TypeID
			if typeID == 0 {
				typeID = inferTypeID(val)
			}

			// Convert string to EnumValue if column is an enum
			encoded := val
			if (typeID >= encoding.FirstUserTypeID || typeID == encoding.TypeEnum) && len(cm.EnumValues) > 0 {
				if str, ok := val.(string); ok {
					foundIdx := -1
					for idx, v := range cm.EnumValues {
						if strings.EqualFold(v, str) {
							foundIdx = idx
							break
						}
					}
					if foundIdx >= 0 {
						encoded = encoding.EnumValue{
							TypeID: typeID,
							Index:  uint16(foundIdx),
						}
					}
				}
			}
			colTypes = append(colTypes, typeID)
			encodedValues = append(encodedValues, encoded)
		}
	} else {
		for _, v := range values {
			colTypes = append(colTypes, inferTypeID(v))
			encodedValues = append(encodedValues, v)
		}
	}

	schema := encoding.RowSchema{Columns: colTypes, ParentCount: len(parentNulls)}
	var buf [page.PageSize]byte
	n, err := encoding.EncodeRow(buf[:], schema, encodedValues, parentNulls)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out, nil
}

func inferTypeID(v any) encoding.TypeID {
	switch v.(type) {
	case int, int64, int32, uint, uint64, uint32:
		return encoding.TypeInt
	case float64, float32:
		return encoding.TypeDouble
	case bool:
		return encoding.TypeBoolean
	case string:
		return encoding.TypeVarchar
	case []byte:
		return encoding.TypeBlob
	case encoding.UUID:
		return encoding.TypeUUID
	case encoding.TimestampTZ:
		return encoding.TypeTimestampTZ
	case encoding.Decimal:
		return encoding.TypeDecimal
	case encoding.EnumValue:
		return encoding.TypeEnum
	default:
		return encoding.TypeVarchar
	}
}
