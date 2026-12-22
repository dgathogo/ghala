package stmt

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const (
	fkSpoolRowBytes     = 16
	fkVisitedEntryBytes = 64
)

type incomingFK struct {
	childTbl    *catalog.TableDef
	fk          catalog.ForeignKeyDef
	childColIdx int
	refColIdx   int
}

func tableHasIncomingCascade(incoming []incomingFK) bool {
	for i := range incoming {
		if strings.EqualFold(incoming[i].fk.OnDelete, "cascade") {
			return true
		}
	}
	return false
}

type cascadeKey struct {
	table  string
	rowKey int64
}

type cascadeDeleteState struct {
	visited  map[cascadeKey]struct{}
	mem      *eval.MemoryAccount
	reserved int64
}

func newCascadeDeleteState(mem *eval.MemoryAccount) *cascadeDeleteState {
	return &cascadeDeleteState{
		mem: mem,
	}
}

func (s *cascadeDeleteState) release() {
	if s.reserved > 0 && s.mem != nil {
		s.mem.Release(s.reserved)
		s.reserved = 0
	}
	s.visited = nil
}

func (s *cascadeDeleteState) markVisited(table string, rowKey int64) error {
	k := cascadeKey{table: strings.ToLower(table), rowKey: rowKey}
	if _, exists := s.visited[k]; exists {
		return nil
	}
	entryBytes := fkVisitedEntryBytes + int64(len(k.table))
	if s.mem != nil {
		if err := s.mem.Reserve(entryBytes); err != nil {
			return err
		}
		s.reserved += entryBytes
	}
	if s.visited == nil {
		s.visited = make(map[cascadeKey]struct{})
	}
	s.visited[k] = struct{}{}
	return nil
}

func (s *cascadeDeleteState) isVisited(table string, rowKey int64) bool {
	_, ok := s.visited[cascadeKey{table: strings.ToLower(table), rowKey: rowKey}]
	return ok
}

func (st *execState) getIncomingFKs(cat *catalog.Catalog, parentTbl *catalog.TableDef) []incomingFK {
	key := strings.ToLower(parentTbl.Name)
	if st.fkCache != nil {
		if cached, ok := st.fkCache[key]; ok {
			return cached
		}
	}
	var out []incomingFK
	for _, childTbl := range cat.Tables() {
		for _, fk := range childTbl.ForeignKeys {
			if !strings.EqualFold(fk.ReferencedTable, parentTbl.Name) {
				continue
			}
			_, childColIdx, hasChild := childTbl.Column(fk.ColumnName)
			_, refColIdx, hasRef := parentTbl.Column(fk.ReferencedColumn)
			if !hasChild || !hasRef {
				continue
			}
			out = append(out, incomingFK{
				childTbl:    childTbl,
				fk:          fk,
				childColIdx: childColIdx,
				refColIdx:   refColIdx,
			})
		}
	}
	if st.fkCache == nil {
		st.fkCache = make(map[string][]incomingFK)
	}
	st.fkCache[key] = out
	return out
}

func validateChildForeignKeys(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	vals []record.Value,
) error {
	if len(tbl.ForeignKeys) == 0 {
		return nil
	}
	schema := tbl.RecordSchema()
	for _, fk := range tbl.ForeignKeys {
		_, colIdx, ok := tbl.Column(fk.ColumnName)
		if !ok {
			return fmt.Errorf("%w: foreign key column %s.%s not found", catalog.ErrNotFound, tbl.Name, fk.ColumnName)
		}
		fkVal := vals[colIdx]
		if fkVal.IsNull() {
			// SQL MATCH SIMPLE: NULL FK values bypass parent existence checks.
			continue
		}
		relFK := func() {}
		if fkVal.IsToast() {
			var err error
			fkVal, relFK, err = detoastSingleCol(
				st.ctx, st.sctx.RW, st.mem, schema, colIdx, fkVal, st.maxValueBytes,
			)
			if err != nil {
				return err
			}
		}
		exists, err := parentRowExists(st, cat, fk, fkVal)
		relFK()
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf(
				"%w: %s.%s references missing %s.%s",
				ErrForeignKeyViolation,
				tbl.Name,
				fk.ColumnName,
				fk.ReferencedTable,
				fk.ReferencedColumn,
			)
		}
	}
	return nil
}

func parentRowExists(
	st *execState,
	cat *catalog.Catalog,
	fk catalog.ForeignKeyDef,
	fkVal record.Value,
) (bool, error) {
	parentTbl, ok := cat.Table(fk.ReferencedTable)
	if !ok {
		return false, fmt.Errorf("%w: referenced table %q", catalog.ErrNotFound, fk.ReferencedTable)
	}
	refCol, refIdx, ok := parentTbl.Column(fk.ReferencedColumn)
	if !ok {
		return false, fmt.Errorf(
			"%w: referenced column %s.%s",
			catalog.ErrNotFound,
			parentTbl.Name,
			fk.ReferencedColumn,
		)
	}
	lookupVal, compatible := coerceKeyLookupValue(fkVal, refCol.Type)
	if !compatible {
		return false, nil
	}

	if parentTbl.ClusteredPK && strings.EqualFold(parentTbl.PKColumns[0], refCol.Name) {
		tblBT := btree.Table{Root: parentTbl.RootPageID, MaxValueBytes: st.maxValueBytes}
		return tblBT.Has(st.ctx, st.sctx.RW, lookupVal.Int64())
	}

	if idx := findLeadingColIndex(parentTbl, refCol.Name); idx != nil {
		return indexContainsKey(st, idx, refCol, lookupVal)
	}

	found, _, release, err := scanTableMatchingCol(st, parentTbl, refIdx, refCol, lookupVal, true)
	release()
	return found, err
}

func validateParentKeyUpdateRestrict(
	st *execState,
	cat *catalog.Catalog,
	parentTbl *catalog.TableDef,
	oldVals, newVals []record.Value,
) error {
	incoming := st.getIncomingFKs(cat, parentTbl)
	if len(incoming) == 0 {
		return nil
	}
	schema := parentTbl.RecordSchema()
	for _, inc := range incoming {
		oldVal := oldVals[inc.refColIdx]
		if oldVal.IsNull() {
			continue
		}
		refCol := parentTbl.Columns[inc.refColIdx]
		var err error
		relOld := func() {}
		if oldVal.IsToast() {
			oldVal, relOld, err = detoastSingleCol(
				st.ctx, st.sctx.RW, st.mem, schema, inc.refColIdx, oldVal, st.maxValueBytes,
			)
			if err != nil {
				return err
			}
		}
		newVal := newVals[inc.refColIdx]
		relNew := func() {}
		if newVal.IsToast() {
			newVal, relNew, err = detoastSingleCol(
				st.ctx, st.sctx.RW, st.mem, schema, inc.refColIdx, newVal, st.maxValueBytes,
			)
			if err != nil {
				relOld()
				return err
			}
		}
		if !newVal.IsNull() {
			tri, _, err := valcmp.Compare3VL(oldVal, newVal, valcmp.CompareOptions{
				LeftEnumID:  refCol.EnumID,
				RightEnumID: refCol.EnumID,
			})
			relNew()
			if err != nil {
				relOld()
				return err
			}
			if tri == valcmp.TriTrue {
				relOld()
				continue
			}
		} else {
			relNew()
		}

		exists, _, release, err := findReferencingChildRows(st, inc.childTbl, inc.childColIdx, oldVal, true)
		release()
		relOld()
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf(
				"%w: cannot update %s.%s referenced by %s.%s",
				ErrForeignKeyViolation,
				parentTbl.Name,
				inc.fk.ReferencedColumn,
				inc.childTbl.Name,
				inc.fk.ColumnName,
			)
		}
	}
	return nil
}

func handleParentDeleteFKs(
	st *execState,
	cat *catalog.Catalog,
	parentTbl *catalog.TableDef,
	refVals []record.Value,
	depth int,
	state *cascadeDeleteState,
) error {
	incoming := st.getIncomingFKs(cat, parentTbl)
	if len(incoming) == 0 {
		return nil
	}

	// Pass 1: Enforce all RESTRICT / NO ACTION constraints before any child mutations.
	for _, inc := range incoming {
		action := strings.ToLower(inc.fk.OnDelete)
		if action != "" && action != "restrict" && action != "no action" {
			continue
		}
		refVal := refVals[inc.refColIdx]
		if refVal.IsNull() {
			continue
		}
		exists, _, release, err := findReferencingChildRows(st, inc.childTbl, inc.childColIdx, refVal, true)
		release()
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf(
				"%w: cannot delete %s row referenced by %s.%s",
				ErrForeignKeyViolation,
				parentTbl.Name,
				inc.childTbl.Name,
				inc.fk.ColumnName,
			)
		}
	}

	// Pass 2: Execute SET NULL and CASCADE actions.
	for _, inc := range incoming {
		action := strings.ToLower(inc.fk.OnDelete)
		if action != "set null" && action != "cascade" {
			continue
		}
		refVal := refVals[inc.refColIdx]
		if refVal.IsNull() {
			continue
		}
		if err := applyParentDeleteAction(st, cat, inc, action, refVal, depth, state); err != nil {
			return err
		}
	}
	return nil
}

func applyParentDeleteAction(
	st *execState,
	cat *catalog.Catalog,
	inc incomingFK,
	action string,
	refVal record.Value,
	depth int,
	state *cascadeDeleteState,
) error {
	_, childKeys, release, err := findReferencingChildRows(st, inc.childTbl, inc.childColIdx, refVal, false)
	if err != nil {
		release()
		return err
	}
	defer release()

	if len(childKeys) == 0 {
		return nil
	}

	childTbl := inc.childTbl
	childCol := childTbl.Columns[inc.childColIdx]
	childPRQL := cat.TablePRQLColumns(childTbl)
	childBT := btree.Table{Root: childTbl.RootPageID, MaxValueBytes: st.maxValueBytes}

	if action == "set null" {
		if !childCol.Nullable {
			return fmt.Errorf(
				"%w: %w: cannot set null on NOT NULL column %s.%s",
				ErrForeignKeyViolation,
				ErrNotNullViolation,
				childTbl.Name,
				childCol.Name,
			)
		}
		var fkColBuf [1]int
		fkColBuf[0] = inc.childColIdx
		setNullAffected := computeAffectedIndexesForCols(childTbl, fkColBuf[:])
		var childRowScratch []byte
		for _, childRK := range childKeys {
			childRowBytes, found, err := childBT.GetInto(st.ctx, st.sctx.RW, childRK, childRowScratch[:0])
			if err != nil {
				return err
			}
			childRowScratch = retainScratch(childRowScratch, childRowBytes)
			if !found {
				continue
			}
			childOldVals, err := record.DecodeRow(childRowBytes, childTbl.RecordSchema(), nil)
			if err != nil {
				return err
			}
			curFKVal := childOldVals[inc.childColIdx]
			if curFKVal.IsNull() {
				continue
			}
			relCurFK := func() {}
			if curFKVal.IsToast() {
				curFKVal, relCurFK, err = detoastSingleCol(
					st.ctx, st.sctx.RW, st.mem, childTbl.RecordSchema(), inc.childColIdx, curFKVal, st.maxValueBytes,
				)
				if err != nil {
					return err
				}
			}
			matchVal, compatible := coerceKeyLookupValue(refVal, childCol.Type)
			if !compatible {
				relCurFK()
				continue
			}
			tri, _, err := valcmp.Compare3VL(curFKVal, matchVal, valcmp.CompareOptions{
				LeftEnumID:  childCol.EnumID,
				RightEnumID: childCol.EnumID,
			})
			relCurFK()
			if err != nil {
				return err
			}
			if tri != valcmp.TriTrue {
				continue
			}

			childNewVals := slices.Clone(childOldVals)
			childNewVals[inc.childColIdx] = record.NullValue()
			var dummyRes ExecResult
			if _, err := applyRowUpdate(
				st, cat, childTbl, childPRQL, childBT, childRK, childRowBytes, childOldVals, childNewVals,
				setNullAffected, nil, nil, nil, nil, nil, true, &dummyRes,
			); err != nil {
				return err
			}
		}
		return nil
	}

	// ON DELETE CASCADE.
	if depth+1 > MaxFKCascadeDepth {
		return fmt.Errorf("%w: cascade depth exceeds %d", ErrForeignKeyViolation, MaxFKCascadeDepth)
	}
	for _, childRK := range childKeys {
		if state.isVisited(childTbl.Name, childRK) {
			continue
		}
		if _, err := deleteOneTableRow(
			st, cat, childTbl, childPRQL, childBT, childRK,
			nil, nil, nil, nil, nil, depth+1, state,
		); err != nil {
			return err
		}
	}
	return nil
}

func detoastIncomingRefCols(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	rawVals []record.Value,
) ([]record.Value, func(), error) {
	noop := func() {}
	incoming := st.getIncomingFKs(cat, tbl)
	if len(incoming) == 0 {
		return rawVals, noop, nil
	}
	out := rawVals
	cloned := false
	schema := tbl.RecordSchema()
	var releases []func()
	release := func() {
		for _, fn := range releases {
			fn()
		}
		releases = nil
	}
	for _, inc := range incoming {
		if !out[inc.refColIdx].IsToast() {
			continue
		}
		if !cloned {
			out = slices.Clone(rawVals)
			cloned = true
		}
		v, rel, err := detoastSingleCol(
			st.ctx, st.sctx.RW, st.mem, schema, inc.refColIdx, out[inc.refColIdx], st.maxValueBytes,
		)
		if err != nil {
			release()
			return nil, noop, err
		}
		releases = append(releases, rel)
		out[inc.refColIdx] = v
	}
	return out, release, nil
}

func findReferencingChildRows(
	st *execState,
	childTbl *catalog.TableDef,
	childColIdx int,
	parentVal record.Value,
	onlyCheckExists bool,
) (exists bool, keys []int64, release func(), err error) {
	noop := func() {}
	if parentVal.IsNull() {
		return false, nil, noop, nil
	}
	childCol := childTbl.Columns[childColIdx]
	lookupVal, compatible := coerceKeyLookupValue(parentVal, childCol.Type)
	if !compatible {
		return false, nil, noop, nil
	}

	if childTbl.ClusteredPK && strings.EqualFold(childTbl.PKColumns[0], childCol.Name) {
		rk := lookupVal.Int64()
		childBT := btree.Table{Root: childTbl.RootPageID, MaxValueBytes: st.maxValueBytes}
		found, err := childBT.Has(st.ctx, st.sctx.RW, rk)
		if err != nil || !found {
			return false, nil, noop, err
		}
		if onlyCheckExists {
			return true, nil, noop, nil
		}
		if err := st.mem.Reserve(fkSpoolRowBytes); err != nil {
			return false, nil, noop, err
		}
		rel := func() { st.mem.Release(fkSpoolRowBytes) }
		return true, []int64{rk}, rel, nil
	}

	if idx := findLeadingColIndex(childTbl, childCol.Name); idx != nil {
		return lookupIndexMatchingRows(st, idx, childCol, lookupVal, onlyCheckExists)
	}

	return scanTableMatchingCol(st, childTbl, childColIdx, childCol, lookupVal, onlyCheckExists)
}

func findLeadingColIndex(tbl *catalog.TableDef, colName string) *catalog.IndexDef {
	var best *catalog.IndexDef
	bestRank := 4
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		if len(idx.Keys) == 0 {
			continue
		}
		k := idx.Keys[0]
		if k.Expr != nil || k.ExprText != "" {
			continue
		}
		keyCol := k.ColumnName
		if len(k.Segments) == 1 {
			keyCol = k.Segments[0]
		} else if len(k.Segments) > 1 {
			continue
		}
		if !strings.EqualFold(keyCol, colName) {
			continue
		}
		var rank int
		switch {
		case len(idx.Keys) == 1 && idx.Unique:
			return idx
		case len(idx.Keys) == 1:
			rank = 1
		case idx.Unique:
			rank = 2
		default:
			rank = 3
		}
		if best == nil || rank < bestRank || (rank == bestRank && len(idx.Keys) < len(best.Keys)) {
			best = idx
			bestRank = rank
		}
	}
	return best
}

func indexKeyMatchesLeading(key, target []byte, exact bool) bool {
	if exact {
		return bytes.Equal(key, target)
	}
	return bytes.HasPrefix(key, target)
}

func encodeSingleKeyBytes(col catalog.ColumnDef, val record.Value) ([]byte, error) {
	rt, ok := prqlTypeToRecordType(col.Type)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported key type %s", record.ErrTypeMismatch, col.Type)
	}
	return record.EncodeKey(nil, []record.KeyColumnSpec{{Type: rt, EnumID: col.EnumID}}, []record.Value{val})
}

func indexContainsKey(st *execState, idx *catalog.IndexDef, col catalog.ColumnDef, val record.Value) (bool, error) {
	kBytes, err := encodeSingleKeyBytes(col, val)
	if err != nil {
		if errors.Is(err, record.ErrIndexKeyTooLarge) {
			return false, nil
		}
		return false, err
	}
	idxBT := btree.Index{Root: idx.RootPageID, Unique: idx.Unique, MaxValueBytes: st.maxValueBytes}
	exact := len(idx.Keys) == 1
	if idx.Unique && exact {
		_, _, found, err := idxBT.LookupUnique(st.ctx, st.sctx.RW, kBytes)
		return found, err
	}
	cur, err := idxBT.OpenCursor(st.ctx, st.sctx.RW)
	if err != nil {
		return false, err
	}
	defer func() { _ = cur.Close() }()
	ok, err := cur.Seek(st.ctx, kBytes)
	if err != nil || !ok {
		return false, err
	}
	return indexKeyMatchesLeading(cur.Key(), kBytes, exact), nil
}

func lookupIndexMatchingRows(
	st *execState,
	idx *catalog.IndexDef,
	col catalog.ColumnDef,
	val record.Value,
	onlyCheckExists bool,
) (bool, []int64, func(), error) {
	noop := func() {}
	kBytes, err := encodeSingleKeyBytes(col, val)
	if err != nil {
		if errors.Is(err, record.ErrIndexKeyTooLarge) {
			return false, nil, noop, nil
		}
		return false, nil, noop, err
	}
	idxBT := btree.Index{Root: idx.RootPageID, Unique: idx.Unique, MaxValueBytes: st.maxValueBytes}
	exact := len(idx.Keys) == 1
	if idx.Unique && exact {
		rk, _, found, err := idxBT.LookupUnique(st.ctx, st.sctx.RW, kBytes)
		if err != nil || !found {
			return false, nil, noop, err
		}
		if onlyCheckExists {
			return true, nil, noop, nil
		}
		if err := st.mem.Reserve(fkSpoolRowBytes); err != nil {
			return false, nil, noop, err
		}
		return true, []int64{rk}, func() { st.mem.Release(fkSpoolRowBytes) }, nil
	}

	cur, err := idxBT.OpenCursor(st.ctx, st.sctx.RW)
	if err != nil {
		return false, nil, noop, err
	}

	var keys []int64
	var reserved int64
	release := func() {
		if reserved > 0 {
			st.mem.Release(reserved)
			reserved = 0
		}
	}

	var keyScratch []byte
	ok, err := cur.Seek(st.ctx, kBytes)
	for err == nil && ok {
		curKey := cur.KeyInto(keyScratch[:0])
		keyScratch = retainScratch(keyScratch, curKey)
		if !indexKeyMatchesLeading(curKey, kBytes, exact) {
			break
		}
		if onlyCheckExists {
			_ = cur.Close()
			return true, nil, noop, nil
		}
		if rerr := st.mem.Reserve(fkSpoolRowBytes); rerr != nil {
			_ = cur.Close()
			release()
			return false, nil, noop, rerr
		}
		reserved += fkSpoolRowBytes
		keys = append(keys, cur.RowKey())
		ok, err = cur.Next(st.ctx)
	}
	_ = cur.Close()
	if err != nil {
		release()
		return false, nil, noop, err
	}
	return len(keys) > 0, keys, release, nil
}

func scanTableMatchingCol(
	st *execState,
	tbl *catalog.TableDef,
	colIdx int,
	col catalog.ColumnDef,
	targetVal record.Value,
	onlyCheckExists bool,
) (bool, []int64, func(), error) {
	noop := func() {}
	tblBT := btree.Table{Root: tbl.RootPageID, MaxValueBytes: st.maxValueBytes}
	cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
	if err != nil {
		return false, nil, noop, err
	}

	schema := tbl.RecordSchema()
	valsBuf := make([]record.Value, 0, schema.NumColumns())
	opts := valcmp.CompareOptions{LeftEnumID: col.EnumID, RightEnumID: col.EnumID}
	var keys []int64
	var reserved int64
	release := func() {
		if reserved > 0 {
			st.mem.Release(reserved)
			reserved = 0
		}
	}

	var rowScratch []byte
	ok, err := cur.First(st.ctx)
	for err == nil && ok {
		rk := cur.Key()
		rowBytes, verr := cur.ValueInto(st.ctx, rowScratch[:0])
		if verr != nil {
			err = verr
			break
		}
		rowScratch = retainScratch(rowScratch, rowBytes)
		vals, derr := record.DecodeRow(rowBytes, schema, valsBuf[:0])
		if derr != nil {
			err = derr
			break
		}
		valsBuf = vals

		colVal := vals[colIdx]
		if !colVal.IsNull() {
			relCol := func() {}
			if colVal.IsToast() {
				colVal, relCol, verr = detoastSingleCol(
					st.ctx, st.sctx.RW, st.mem, schema, colIdx, colVal, st.maxValueBytes,
				)
				if verr != nil {
					err = verr
					break
				}
			}
			tri, _, cerr := valcmp.Compare3VL(colVal, targetVal, opts)
			relCol()
			if cerr != nil {
				err = cerr
				break
			}
			if tri == valcmp.TriTrue {
				if onlyCheckExists {
					_ = cur.Close()
					return true, nil, noop, nil
				}
				if rerr := st.mem.Reserve(fkSpoolRowBytes); rerr != nil {
					_ = cur.Close()
					release()
					return false, nil, noop, rerr
				}
				reserved += fkSpoolRowBytes
				keys = append(keys, rk)
			}
		}
		ok, err = cur.Next(st.ctx)
	}
	_ = cur.Close()
	if err != nil {
		release()
		return false, nil, noop, err
	}
	return len(keys) > 0, keys, release, nil
}

func coerceKeyLookupValue(val record.Value, targetType ir.Type) (record.Value, bool) {
	if val.IsNull() {
		return record.Value{}, false
	}
	rt, ok := prqlTypeToRecordType(targetType)
	if !ok {
		return record.Value{}, false
	}
	if val.Type() == rt {
		return val, true
	}
	if rt == record.TypeFloat && val.Type() == record.TypeInt {
		return record.FloatValue(float64(val.Int64())), true
	}
	if rt == record.TypeInt && val.Type() == record.TypeFloat {
		f := val.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return record.Value{}, false
		}
		if f < -9223372036854775808.0 || f >= 9223372036854775808.0 {
			return record.Value{}, false
		}
		return record.IntValue(int64(f)), true
	}
	return record.Value{}, false
}
