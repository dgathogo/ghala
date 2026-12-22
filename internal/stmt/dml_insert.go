package stmt

import (
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// ---------------------------------------------------------------------------
// INSERT & ON CONFLICT
// ---------------------------------------------------------------------------

type insertTargetMapping struct {
	colIdx    int
	fieldPath []string
}

func executeInsertWithPlan(
	st *execState,
	s *ir.InsertStmt,
	ci *compiledInsert,
) (exec.Operator, ExecResult, error) {
	cat := st.sctx.WCat.Current()
	tbl, ok := cat.Table(s.Table)
	if !ok {
		if _, isView := cat.View(s.Table); isView {
			return nil, ExecResult{}, fmt.Errorf("%w: cannot insert into view %q", ErrInvalidArgument, s.Table)
		}
		return nil, ExecResult{}, fmt.Errorf("%w: table %q", catalog.ErrNotFound, s.Table)
	}
	tablePRQL := cat.TablePRQLColumns(tbl)

	var retBuilder *returningBuilder
	if len(s.Returning) > 0 {
		var err error
		retBuilder, err = newReturningBuilder(st, s.Returning, tablePRQL)
		if err != nil {
			return nil, ExecResult{}, err
		}
		defer func() {
			if retBuilder != nil {
				retBuilder.close()
			}
		}()
	}

	var conflictSpec *resolvedConflict
	if ci != nil {
		conflictSpec = ci.conflict
	} else if s.Conflict != nil {
		var err error
		conflictSpec, err = resolveConflictSpec(tbl, s.Conflict)
		if err != nil {
			return nil, ExecResult{}, err
		}
	}

	var defaultEvals []*eval.ExprEvaluator
	if ci != nil {
		defaultEvals = ci.defaultEvals
	}

	var res ExecResult
	if s.Source != nil {
		var (
			chunks []*eval.Chunk
			err    error
		)
		if ci != nil && ci.sourcePlan != nil {
			chunks, err = spoolCompiledPipelineChunks(st, cat, ci.sourcePlan)
		} else {
			chunks, err = spoolPipelineChunks(st, cat, s.Source, false)
		}
		if err != nil {
			return nil, ExecResult{}, err
		}
		defer closeChunks(chunks)

		var mappings []insertTargetMapping
		if ci != nil {
			mappings = ci.mappings
		} else {
			mappings, err = buildSourceMappings(tbl, s.Columns, s.ColumnSegments)
			if err != nil {
				return nil, ExecResult{}, err
			}
		}
		rowBuf := make([]record.Value, len(s.Columns))
		for _, ch := range chunks {
			for r := range ch.LogicalLen() {
				if err := ch.GetRow(r, rowBuf); err != nil {
					return nil, ExecResult{}, err
				}
				if err := insertOneRowWithPlan(
					st, tbl, tablePRQL, mappings, nil, nil, nil, nil, defaultEvals, rowBuf,
					conflictSpec, ci, s.Returning, retBuilder, &res,
				); err != nil {
					return nil, ExecResult{}, err
				}
			}
		}
	} else {
		var (
			mappings []insertTargetMapping
			err      error
		)
		if ci != nil {
			mappings = ci.mappings
		} else {
			mappings, err = buildLiteralMappings(tbl, s.Columns, s.ColumnSegments)
			if err != nil {
				return nil, ExecResult{}, err
			}
		}
		for rIdx, exprRow := range s.Rows {
			if len(exprRow) != len(mappings) {
				return nil, ExecResult{}, fmt.Errorf(
					"%w: insert row column count %d != %d",
					record.ErrSchemaMismatch,
					len(exprRow),
					len(mappings),
				)
			}
			var (
				rowEvals []*eval.ExprEvaluator
				constRow []record.Value
				hasConst []bool
			)
			if ci != nil {
				if rIdx < len(ci.rowEvals) {
					rowEvals = ci.rowEvals[rIdx]
				}
				if rIdx < len(ci.constRowVals) {
					constRow = ci.constRowVals[rIdx]
					hasConst = ci.hasConstRowVals[rIdx]
				}
			}
			if err := insertOneRowWithPlan(
				st, tbl, tablePRQL, mappings, exprRow, rowEvals, constRow, hasConst, defaultEvals, nil,
				conflictSpec, ci, s.Returning, retBuilder, &res,
			); err != nil {
				return nil, ExecResult{}, err
			}
		}
	}

	if retBuilder != nil {
		op, err := retBuilder.build()
		if err != nil {
			return nil, ExecResult{}, err
		}
		retBuilder = nil
		return op, res, nil
	}
	return nil, res, nil
}

func buildLiteralMappings(tbl *catalog.TableDef, cols []string, colSegs [][]string) ([]insertTargetMapping, error) {
	out := make([]insertTargetMapping, len(cols))
	for i, name := range cols {
		var segs []string
		if i < len(colSegs) {
			segs = colSegs[i]
		}
		colIdx, path, err := resolveColumnTarget(tbl, segs, name)
		if err != nil {
			return nil, err
		}
		out[i] = insertTargetMapping{colIdx: colIdx, fieldPath: path}
	}
	return out, nil
}

func buildSourceMappings(tbl *catalog.TableDef, cols []string, colSegs [][]string) ([]insertTargetMapping, error) {
	byName := make([]insertTargetMapping, len(cols))
	used := make(map[string]bool, len(cols))
	allMatchByName := true
	for i, name := range cols {
		var segs []string
		if i < len(colSegs) {
			segs = colSegs[i]
		}
		if name == "" && len(segs) == 0 {
			allMatchByName = false
			break
		}
		colIdx, path, err := resolveSourceColumnTarget(tbl, segs, name)
		if err != nil {
			allMatchByName = false
			break
		}
		key := fmt.Sprintf("%d:%s", colIdx, strings.ToLower(strings.Join(path, "\x00")))
		if used[key] {
			allMatchByName = false
			break
		}
		used[key] = true
		byName[i] = insertTargetMapping{colIdx: colIdx, fieldPath: path}
	}
	if allMatchByName {
		return byName, nil
	}
	if len(cols) > len(tbl.Columns) {
		return nil, fmt.Errorf(
			"%w: pipeline outputs %d columns, table %q has %d",
			record.ErrSchemaMismatch,
			len(cols),
			tbl.Name,
			len(tbl.Columns),
		)
	}
	positional := make([]insertTargetMapping, len(cols))
	for i := range cols {
		positional[i] = insertTargetMapping{colIdx: i}
	}
	return positional, nil
}

type resolvedConflict struct {
	clause       *ir.ConflictClause
	targetIsPK   bool
	targetIndex  *catalog.IndexDef
	hasTargetDef bool
}

func resolveConflictSpec(tbl *catalog.TableDef, cc *ir.ConflictClause) (*resolvedConflict, error) {
	targets := cc.Targets
	if len(targets) == 0 {
		if !cc.DoNothing {
			return nil, fmt.Errorf("%w: on conflict do update requires a conflict target", ErrInvalidArgument)
		}
		return &resolvedConflict{clause: cc}, nil
	}

	if tbl.ClusteredPK && len(targets) == 1 && len(targets[0]) == 1 &&
		strings.EqualFold(targets[0][0], tbl.PKColumns[0]) {
		return &resolvedConflict{
			clause:       cc,
			targetIsPK:   true,
			hasTargetDef: true,
		}, nil
	}
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		if !idx.Unique {
			continue
		}
		if indexMatchesConflictTargets(idx, targets) {
			return &resolvedConflict{
				clause:       cc,
				targetIndex:  idx,
				hasTargetDef: true,
			}, nil
		}
	}
	return nil, fmt.Errorf(
		"%w: conflict target does not match any unique constraint on %q",
		ErrInvalidArgument,
		tbl.Name,
	)
}

func indexMatchesConflictTargets(idx *catalog.IndexDef, targets [][]string) bool {
	if len(idx.Keys) != len(targets) {
		return false
	}
	used := make([]bool, len(targets))
	for _, k := range idx.Keys {
		if k.Expr != nil || k.ExprText != "" {
			return false
		}
		kSegs := k.Segments
		if len(kSegs) == 0 {
			kSegs = []string{k.ColumnName}
		}
		matched := false
		for j, ts := range targets {
			if !used[j] && segmentsEqualFold(kSegs, ts) {
				used[j] = true
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func segmentsEqualFold(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func insertOneRowWithPlan(
	st *execState,
	tbl *catalog.TableDef,
	tablePRQL []ir.Column,
	mappings []insertTargetMapping,
	exprRow []ir.Expr,
	rowEvals []*eval.ExprEvaluator,
	constRow []record.Value,
	hasConst []bool,
	defaultEvals []*eval.ExprEvaluator,
	valRow []record.Value,
	conflict *resolvedConflict,
	ci *compiledInsert,
	retAssigns []ir.Assignment,
	retBuilder *returningBuilder,
	res *ExecResult,
) error {
	cat := st.sctx.WCat.Current()
	nCols := len(tbl.Columns)
	if cap(st.plainValsScratch) < nCols {
		st.plainValsScratch = make([]record.Value, nCols)
	}
	plainVals := st.plainValsScratch[:nCols]
	if cap(st.assignedScratch) < nCols {
		st.assignedScratch = make([]bool, nCols)
	}
	assignedCol := st.assignedScratch[:nCols]
	for i := range nCols {
		plainVals[i] = record.NullValue()
		assignedCol[i] = false
	}

	st.evalCtx = eval.EvalContext{
		Params: st.sctx.Params,
		Now:    st.now,
		HasNow: true,
		Schema: tablePRQL,
		Mem:    st.mem,
	}
	ectx := &st.evalCtx

	var assignReleases []func()
	defer func() {
		for _, fn := range assignReleases {
			fn()
		}
	}()
	for j, m := range mappings {
		if exprRow != nil {
			if exprRow[j] == nil {
				continue
			}
			assignedCol[m.colIdx] = true
			if j < len(hasConst) && hasConst[j] {
				plainVals[m.colIdx] = constRow[j]
				continue
			}
			var preEval *eval.ExprEvaluator
			if j < len(rowEvals) {
				preEval = rowEvals[j]
			}
			rel, err := applyResolvedAssignmentToRow(
				st, cat, tbl, plainVals, m.colIdx, m.fieldPath, exprRow[j], preEval, nil, ectx,
			)
			if err != nil {
				return err
			}
			if rel != nil {
				assignReleases = append(assignReleases, rel)
			}
		} else {
			assignedCol[m.colIdx] = true
			rel, err := applyResolvedAssignmentToRow(
				st, cat, tbl, plainVals, m.colIdx, m.fieldPath, nil, nil, &valRow[j], ectx,
			)
			if err != nil {
				return err
			}
			if rel != nil {
				assignReleases = append(assignReleases, rel)
			}
		}
	}

	// Evaluate defaults, AutoIncrement, and NOT NULL checks for all columns.
	var rowKey int64
	hasRowKey := false
	for i, col := range tbl.Columns {
		if !assignedCol[i] {
			if col.AutoIncrement {
				seq, err := st.sctx.WCat.NextSequenceVal(st.ctx, tbl.Name)
				if err != nil {
					return err
				}
				plainVals[i] = record.IntValue(seq)
				rowKey = seq
				hasRowKey = true
				continue
			}
			if col.HasDefault && col.DefaultExpr != nil {
				if ci != nil && i < len(ci.hasConstDefaults) && ci.hasConstDefaults[i] {
					plainVals[i] = ci.constDefaults[i]
					continue
				}
				var preDef *eval.ExprEvaluator
				if i < len(defaultEvals) {
					preDef = defaultEvals[i]
				}
				v, err := evalAssignExprWithEval(
					st, cat, col.DefaultExpr, preDef, col.Type, col.TypeName, col.Nullable, ectx,
				)
				if err != nil {
					return err
				}
				plainVals[i] = v
				continue
			}
		}
		if plainVals[i].IsNull() && col.AutoIncrement {
			seq, err := st.sctx.WCat.NextSequenceVal(st.ctx, tbl.Name)
			if err != nil {
				return err
			}
			plainVals[i] = record.IntValue(seq)
			rowKey = seq
			hasRowKey = true
			continue
		}
		if plainVals[i].IsNull() && !col.Nullable {
			return fmt.Errorf("%w: column %s.%s", ErrNotNullViolation, tbl.Name, col.Name)
		}
	}

	for i, col := range tbl.Columns {
		if col.AutoIncrement && assignedCol[i] && !plainVals[i].IsNull() {
			if err := st.sctx.WCat.ObserveExplicitVal(st.ctx, tbl.Name, plainVals[i].Int64()); err != nil {
				return err
			}
		}
	}

	if tbl.ClusteredPK {
		_, pkIdx, ok := tbl.Column(tbl.PKColumns[0])
		if !ok {
			return fmt.Errorf("%w: clustered PK column not found on %q", catalog.ErrNotFound, tbl.Name)
		}
		if plainVals[pkIdx].IsNull() {
			return fmt.Errorf("%w: primary key %s.%s", ErrNotNullViolation, tbl.Name, tbl.PKColumns[0])
		}
		rowKey = plainVals[pkIdx].Int64()
		hasRowKey = true
	}
	if !hasRowKey {
		seq, err := st.sctx.WCat.NextSequenceVal(st.ctx, tbl.Name)
		if err != nil {
			return err
		}
		rowKey = seq
	}
	if err := validateTableChecks(st, cat, tbl, tablePRQL, plainVals); err != nil {
		return err
	}

	tblBT := btree.Table{Root: tbl.RootPageID, MaxValueBytes: st.maxValueBytes}

	// Handle `on conflict` detection BEFORE allocating TOAST pages or mutating B+Trees.
	if conflict != nil {
		handled, err := handleInsertConflictWithPlan(
			st, cat, tbl, tablePRQL, tblBT, rowKey, plainVals, conflict, ci, retAssigns, retBuilder, res,
		)
		if err != nil || handled {
			return err
		}
	}

	// Normal insert path.
	rowBytes, _, err := record.EncodeRowWithTOASTLimitTo(
		st.ctx,
		st.sctx.RW,
		tbl.RecordSchema(),
		plainVals,
		record.DefaultInlineTargetBytes,
		st.maxValueBytes,
		st.encScratch[:0],
	)
	if err != nil {
		return err
	}
	st.encScratch = retainScratch(st.encScratch, rowBytes)
	if err := tblBT.Insert(st.ctx, st.sctx.RW, rowKey, rowBytes); err != nil {
		return wrapDuplicateErr(err)
	}
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		kBytes, hasNull, incBytes, err := extractIndexKeyAndIncludeInto(
			st, cat, tbl, tablePRQL, idx, plainVals, st.keyScratch[:0], st.incScratch[:0],
		)
		if err != nil {
			return wrapIndexKeySizeErr(err, indexHasTextKey(cat, tbl, idx))
		}
		st.keyScratch = retainScratch(st.keyScratch, kBytes)
		st.incScratch = retainScratch(st.incScratch, incBytes)
		idxBT := btree.Index{Root: idx.RootPageID, Unique: idx.Unique, MaxValueBytes: st.maxValueBytes}
		if err := idxBT.Insert(st.ctx, st.sctx.RW, kBytes, hasNull, rowKey, incBytes); err != nil {
			return wrapDuplicateErr(err)
		}
	}
	if err := validateChildForeignKeys(st, cat, tbl, plainVals); err != nil {
		return err
	}
	if st.ftsActive(tbl) {
		if err := st.ftsOnInsert(tbl, rowKey, plainVals); err != nil {
			return err
		}
	}

	res.RowsAffected++
	res.LastInsertID = rowKey
	if retBuilder != nil {
		if err := retBuilder.addRow(plainVals); err != nil {
			return err
		}
	}
	return nil
}

type detectedConflict struct {
	isPK      bool
	indexName string
	rowKey    int64
}

func handleInsertConflictWithPlan(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []ir.Column,
	tblBT btree.Table,
	proposedRK int64,
	plainVals []record.Value,
	conflict *resolvedConflict,
	ci *compiledInsert,
	retAssigns []ir.Assignment,
	retBuilder *returningBuilder,
	res *ExecResult,
) (bool, error) {
	var (
		conflicts   []detectedConflict
		pkRowBytes  []byte
		pkRowLoaded bool
	)
	if tbl.ClusteredPK {
		if !conflict.clause.DoNothing {
			rowBytes, found, err := tblBT.GetInto(st.ctx, st.sctx.RW, proposedRK, st.rowScratch[:0])
			if err != nil {
				return false, err
			}
			st.rowScratch = retainScratch(st.rowScratch, rowBytes)
			if found {
				conflicts = append(conflicts, detectedConflict{isPK: true, rowKey: proposedRK})
				pkRowBytes = rowBytes
				pkRowLoaded = true
			}
		} else if found, err := tblBT.Has(st.ctx, st.sctx.RW, proposedRK); err != nil {
			return false, err
		} else if found {
			conflicts = append(conflicts, detectedConflict{isPK: true, rowKey: proposedRK})
		}
	}
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		if !idx.Unique {
			continue
		}
		kBytes, hasNull, incBytes, err := extractIndexKeyAndIncludeInto(
			st, cat, tbl, tablePRQL, idx, plainVals, st.keyScratch[:0], st.incScratch[:0],
		)
		if err != nil {
			return false, wrapIndexKeySizeErr(err, indexHasTextKey(cat, tbl, idx))
		}
		st.keyScratch = retainScratch(st.keyScratch, kBytes)
		st.incScratch = retainScratch(st.incScratch, incBytes)
		if hasNull {
			continue
		}
		idxBT := btree.Index{Root: idx.RootPageID, Unique: true, MaxValueBytes: st.maxValueBytes}
		rk, _, found, err := idxBT.LookupUnique(st.ctx, st.sctx.RW, kBytes)
		if err != nil {
			return false, err
		}
		if found {
			conflicts = append(conflicts, detectedConflict{indexName: idx.Name, rowKey: rk})
		}
	}

	if len(conflicts) == 0 {
		return false, nil
	}

	if conflict.clause.DoNothing {
		if !conflict.hasTargetDef {
			return true, nil
		}
		for _, c := range conflicts {
			if conflict.targetIsPK && !c.isPK {
				return false, fmt.Errorf("%w: %w", ErrUniqueViolation, btree.ErrDuplicateKey)
			}
			if !conflict.targetIsPK && (c.isPK || !strings.EqualFold(c.indexName, conflict.targetIndex.Name)) {
				return false, fmt.Errorf("%w: %w", ErrUniqueViolation, btree.ErrDuplicateKey)
			}
		}
		return true, nil
	}

	// `do update`: must match the specified conflict target, and any other conflicting
	// constraint must point to the exact same existing row (not a second distinct row).
	var targetRK int64
	matchedTarget := false
	for _, c := range conflicts {
		isTarget := (conflict.targetIsPK && c.isPK) ||
			(!conflict.targetIsPK && !c.isPK && strings.EqualFold(c.indexName, conflict.targetIndex.Name))
		if isTarget {
			targetRK = c.rowKey
			matchedTarget = true
		}
	}
	if !matchedTarget {
		return false, fmt.Errorf("%w: %w", ErrUniqueViolation, btree.ErrDuplicateKey)
	}
	for _, c := range conflicts {
		if c.rowKey != targetRK {
			return false, fmt.Errorf("%w: %w", ErrUniqueViolation, btree.ErrDuplicateKey)
		}
	}

	var oldRowBytes []byte
	if pkRowLoaded && targetRK == proposedRK {
		oldRowBytes = pkRowBytes
	} else {
		var found bool
		var gerr error
		oldRowBytes, found, gerr = tblBT.GetInto(st.ctx, st.sctx.RW, targetRK, st.rowScratch[:0])
		if gerr != nil {
			return false, gerr
		}
		st.rowScratch = retainScratch(st.rowScratch, oldRowBytes)
		if !found {
			return false, fmt.Errorf("%w: conflicting rowKey %d vanished", btree.ErrCorruptTree, targetRK)
		}
	}
	oldRawVals, err := record.DecodeRow(oldRowBytes, tbl.RecordSchema(), st.oldValsScratch[:0])
	if err != nil {
		return false, err
	}
	if cap(oldRawVals) <= maxStmtScratchSliceCap {
		st.oldValsScratch = oldRawVals
	}

	var refExprs []ir.Expr
	if ci != nil {
		refExprs = ci.conflictRefExprs
	} else {
		refExprs = make([]ir.Expr, 0, len(conflict.clause.Assignments)+1)
		if conflict.clause.Filter != nil {
			refExprs = append(refExprs, conflict.clause.Filter)
		}
		for _, a := range conflict.clause.Assignments {
			refExprs = append(refExprs, a.Value)
		}
	}
	evalExisting, releaseExisting, err := detoastSliceIfReferenced(
		st.ctx, st.sctx.RW, st.mem, tbl.RecordSchema(), oldRawVals, refExprs, st.maxValueBytes,
	)
	if err != nil {
		return false, err
	}
	defer releaseExisting()

	rowView := eval.ConflictRowView{
		Existing: eval.SliceRowView(evalExisting),
		Excluded: eval.SliceRowView(plainVals),
	}
	ectx := &eval.EvalContext{
		Row:      rowView,
		Excluded: eval.SliceRowView(plainVals),
		Params:   st.sctx.Params,
		Now:      st.now,
		HasNow:   true,
		Schema:   tablePRQL,
		Mem:      st.mem,
	}

	if conflict.clause.Filter != nil {
		var (
			fv  record.Value
			err error
		)
		if ci != nil && ci.conflictFilterEval != nil {
			fv, err = ci.conflictFilterEval.EvalRow(ectx)
		} else {
			fv, err = eval.EvalScalar(conflict.clause.Filter, ectx)
		}
		if err != nil {
			return false, err
		}
		if fv.IsNull() {
			return true, nil
		}
		if fv.Type() != record.TypeBool {
			return false, fmt.Errorf(
				"%w: on conflict filter must be bool, got %s",
				record.ErrTypeMismatch,
				fv.Type(),
			)
		}
		if !fv.Bool() {
			return true, nil
		}
	}

	newVals := slices.Clone(oldRawVals)
	var assignReleases []func()
	defer func() {
		for _, fn := range assignReleases {
			fn()
		}
	}()
	for i, a := range conflict.clause.Assignments {
		if ci != nil && i < len(ci.conflictTargets) {
			tgt := ci.conflictTargets[i]
			var preEval *eval.ExprEvaluator
			if i < len(ci.conflictAssignEvals) {
				preEval = ci.conflictAssignEvals[i]
			}
			rel, err := applyResolvedAssignmentToRow(
				st, cat, tbl, newVals, tgt.colIdx, tgt.fieldPath, a.Value, preEval, nil, ectx,
			)
			if err != nil {
				return false, err
			}
			if rel != nil {
				assignReleases = append(assignReleases, rel)
			}
		} else {
			rel, err := applyAssignmentToRow(
				st, cat, tbl, newVals, a.Segments, a.Name, a.Value, nil, ectx,
			)
			if err != nil {
				return false, err
			}
			if rel != nil {
				assignReleases = append(assignReleases, rel)
			}
		}
	}

	var conflictAffected []bool
	if ci != nil {
		conflictAffected = ci.conflictAffectedIndexes
	} else if len(conflict.clause.Assignments) > 0 {
		cols := make([]int, len(conflict.clause.Assignments))
		for i, a := range conflict.clause.Assignments {
			colIdx, _, rerr := resolveColumnTarget(tbl, a.Segments, a.Name)
			if rerr != nil {
				return false, rerr
			}
			cols[i] = colIdx
		}
		conflictAffected = computeAffectedIndexesForCols(tbl, cols)
	}

	updatedRK, err := applyRowUpdate(
		st, cat, tbl, tablePRQL, tblBT, targetRK, oldRowBytes, oldRawVals, newVals,
		conflictAffected, retAssigns, nil, nil, nil, retBuilder, false, res,
	)
	if err != nil {
		return false, err
	}
	res.LastInsertID = updatedRK
	return true, nil
}
