package stmt

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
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
	s *prql.InsertStmt,
	ci *compiledInsert,
) (exec.Operator, ExecResult, error) {
	cat := st.sctx.WCat.Current()
	tbl, ok := cat.Table(s.Table)
	if !ok {
		if _, isView := cat.View(s.Table); isView {
			return nil, ExecResult{}, fmt.Errorf("%w: cannot insert into view %q", ErrInvalidArgument, s.Table)
		}
		return nil, ExecResult{}, fmt.Errorf("%w: table %q", ErrNotFound, s.Table)
	}
	tablePRQL := tablePRQLColumns(cat, tbl)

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

	var defaultEvals []*exec.ExprEvaluator
	if ci != nil {
		defaultEvals = ci.defaultEvals
	}

	var res ExecResult
	if s.Source != nil {
		var (
			chunks []*exec.Chunk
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
					st, tbl, tablePRQL, mappings, nil, nil, defaultEvals, rowBuf,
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
			var rowEvals []*exec.ExprEvaluator
			if ci != nil && rIdx < len(ci.rowEvals) {
				rowEvals = ci.rowEvals[rIdx]
			}
			if err := insertOneRowWithPlan(
				st, tbl, tablePRQL, mappings, exprRow, rowEvals, defaultEvals, nil,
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
	if len(cols) > len(tbl.Columns) {
		return nil, fmt.Errorf(
			"%w: pipeline outputs %d columns, table %q has %d",
			record.ErrSchemaMismatch,
			len(cols),
			tbl.Name,
			len(tbl.Columns),
		)
	}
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
		key := fmt.Sprintf("%d:%s", colIdx, strings.Join(path, "."))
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
	positional := make([]insertTargetMapping, len(cols))
	for i := range cols {
		positional[i] = insertTargetMapping{colIdx: i}
	}
	return positional, nil
}

type resolvedConflict struct {
	clause       *prql.ConflictClause
	targetIsPK   bool
	targetIndex  *catalog.IndexDef
	hasTargetDef bool
}

func resolveConflictSpec(tbl *catalog.TableDef, cc *prql.ConflictClause) (*resolvedConflict, error) {
	targets := cc.Targets
	if len(targets) == 0 && cc.Target != "" {
		targets = [][]string{{cc.Target}}
	}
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
	tablePRQL []prql.Column,
	mappings []insertTargetMapping,
	exprRow []prql.Expr,
	rowEvals []*exec.ExprEvaluator,
	defaultEvals []*exec.ExprEvaluator,
	valRow []record.Value,
	conflict *resolvedConflict,
	ci *compiledInsert,
	retAssigns []prql.Assignment,
	retBuilder *returningBuilder,
	res *ExecResult,
) error {
	cat := st.sctx.WCat.Current()
	plainVals := make([]record.Value, len(tbl.Columns))
	assignedCol := make([]bool, len(tbl.Columns))
	for i := range plainVals {
		plainVals[i] = record.NullValue()
	}

	ectx := &exec.EvalContext{
		Params: st.sctx.Params,
		Now:    st.now,
		HasNow: true,
		Schema: tablePRQL,
		Mem:    st.mem,
	}

	for j, m := range mappings {
		if exprRow != nil {
			if exprRow[j] == nil {
				continue
			}
			assignedCol[m.colIdx] = true
			var preEval *exec.ExprEvaluator
			if j < len(rowEvals) {
				preEval = rowEvals[j]
			}
			if err := applyResolvedAssignmentToRow(
				st, cat, tbl, plainVals, m.colIdx, m.fieldPath, exprRow[j], preEval, nil, ectx,
			); err != nil {
				return err
			}
		} else {
			assignedCol[m.colIdx] = true
			if err := applyResolvedAssignmentToRow(
				st, cat, tbl, plainVals, m.colIdx, m.fieldPath, nil, nil, &valRow[j], ectx,
			); err != nil {
				return err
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
				var preDef *exec.ExprEvaluator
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
			return fmt.Errorf("%w: clustered PK column not found on %q", ErrNotFound, tbl.Name)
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
	rowBytes, _, err := record.EncodeRowWithTOASTTo(
		st.ctx, st.sctx.RW, tbl.RecordSchema(), plainVals, record.DefaultInlineTargetBytes, st.encScratch[:0],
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
	tablePRQL []prql.Column,
	tblBT btree.Table,
	proposedRK int64,
	plainVals []record.Value,
	conflict *resolvedConflict,
	ci *compiledInsert,
	retAssigns []prql.Assignment,
	retBuilder *returningBuilder,
	res *ExecResult,
) (bool, error) {
	var conflicts []detectedConflict
	if tbl.ClusteredPK {
		if found, err := tblBT.Has(st.ctx, st.sctx.RW, proposedRK); err != nil {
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

	oldRowBytes, found, err := tblBT.GetInto(st.ctx, st.sctx.RW, targetRK, st.rowScratch[:0])
	if err != nil {
		return false, err
	}
	st.rowScratch = retainScratch(st.rowScratch, oldRowBytes)
	if !found {
		return false, fmt.Errorf("%w: conflicting rowKey %d vanished", btree.ErrCorruptTree, targetRK)
	}
	oldRawVals, err := record.DecodeRow(oldRowBytes, tbl.RecordSchema(), nil)
	if err != nil {
		return false, err
	}

	refExprs := make([]prql.Expr, 0, len(conflict.clause.Assignments)+1)
	if conflict.clause.Filter != nil {
		refExprs = append(refExprs, conflict.clause.Filter)
	}
	for _, a := range conflict.clause.Assignments {
		refExprs = append(refExprs, a.Value)
	}
	evalExisting, err := detoastSliceIfReferenced(
		st.ctx, st.sctx.RW, tbl.RecordSchema(), oldRawVals, refExprs, st.maxValueBytes,
	)
	if err != nil {
		return false, err
	}

	rowView := exec.ConflictRowView{
		Existing: exec.SliceRowView(evalExisting),
		Excluded: exec.SliceRowView(plainVals),
	}
	ectx := &exec.EvalContext{
		Row:      rowView,
		Excluded: exec.SliceRowView(plainVals),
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
			fv, err = exec.EvalScalarWithContext(conflict.clause.Filter, ectx)
		}
		if err != nil {
			return false, err
		}
		if fv.IsNull() || fv.Type() != record.TypeBool || !fv.Bool() {
			return true, nil
		}
	}

	newVals := slices.Clone(oldRawVals)
	for i, a := range conflict.clause.Assignments {
		if ci != nil && i < len(ci.conflictTargets) {
			tgt := ci.conflictTargets[i]
			var preEval *exec.ExprEvaluator
			if i < len(ci.conflictAssignEvals) {
				preEval = ci.conflictAssignEvals[i]
			}
			if err := applyResolvedAssignmentToRow(
				st, cat, tbl, newVals, tgt.colIdx, tgt.fieldPath, a.Value, preEval, nil, ectx,
			); err != nil {
				return false, err
			}
		} else if err := applyAssignmentToRow(
			st, cat, tbl, newVals, a.Segments, a.Name, a.Value, nil, ectx,
		); err != nil {
			return false, err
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

// ---------------------------------------------------------------------------
// UPDATE & DELETE
// ---------------------------------------------------------------------------

type dmlSpoolTarget struct {
	rowKey      int64
	pipelineRow []record.Value
}

func executeUpdateWithPlan(
	st *execState,
	s *prql.UpdateStmt,
	cu *compiledUpdate,
) (exec.Operator, ExecResult, error) {
	cat := st.sctx.WCat.Current()
	tbl, targetAlias, err := resolvePipelineTargetTable(cat, s.Pipeline)
	if err != nil {
		return nil, ExecResult{}, err
	}
	tablePRQL := tablePRQLColumns(cat, tbl)
	var (
		origins          []targetColOrigin
		needPipelineVals bool
		spoolPlan        *exec.CompiledPlan
		assignExprs      []prql.Expr
		affectedIndexes  []bool
		pointLookup      *dmlPointLookup
	)
	if cu != nil {
		targetAlias = cu.targetAlias
		origins = cu.origins
		needPipelineVals = cu.needPipeVals
		spoolPlan = cu.spoolPlan
		assignExprs = cu.assignExprs
		affectedIndexes = cu.affectedIndexes
		pointLookup = cu.pointLookup
	} else {
		origins = tracePipelineTargetOrigins(tbl, s.Pipeline)
		needPipelineVals = pipelineHasSelectOrDerive(s.Pipeline) || pipelineHasComplexOps(s.Pipeline)
		assignExprs = make([]prql.Expr, len(s.Assignments))
		assignCols := make([]int, len(s.Assignments))
		for i, a := range s.Assignments {
			assignExprs[i] = a.Value
			colIdx, _, rerr := resolveColumnTarget(tbl, a.Segments, a.Name)
			if rerr != nil {
				return nil, ExecResult{}, rerr
			}
			assignCols[i] = colIdx
		}
		affectedIndexes = computeAffectedIndexesForCols(tbl, assignCols)
		if !needPipelineVals {
			pointLookup = matchPointLookup(tbl, s.Pipeline)
		}
	}

	var (
		targets      []dmlSpoolTarget
		tgtBuf       [1]dmlSpoolTarget
		releaseSpool = func() {}
	)
	if pointLookup != nil && !needPipelineVals {
		rk, found, lerr := resolvePointLookup(st, tbl, pointLookup)
		if lerr != nil {
			return nil, ExecResult{}, lerr
		}
		if found {
			tgtBuf[0] = dmlSpoolTarget{rowKey: rk}
			targets = tgtBuf[:1]
		}
	} else {
		targets, releaseSpool, err = spoolTargetRowsWithPlan(
			st, cat, tbl, targetAlias, s.Pipeline, origins, needPipelineVals, spoolPlan,
		)
		if err != nil {
			return nil, ExecResult{}, err
		}
	}
	defer releaseSpool()

	var retBuilder *returningBuilder
	if len(s.Returning) > 0 {
		retSchema := s.Pipeline.Columns
		if !needPipelineVals {
			retSchema = tablePRQL
		}
		retBuilder, err = newReturningBuilder(st, s.Returning, retSchema)
		if err != nil {
			return nil, ExecResult{}, err
		}
		defer func() {
			if retBuilder != nil {
				retBuilder.close()
			}
		}()
	}

	tblBT := btree.Table{Root: tbl.RootPageID, MaxValueBytes: st.maxValueBytes}

	var res ExecResult
	for _, tgt := range targets {
		oldRowBytes, found, err := tblBT.GetInto(st.ctx, st.sctx.RW, tgt.rowKey, st.rowScratch[:0])
		if err != nil {
			return nil, ExecResult{}, err
		}
		st.rowScratch = retainScratch(st.rowScratch, oldRowBytes)
		if !found {
			continue
		}
		oldRawVals, err := record.DecodeRow(oldRowBytes, tbl.RecordSchema(), nil)
		if err != nil {
			return nil, ExecResult{}, err
		}

		var evalVals []record.Value
		var evalSchema []prql.Column
		if tgt.pipelineRow != nil {
			evalVals = tgt.pipelineRow
			evalSchema = s.Pipeline.Columns
		} else {
			evalVals, err = detoastSliceIfReferenced(
				st.ctx, st.sctx.RW, tbl.RecordSchema(), oldRawVals, assignExprs, st.maxValueBytes,
			)
			if err != nil {
				return nil, ExecResult{}, err
			}
			evalSchema = tablePRQL
		}

		ectx := &exec.EvalContext{
			Row:    exec.SliceRowView(evalVals),
			Params: st.sctx.Params,
			Now:    st.now,
			HasNow: true,
			Schema: evalSchema,
			Mem:    st.mem,
		}
		newVals := slices.Clone(oldRawVals)
		for i, a := range s.Assignments {
			if cu != nil && i < len(cu.assignTargets) {
				tgtMap := cu.assignTargets[i]
				var preEval *exec.ExprEvaluator
				if i < len(cu.assignEvals) {
					preEval = cu.assignEvals[i]
				}
				if err := applyResolvedAssignmentToRow(
					st, cat, tbl, newVals, tgtMap.colIdx, tgtMap.fieldPath, a.Value, preEval, nil, ectx,
				); err != nil {
					return nil, ExecResult{}, err
				}
			} else if err := applyAssignmentToRow(
				st, cat, tbl, newVals, a.Segments, a.Name, a.Value, nil, ectx,
			); err != nil {
				return nil, ExecResult{}, err
			}
		}

		if _, err := applyRowUpdate(
			st, cat, tbl, tablePRQL, tblBT, tgt.rowKey, oldRowBytes, oldRawVals, newVals,
			affectedIndexes, s.Returning, s.Pipeline.Columns, origins, tgt.pipelineRow, retBuilder, false, &res,
		); err != nil {
			return nil, ExecResult{}, err
		}
		tbl, _ = st.sctx.WCat.Current().Table(tbl.Name)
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

func applyRowUpdate(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []prql.Column,
	tblBT btree.Table,
	oldRowKey int64,
	oldRowBytes []byte,
	oldRawVals, newVals []record.Value,
	affectedIndexes []bool,
	returningAssigns []prql.Assignment,
	pipeCols []prql.Column,
	origins []targetColOrigin,
	pipelineRow []record.Value,
	retBuilder *returningBuilder,
	skipChildFKCheck bool,
	res *ExecResult,
) (int64, error) {
	for i, col := range tbl.Columns {
		if newVals[i].IsNull() && !col.Nullable {
			return 0, fmt.Errorf("%w: column %s.%s", ErrNotNullViolation, tbl.Name, col.Name)
		}
	}

	newRowKey := oldRowKey
	if tbl.ClusteredPK {
		_, pkIdx, ok := tbl.Column(tbl.PKColumns[0])
		if !ok {
			return 0, fmt.Errorf("%w: clustered PK column not found on %q", ErrNotFound, tbl.Name)
		}
		if newVals[pkIdx].IsNull() {
			return 0, fmt.Errorf("%w: primary key %s.%s", ErrNotNullViolation, tbl.Name, tbl.PKColumns[0])
		}
		newRowKey = newVals[pkIdx].Int64()
	}
	if err := validateTableChecks(st, cat, tbl, tablePRQL, newVals); err != nil {
		return 0, err
	}
	for i, col := range tbl.Columns {
		if col.AutoIncrement && !newVals[i].IsNull() &&
			(oldRawVals[i].IsNull() || newVals[i].Int64() != oldRawVals[i].Int64()) {
			if err := st.sctx.WCat.ObserveExplicitVal(st.ctx, tbl.Name, newVals[i].Int64()); err != nil {
				return 0, err
			}
		}
	}

	for i := range tbl.Indexes {
		if newRowKey == oldRowKey && affectedIndexes != nil && !affectedIndexes[i] {
			continue
		}
		idx := &tbl.Indexes[i]
		oldKey, oldHasNull, oldInc, err := extractIndexKeyAndIncludeInto(
			st, cat, tbl, tablePRQL, idx, oldRawVals, st.oldKeyScratch[:0], st.oldIncScratch[:0],
		)
		if err != nil {
			return 0, err
		}
		st.oldKeyScratch = retainScratch(st.oldKeyScratch, oldKey)
		st.oldIncScratch = retainScratch(st.oldIncScratch, oldInc)
		newKey, newHasNull, newInc, err := extractIndexKeyAndIncludeInto(
			st, cat, tbl, tablePRQL, idx, newVals, st.keyScratch[:0], st.incScratch[:0],
		)
		if err != nil {
			return 0, wrapIndexKeySizeErr(err, indexHasTextKey(cat, tbl, idx))
		}
		st.keyScratch = retainScratch(st.keyScratch, newKey)
		st.incScratch = retainScratch(st.incScratch, newInc)
		if newRowKey == oldRowKey &&
			oldHasNull == newHasNull &&
			bytes.Equal(oldKey, newKey) &&
			bytes.Equal(oldInc, newInc) {
			continue
		}
		idxBT := btree.Index{Root: idx.RootPageID, Unique: idx.Unique, MaxValueBytes: st.maxValueBytes}
		if _, err := idxBT.Delete(st.ctx, st.sctx.RW, oldKey, oldHasNull, oldRowKey); err != nil {
			return 0, err
		}
		if err := idxBT.Insert(st.ctx, st.sctx.RW, newKey, newHasNull, newRowKey, newInc); err != nil {
			return 0, wrapDuplicateErr(err)
		}
	}

	newRowBytes, _, err := record.EncodeRowWithTOASTTo(
		st.ctx, st.sctx.RW, tbl.RecordSchema(), newVals, record.DefaultInlineTargetBytes, st.encScratch[:0],
	)
	if err != nil {
		return 0, err
	}
	st.encScratch = retainScratch(st.encScratch, newRowBytes)
	if newRowKey == oldRowKey {
		if err := tblBT.Put(st.ctx, st.sctx.RW, newRowKey, newRowBytes); err != nil {
			return 0, err
		}
	} else {
		if _, err := tblBT.Delete(st.ctx, st.sctx.RW, oldRowKey); err != nil {
			return 0, err
		}
		if err := tblBT.Insert(st.ctx, st.sctx.RW, newRowKey, newRowBytes); err != nil {
			return 0, wrapDuplicateErr(err)
		}
	}
	if err := validateParentKeyUpdateRestrict(st, cat, tbl, oldRawVals, newVals); err != nil {
		return 0, err
	}
	if !skipChildFKCheck {
		if err := validateChildForeignKeys(st, cat, tbl, newVals); err != nil {
			return 0, err
		}
	}

	if st.ftsActive(tbl) {
		oldFull, err := st.detoastForFTS(tbl, oldRawVals)
		if err != nil {
			return 0, err
		}
		newFull, err := st.detoastForFTS(tbl, newVals)
		if err != nil {
			return 0, err
		}
		if err := freeReplacedToastPointers(
			st.ctx,
			st.sctx.RW,
			tbl.RecordSchema(),
			oldRowBytes,
			newRowBytes,
		); err != nil {
			return 0, err
		}
		if newRowKey != oldRowKey {
			if err := st.ftsOnDelete(tbl, oldRowKey, oldFull); err != nil {
				return 0, err
			}
			if err := st.ftsOnInsert(tbl, newRowKey, newFull); err != nil {
				return 0, err
			}
		} else {
			if err := st.ftsOnUpdate(tbl, newRowKey, oldFull, newFull); err != nil {
				return 0, err
			}
		}
	} else {
		if err := freeReplacedToastPointers(
			st.ctx,
			st.sctx.RW,
			tbl.RecordSchema(),
			oldRowBytes,
			newRowBytes,
		); err != nil {
			return 0, err
		}
	}

	res.RowsAffected++
	if retBuilder != nil {
		retRow, err := buildReturningRow(st, tbl, newVals, returningAssigns, pipeCols, origins, pipelineRow)
		if err != nil {
			return 0, err
		}
		if err := retBuilder.addRow(retRow); err != nil {
			return 0, err
		}
	}
	return newRowKey, nil
}

func executeDeleteWithPlan(
	st *execState,
	s *prql.DeleteStmt,
	cd *compiledDelete,
) (exec.Operator, ExecResult, error) {
	cat := st.sctx.WCat.Current()
	tbl, targetAlias, err := resolvePipelineTargetTable(cat, s.Pipeline)
	if err != nil {
		return nil, ExecResult{}, err
	}
	tablePRQL := tablePRQLColumns(cat, tbl)
	var (
		origins          []targetColOrigin
		needPipelineVals bool
		spoolPlan        *exec.CompiledPlan
		pointLookup      *dmlPointLookup
	)
	if cd != nil {
		targetAlias = cd.targetAlias
		origins = cd.origins
		needPipelineVals = cd.needPipeVals
		spoolPlan = cd.spoolPlan
		pointLookup = cd.pointLookup
	} else {
		origins = tracePipelineTargetOrigins(tbl, s.Pipeline)
		needPipelineVals = len(s.Returning) > 0 &&
			(pipelineHasSelectOrDerive(s.Pipeline) || pipelineHasComplexOps(s.Pipeline))
		if !needPipelineVals {
			pointLookup = matchPointLookup(tbl, s.Pipeline)
		}
	}

	var (
		targets      []dmlSpoolTarget
		tgtBuf       [1]dmlSpoolTarget
		releaseSpool = func() {}
	)
	if pointLookup != nil && !needPipelineVals {
		rk, found, lerr := resolvePointLookup(st, tbl, pointLookup)
		if lerr != nil {
			return nil, ExecResult{}, lerr
		}
		if found {
			tgtBuf[0] = dmlSpoolTarget{rowKey: rk}
			targets = tgtBuf[:1]
		}
	} else {
		targets, releaseSpool, err = spoolTargetRowsWithPlan(
			st, cat, tbl, targetAlias, s.Pipeline, origins, needPipelineVals, spoolPlan,
		)
		if err != nil {
			return nil, ExecResult{}, err
		}
	}
	defer releaseSpool()

	var retBuilder *returningBuilder
	if len(s.Returning) > 0 {
		retSchema := s.Pipeline.Columns
		if !needPipelineVals {
			retSchema = tablePRQL
		}
		retBuilder, err = newReturningBuilder(st, s.Returning, retSchema)
		if err != nil {
			return nil, ExecResult{}, err
		}
		defer func() {
			if retBuilder != nil {
				retBuilder.close()
			}
		}()
	}

	tblBT := btree.Table{Root: tbl.RootPageID, MaxValueBytes: st.maxValueBytes}
	fkState := newCascadeDeleteState()
	var res ExecResult
	for _, tgt := range targets {
		deleted, err := deleteOneTableRow(
			st, cat, tbl, tablePRQL, tblBT, tgt.rowKey,
			s.Returning, s.Pipeline.Columns, origins, tgt.pipelineRow, retBuilder, 0, fkState,
		)
		if err != nil {
			return nil, ExecResult{}, err
		}
		if deleted {
			res.RowsAffected++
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

func deleteOneTableRow(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []prql.Column,
	tblBT btree.Table,
	rowKey int64,
	returningAssigns []prql.Assignment,
	pipeCols []prql.Column,
	origins []targetColOrigin,
	pipelineRow []record.Value,
	retBuilder *returningBuilder,
	depth int,
	fkState *cascadeDeleteState,
) (bool, error) {
	oldRowBytes, found, err := tblBT.GetInto(st.ctx, st.sctx.RW, rowKey, st.rowScratch[:0])
	if err != nil || !found {
		return false, err
	}
	st.rowScratch = retainScratch(st.rowScratch, oldRowBytes)
	fkState.markVisited(tbl.Name, rowKey)

	oldRawVals, err := record.DecodeRow(oldRowBytes, tbl.RecordSchema(), nil)
	if err != nil {
		return false, err
	}
	oldToasts, err := record.InspectToastPointers(oldRowBytes, tbl.RecordSchema())
	if err != nil {
		return false, err
	}

	if retBuilder != nil {
		retRow, err := buildReturningRow(st, tbl, oldRawVals, returningAssigns, pipeCols, origins, pipelineRow)
		if err != nil {
			return false, err
		}
		if err := retBuilder.addRow(retRow); err != nil {
			return false, err
		}
	}

	refVals, err := detoastIncomingRefCols(st, cat, tbl, oldRawVals)
	if err != nil {
		return false, err
	}

	var (
		needFTSDelete bool
		oldFull       []record.Value
	)
	if st.ftsActive(tbl) {
		needFTSDelete = true
		oldFull, err = st.detoastForFTS(tbl, oldRawVals)
		if err != nil {
			return false, err
		}
	}

	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		kBytes, hasNull, incBytes, err := extractIndexKeyAndIncludeInto(
			st, cat, tbl, tablePRQL, idx, oldRawVals, st.keyScratch[:0], st.incScratch[:0],
		)
		if err != nil {
			return false, err
		}
		st.keyScratch = retainScratch(st.keyScratch, kBytes)
		st.incScratch = retainScratch(st.incScratch, incBytes)
		idxBT := btree.Index{Root: idx.RootPageID, Unique: idx.Unique, MaxValueBytes: st.maxValueBytes}
		if _, err := idxBT.Delete(st.ctx, st.sctx.RW, kBytes, hasNull, rowKey); err != nil {
			return false, err
		}
	}

	if _, err := tblBT.Delete(st.ctx, st.sctx.RW, rowKey); err != nil {
		return false, err
	}
	for _, tc := range oldToasts {
		if err := record.FreeToast(st.ctx, st.sctx.RW, tc.Pointer); err != nil {
			return false, err
		}
	}
	if err := handleParentDeleteFKs(st, cat, tbl, refVals, depth, fkState); err != nil {
		return false, err
	}
	if needFTSDelete {
		if err := st.ftsOnDelete(tbl, rowKey, oldFull); err != nil {
			return false, err
		}
	}
	return true, nil
}

func computeAffectedIndexes(tbl *catalog.TableDef, targets []insertTargetMapping) []bool {
	cols := make([]int, len(targets))
	for i, t := range targets {
		cols[i] = t.colIdx
	}
	return computeAffectedIndexesForCols(tbl, cols)
}

func computeAffectedIndexesForCols(tbl *catalog.TableDef, cols []int) []bool {
	if tbl == nil || len(tbl.Indexes) == 0 {
		return nil
	}
	assigned := make([]bool, len(tbl.Columns))
	for _, ci := range cols {
		if ci < 0 || ci >= len(tbl.Columns) {
			return nil
		}
		assigned[ci] = true
	}
	affected := make([]bool, len(tbl.Indexes))
	needed := make([]bool, len(tbl.Columns))
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		mark := false
		for _, k := range idx.Keys {
			if k.Expr != nil {
				clear(needed)
				needAll := false
				collectReferencedCols(k.Expr, needed, &needAll)
				if needAll {
					mark = true
					break
				}
				for ci, req := range needed {
					if req && assigned[ci] {
						mark = true
						break
					}
				}
				if mark {
					break
				}
				continue
			}
			if k.ExprText != "" {
				mark = true
				break
			}
			colName := k.ColumnName
			if len(k.Segments) > 0 {
				colName = k.Segments[0]
			}
			_, cIdx, ok := tbl.Column(colName)
			if !ok || assigned[cIdx] {
				mark = true
				break
			}
		}
		if !mark {
			for _, incName := range idx.Include {
				_, cIdx, ok := tbl.Column(incName)
				if !ok || assigned[cIdx] {
					mark = true
					break
				}
			}
		}
		affected[i] = mark
	}
	return affected
}

type dmlPointLookup struct {
	colIdx       int
	recType      record.Type
	clusteredPK  bool
	uniqueIdxPos int
	param        *prql.Param
	lit          *prql.Literal
}

func matchPointLookup(tbl *catalog.TableDef, p *prql.Pipeline) *dmlPointLookup {
	if tbl == nil || p == nil || p.Relation != nil || p.Subquery != nil || len(p.Transforms) != 1 {
		return nil
	}
	flt, ok := p.Transforms[0].(*prql.Filter)
	if !ok || flt.Predicate == nil {
		return nil
	}
	var left, right prql.Expr
	switch ex := flt.Predicate.(type) {
	case *prql.Binary:
		if ex.Op != token.TokenEq {
			return nil
		}
		left, right = ex.Left, ex.Right
	case *prql.Call:
		if ex.Func != "std.eq" || len(ex.Args) != 2 {
			return nil
		}
		left, right = ex.Args[0].Value, ex.Args[1].Value
	default:
		return nil
	}

	var ref *prql.ColumnRef
	var rhs prql.Expr
	if r, ok := left.(*prql.ColumnRef); ok && len(r.Path) == 0 {
		ref, rhs = r, right
	} else if r, ok := right.(*prql.ColumnRef); ok && len(r.Path) == 0 {
		ref, rhs = r, left
	} else {
		return nil
	}
	if ref.Index < 0 || ref.Index >= len(tbl.Columns) || !strings.EqualFold(tbl.Columns[ref.Index].Name, ref.Name) {
		return nil
	}

	var pNode *prql.Param
	var lNode *prql.Literal
	switch rv := rhs.(type) {
	case *prql.Param:
		pNode = rv
	case *prql.Literal:
		lNode = rv
	default:
		return nil
	}

	col := tbl.Columns[ref.Index]
	if col.Type == prql.TypeFloat || col.Type == prql.TypeEnum {
		return nil
	}
	rt, ok := prqlTypeToRecordType(col.Type)
	if !ok || !rt.KeyOrderable() {
		return nil
	}

	if tbl.ClusteredPK && len(tbl.PKColumns) == 1 && strings.EqualFold(tbl.PKColumns[0], col.Name) {
		return &dmlPointLookup{
			colIdx:       ref.Index,
			recType:      rt,
			clusteredPK:  true,
			uniqueIdxPos: -1,
			param:        pNode,
			lit:          lNode,
		}
	}

	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		if !idx.Unique || len(idx.Keys) != 1 {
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
		if strings.EqualFold(keyCol, col.Name) {
			return &dmlPointLookup{
				colIdx:       ref.Index,
				recType:      rt,
				clusteredPK:  false,
				uniqueIdxPos: i,
				param:        pNode,
				lit:          lNode,
			}
		}
	}
	return nil
}

func resolvePointLookup(st *execState, tbl *catalog.TableDef, pl *dmlPointLookup) (int64, bool, error) {
	var (
		raw record.Value
		err error
	)
	if pl.param != nil {
		raw, err = exec.EvalParam(pl.param, st.sctx.Params)
	} else {
		raw, err = exec.EvalLiteral(pl.lit)
	}
	if err != nil {
		return 0, false, err
	}
	if raw.IsToast() {
		return 0, false, fmt.Errorf("%w: TOAST parameter must be detoasted", record.ErrInvalidArgument)
	}
	if raw.IsNull() {
		return 0, false, nil
	}

	var keyVal record.Value
	if pl.recType == record.TypeInt {
		nb, nerr := valcmp.NarrowNumericBound(valcmp.OpEq, raw)
		if nerr != nil {
			return 0, false, nerr
		}
		if nb.Kind == valcmp.BoundEmpty || nb.Lower == nil {
			return 0, false, nil
		}
		if pl.clusteredPK {
			return *nb.Lower, true, nil
		}
		keyVal = record.IntValue(*nb.Lower)
	} else {
		if raw.Type() != pl.recType {
			return 0, false, fmt.Errorf(
				"%w: cannot compare %s and %s",
				record.ErrTypeMismatch,
				pl.recType,
				raw.Type(),
			)
		}
		keyVal = raw
	}

	if pl.uniqueIdxPos < 0 || pl.uniqueIdxPos >= len(tbl.Indexes) {
		return 0, false, fmt.Errorf("%w: unique index slot %d out of range", ErrNotFound, pl.uniqueIdxPos)
	}
	var keyBuf [64]byte
	kBytes, err := record.EncodeKey(keyBuf[:0], []record.KeyColumnSpec{{Type: pl.recType}}, []record.Value{keyVal})
	if err != nil {
		if errors.Is(err, record.ErrIndexKeyTooLarge) {
			return 0, false, nil
		}
		return 0, false, err
	}
	idx := &tbl.Indexes[pl.uniqueIdxPos]
	idxBT := btree.Index{Root: idx.RootPageID, Unique: true, MaxValueBytes: st.maxValueBytes}
	rk, _, found, err := idxBT.LookupUnique(st.ctx, st.sctx.RW, kBytes)
	return rk, found, err
}

func buildReturningRow(
	st *execState,
	tbl *catalog.TableDef,
	tableVals []record.Value,
	assigns []prql.Assignment,
	pipeCols []prql.Column,
	origins []targetColOrigin,
	pipelineRow []record.Value,
) ([]record.Value, error) {
	if pipelineRow != nil {
		merged := slices.Clone(pipelineRow)
		for i := range pipeCols {
			if i >= len(merged) {
				break
			}
			if i < len(origins) && origins[i].isTarget && origins[i].tableColIdx < len(tableVals) {
				colIdx := origins[i].tableColIdx
				v, err := detoastSingleCol(
					st.ctx, st.sctx.RW, tbl.RecordSchema(), colIdx, tableVals[colIdx], st.maxValueBytes,
				)
				if err != nil {
					return nil, err
				}
				merged[i] = v
			}
		}
		return merged, nil
	}
	exprs := make([]prql.Expr, len(assigns))
	for i, a := range assigns {
		exprs[i] = a.Value
	}
	return detoastSliceIfReferenced(
		st.ctx, st.sctx.RW, tbl.RecordSchema(), tableVals, exprs, st.maxValueBytes,
	)
}

// ---------------------------------------------------------------------------
// Pipeline Planning & WorkMem-Bounded Halloween Spooling
// ---------------------------------------------------------------------------

func spoolPipelineChunks(
	st *execState,
	cat *catalog.Catalog,
	p *prql.Pipeline,
	includeRowKey bool,
) ([]*exec.Chunk, error) {
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{
		Catalog:       cat,
		Folder:        stmtFolder{},
		IncludeRowKey: includeRowKey,
	})
	if err != nil {
		return nil, err
	}
	cp, err := exec.Build(phys)
	if err != nil {
		return nil, err
	}
	return spoolCompiledPipelineChunks(st, cat, cp)
}

func spoolCompiledPipelineChunks(
	st *execState,
	cat *catalog.Catalog,
	cp *exec.CompiledPlan,
) ([]*exec.Chunk, error) {
	op, err := cp.NewExecution(&exec.ExecContext{
		PageReader:    st.sctx.RW,
		Catalog:       cat,
		Mem:           st.mem,
		Params:        st.sctx.Params,
		VirtualTables: st.sctx.VirtualTables,
		Now:           st.now,
		MaxValueBytes: st.maxValueBytes,
	})
	if err != nil {
		return nil, err
	}
	if err := op.Open(st.ctx); err != nil {
		_ = op.Close()
		return nil, err
	}

	var spooled []*exec.Chunk
	cleanup := func(cause error) ([]*exec.Chunk, error) {
		closeChunks(spooled)
		_ = op.Close()
		return nil, cause
	}

	schema := op.Schema()
	for {
		ch, err := op.Next(st.ctx)
		if err != nil {
			return cleanup(err)
		}
		if ch == nil {
			break
		}
		n := ch.LogicalLen()
		if n == 0 {
			continue
		}
		dst, err := exec.NewChunkWithMemory(schema, n, st.mem)
		if err != nil {
			return cleanup(err)
		}
		if err := ch.CompactInto(dst); err != nil {
			dst.Close()
			return cleanup(err)
		}
		spooled = append(spooled, dst)
	}
	if err := op.Close(); err != nil {
		closeChunks(spooled)
		return nil, err
	}
	return spooled, nil
}

func closeChunks(chunks []*exec.Chunk) {
	for _, ch := range chunks {
		ch.Close()
	}
}

func spoolTargetRowsWithPlan(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	targetAlias string,
	p *prql.Pipeline,
	origins []targetColOrigin,
	keepPipelineRow bool,
	precompiled *exec.CompiledPlan,
) ([]dmlSpoolTarget, func(), error) {
	complexOps := pipelineHasComplexOps(p)
	includeRK := !complexOps
	var (
		chunks []*exec.Chunk
		err    error
	)
	if precompiled != nil {
		chunks, err = spoolCompiledPipelineChunks(st, cat, precompiled)
	} else {
		runPipeline := p
		if !complexOps && !keepPipelineRow {
			runPipeline = &prql.Pipeline{
				Subquery: p,
				Transforms: []prql.Transform{
					&prql.Select{},
				},
			}
		}
		chunks, err = spoolPipelineChunks(st, cat, runPipeline, includeRK)
	}
	if err != nil {
		return nil, func() {}, err
	}
	defer closeChunks(chunks)

	var targets []dmlSpoolTarget
	seenRK := make(map[int64]struct{})
	var reserved int64
	release := func() {
		if reserved > 0 {
			st.mem.Release(reserved)
			reserved = 0
		}
	}

	for _, ch := range chunks {
		n := ch.LogicalLen()
		numCols := len(ch.Cols)
		rowBuf := make([]record.Value, numCols)
		for r := range n {
			if err := ch.GetRow(r, rowBuf); err != nil {
				release()
				return nil, func() {}, err
			}
			var rk int64
			var pipeRow []record.Value
			if includeRK {
				rk = rowBuf[numCols-1].Int64()
				if keepPipelineRow {
					pipeRow = slices.Clone(rowBuf[:numCols-1])
				}
			} else {
				var matched bool
				rk, matched, err = resolveRowKeyFromPipelineRow(st, tbl, targetAlias, p.Columns, origins, rowBuf)
				if err != nil {
					release()
					return nil, func() {}, err
				}
				if !matched {
					continue
				}
				if keepPipelineRow {
					pipeRow = slices.Clone(rowBuf)
				}
			}
			if _, dup := seenRK[rk]; dup {
				continue
			}
			tgt := dmlSpoolTarget{
				rowKey:      rk,
				pipelineRow: pipeRow,
			}
			needBytes := estimateSpoolTargetBytes(tgt)
			if err := st.mem.Reserve(needBytes); err != nil {
				release()
				return nil, func() {}, err
			}
			reserved += needBytes
			seenRK[rk] = struct{}{}
			targets = append(targets, tgt)
		}
	}
	return targets, release, nil
}

func estimateSpoolTargetBytes(tgt dmlSpoolTarget) int64 {
	total := int64(64)
	if len(tgt.pipelineRow) > 0 {
		total += int64(len(tgt.pipelineRow)) * 32
		for _, v := range tgt.pipelineRow {
			total += estimateValueHeapBytes(v)
		}
	}
	return total
}

func estimateValueHeapBytes(v record.Value) int64 {
	if v.IsNull() {
		return 0
	}
	switch v.Type() {
	case record.TypeText:
		return int64(len(v.Text()))
	case record.TypeBlob, record.TypeJSON:
		return int64(len(v.Bytes()))
	case record.TypeStruct:
		fs := v.StructFields()
		total := int64(len(fs)) * 32
		for _, f := range fs {
			total += estimateValueHeapBytes(f)
		}
		return total
	default:
		return 0
	}
}

func findTargetPipelineColIdx(
	tbl *catalog.TableDef,
	targetAlias string,
	pipeCols []prql.Column,
	origins []targetColOrigin,
	tableColIdx int,
	colName string,
) int {
	if len(origins) == len(pipeCols) {
		for ci, org := range origins {
			if org.isTarget && org.tableColIdx == tableColIdx {
				return ci
			}
		}
		return -1
	}
	qualifier := tbl.Name
	if targetAlias != "" {
		qualifier = targetAlias
	}
	for ci, pc := range pipeCols {
		if len(origins) == len(pipeCols) && !origins[ci].isTarget {
			continue
		}
		switch len(pc.Segments) {
		case 0, 1:
			if strings.EqualFold(pc.Name, colName) {
				return ci
			}
		default:
			if strings.EqualFold(pc.Segments[0], qualifier) &&
				strings.EqualFold(strings.Join(pc.Segments[1:], "."), colName) {
				return ci
			}
		}
	}
	return -1
}

func resolveRowKeyFromPipelineRow(
	st *execState,
	tbl *catalog.TableDef,
	targetAlias string,
	pipeCols []prql.Column,
	origins []targetColOrigin,
	row []record.Value,
) (int64, bool, error) {
	if tbl.ClusteredPK {
		pkName := tbl.PKColumns[0]
		_, pkTableIdx, ok := tbl.Column(pkName)
		if !ok {
			return 0, false, fmt.Errorf("%w: clustered PK column %q not found on %q", ErrNotFound, pkName, tbl.Name)
		}
		ci := findTargetPipelineColIdx(tbl, targetAlias, pipeCols, origins, pkTableIdx, pkName)
		if ci < 0 || ci >= len(row) {
			return 0, false, fmt.Errorf("%w: primary key column %q not in pipeline output", ErrInvalidArgument, pkName)
		}
		if row[ci].IsNull() {
			return 0, false, nil
		}
		return row[ci].Int64(), true, nil
	}
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		if !idx.IsPKBacking {
			continue
		}
		specs := make([]record.KeyColumnSpec, len(idx.Keys))
		vals := make([]record.Value, len(idx.Keys))
		for j, k := range idx.Keys {
			colName := k.ColumnName
			if len(k.Segments) == 1 {
				colName = k.Segments[0]
			}
			colDef, tableColIdx, ok := tbl.Column(colName)
			if !ok {
				return 0, false, fmt.Errorf("%w: primary key column %q not found on %q", ErrNotFound, colName, tbl.Name)
			}
			ci := findTargetPipelineColIdx(tbl, targetAlias, pipeCols, origins, tableColIdx, colName)
			if ci < 0 || ci >= len(row) {
				return 0, false, fmt.Errorf(
					"%w: primary key column %q not in pipeline output",
					ErrInvalidArgument,
					colName,
				)
			}
			if row[ci].IsNull() {
				return 0, false, nil
			}
			rt, ok := prqlTypeToRecordType(colDef.Type)
			if !ok {
				return 0, false, record.ErrTypeMismatch
			}
			specs[j] = record.KeyColumnSpec{Type: rt, EnumID: colDef.EnumID}
			vals[j] = row[ci]
		}
		kBytes, err := record.EncodeKey(nil, specs, vals)
		if err != nil {
			return 0, false, err
		}
		rk, _, ok, err := (btree.Index{
			Root:          idx.RootPageID,
			Unique:        true,
			MaxValueBytes: st.maxValueBytes,
		}).LookupUnique(st.ctx, st.sctx.RW, kBytes)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, false, fmt.Errorf("%w: PK row not found", btree.ErrKeyNotFound)
		}
		return rk, true, nil
	}
	return 0, false, fmt.Errorf("%w: update/delete with join requires primary key on %q", ErrUnimplemented, tbl.Name)
}

func resolvePipelineTargetTable(cat *catalog.Catalog, p *prql.Pipeline) (*catalog.TableDef, string, error) {
	cur := p
	for cur != nil && cur.Subquery != nil {
		cur = cur.Subquery
	}
	if cur == nil || cur.Source == "" {
		return nil, "", fmt.Errorf("%w: DML pipeline missing target table", ErrInvalidArgument)
	}
	tbl, ok := cat.Table(cur.Source)
	if !ok {
		if _, isView := cat.View(cur.Source); isView {
			return nil, "", fmt.Errorf("%w: view %q is not updatable", ErrInvalidArgument, cur.Source)
		}
		return nil, "", fmt.Errorf("%w: table %q", ErrNotFound, cur.Source)
	}
	return tbl, cur.SourceAlias, nil
}

type targetColOrigin struct {
	isTarget    bool
	tableColIdx int
}

type trackedOriginCol struct {
	segs   []string
	origin targetColOrigin
}

func tracePipelineTargetOrigins(tbl *catalog.TableDef, p *prql.Pipeline) []targetColOrigin {
	cols := tracePipelineOriginCols(tbl, p)
	out := make([]targetColOrigin, len(cols))
	for i, c := range cols {
		out[i] = c.origin
	}
	return out
}

func tracePipelineOriginCols(tbl *catalog.TableDef, p *prql.Pipeline) []trackedOriginCol {
	if p == nil {
		return nil
	}
	var cols []trackedOriginCol
	switch {
	case p.Subquery != nil:
		cols = tracePipelineOriginCols(tbl, p.Subquery)
	case p.Source != "":
		cols = make([]trackedOriginCol, len(tbl.Columns))
		for i, c := range tbl.Columns {
			cols[i] = trackedOriginCol{
				segs:   []string{c.Name},
				origin: targetColOrigin{isTarget: true, tableColIdx: i},
			}
		}
	default:
		return nil
	}

	for _, tr := range p.Transforms {
		switch t := tr.(type) {
		case *prql.Join:
			if t.Side == prql.JoinSemi || t.Side == prql.JoinAnti {
				continue
			}
			for _, jc := range t.Columns {
				segs := slices.Clone(jc.Segments)
				if len(segs) == 0 && jc.Name != "" {
					segs = []string{jc.Name}
				}
				cols = append(cols, trackedOriginCol{segs: segs})
			}
		case *prql.Select:
			next := make([]trackedOriginCol, len(t.Fields))
			for i, f := range t.Fields {
				var segs []string
				if i < len(t.Segments) && len(t.Segments[i]) > 0 {
					segs = slices.Clone(t.Segments[i])
				} else if i < len(t.Names) && t.Names[i] != "" {
					segs = []string{t.Names[i]}
				}
				var org targetColOrigin
				if cr, ok := f.(*prql.ColumnRef); ok && len(cr.Path) == 0 &&
					cr.Index >= 0 && cr.Index < len(cols) {
					org = cols[cr.Index].origin
				}
				next[i] = trackedOriginCol{segs: segs, origin: org}
			}
			cols = next
		case *prql.Derive:
			for _, a := range t.Assignments {
				cols = applyOriginAssignment(cols, a)
			}
		case *prql.Window:
			for _, a := range t.Assignments {
				cols = applyOriginAssignment(cols, prql.Assignment{
					Name:     a.Name,
					Segments: a.Segments,
					Value:    nil,
				})
			}
		case *prql.Group:
			if win, ok := t.Body.(*prql.Window); ok {
				for _, a := range win.Assignments {
					cols = applyOriginAssignment(cols, prql.Assignment{
						Name:     a.Name,
						Segments: a.Segments,
						Value:    nil,
					})
				}
			} else {
				for i := range cols {
					cols[i].origin = targetColOrigin{}
				}
			}
		case *prql.SetOp, *prql.Aggregate:
			for i := range cols {
				cols[i].origin = targetColOrigin{}
			}
		}
	}
	return cols
}

func applyOriginAssignment(cols []trackedOriginCol, a prql.Assignment) []trackedOriginCol {
	segs := slices.Clone(a.Segments)
	if len(segs) == 0 && a.Name != "" {
		segs = []string{a.Name}
	}
	var org targetColOrigin
	if cr, ok := a.Value.(*prql.ColumnRef); ok && len(cr.Path) == 0 &&
		cr.Index >= 0 && cr.Index < len(cols) {
		org = cols[cr.Index].origin
	}
	if idx := findTrackedColBySegs(cols, segs); idx >= 0 {
		cols[idx].origin = org
		return cols
	}
	return append(cols, trackedOriginCol{segs: segs, origin: org})
}

func findTrackedColBySegs(cols []trackedOriginCol, segs []string) int {
	if len(segs) == 0 {
		return -1
	}
	for i, c := range cols {
		if len(c.segs) != len(segs) {
			continue
		}
		eq := true
		for j := range segs {
			if !strings.EqualFold(c.segs[j], segs[j]) {
				eq = false
				break
			}
		}
		if eq {
			return i
		}
	}
	return -1
}

func pipelineHasComplexOps(p *prql.Pipeline) bool {
	for cur := p; cur != nil; cur = cur.Subquery {
		if cur.Relation != nil {
			return true
		}
		for _, tr := range cur.Transforms {
			switch t := tr.(type) {
			case *prql.Join, *prql.SetOp, *prql.Aggregate:
				return true
			case *prql.Group:
				if _, isWin := t.Body.(*prql.Window); !isWin {
					return true
				}
			}
		}
	}
	return false
}

func pipelineHasSelectOrDerive(p *prql.Pipeline) bool {
	for cur := p; cur != nil; cur = cur.Subquery {
		for _, tr := range cur.Transforms {
			switch t := tr.(type) {
			case *prql.Select, *prql.Derive, *prql.Window:
				return true
			case *prql.Group:
				if _, isWin := t.Body.(*prql.Window); isWin {
					return true
				}
			}
		}
	}
	return false
}
