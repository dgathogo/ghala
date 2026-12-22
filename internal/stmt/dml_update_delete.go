package stmt

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

// ---------------------------------------------------------------------------
// UPDATE & DELETE
// ---------------------------------------------------------------------------

type dmlSpoolTarget struct {
	rowKey      int64
	pipelineRow []record.Value
}

func executeUpdateWithPlan(
	st *execState,
	s *ir.UpdateStmt,
	cu *compiledUpdate,
) (exec.Operator, ExecResult, error) {
	cat := st.sctx.WCat.Current()
	tbl, targetAlias, err := resolvePipelineTargetTable(cat, s.Pipeline)
	if err != nil {
		return nil, ExecResult{}, err
	}
	tablePRQL := cat.TablePRQLColumns(tbl)
	var (
		origins          []targetColOrigin
		needPipelineVals bool
		spoolPlan        *exec.CompiledPlan
		assignExprs      []ir.Expr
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
		assignExprs = make([]ir.Expr, len(s.Assignments))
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
		var evalSchema []ir.Column
		releaseEvalVals := func() {}
		if tgt.pipelineRow != nil {
			evalVals = tgt.pipelineRow
			evalSchema = s.Pipeline.Columns
		} else {
			evalVals, releaseEvalVals, err = detoastSliceIfReferenced(
				st.ctx, st.sctx.RW, st.mem, tbl.RecordSchema(), oldRawVals, assignExprs, st.maxValueBytes,
			)
			if err != nil {
				return nil, ExecResult{}, err
			}
			evalSchema = tablePRQL
		}

		ectx := &eval.EvalContext{
			Row:    eval.SliceRowView(evalVals),
			Params: st.sctx.Params,
			Now:    st.now,
			HasNow: true,
			Schema: evalSchema,
			Mem:    st.mem,
		}
		newVals := slices.Clone(oldRawVals)
		var assignReleases []func()
		releaseRowMem := func() {
			for _, fn := range assignReleases {
				fn()
			}
			assignReleases = nil
			releaseEvalVals()
		}
		for i, a := range s.Assignments {
			if cu != nil && i < len(cu.assignTargets) {
				tgtMap := cu.assignTargets[i]
				var preEval *eval.ExprEvaluator
				if i < len(cu.assignEvals) {
					preEval = cu.assignEvals[i]
				}
				rel, err := applyResolvedAssignmentToRow(
					st, cat, tbl, newVals, tgtMap.colIdx, tgtMap.fieldPath, a.Value, preEval, nil, ectx,
				)
				if err != nil {
					releaseRowMem()
					return nil, ExecResult{}, err
				}
				if rel != nil {
					assignReleases = append(assignReleases, rel)
				}
			} else {
				rel, err := applyAssignmentToRow(
					st, cat, tbl, newVals, a.Segments, a.Name, a.Value, nil, ectx,
				)
				if err != nil {
					releaseRowMem()
					return nil, ExecResult{}, err
				}
				if rel != nil {
					assignReleases = append(assignReleases, rel)
				}
			}
		}

		_, updErr := applyRowUpdate(
			st, cat, tbl, tablePRQL, tblBT, tgt.rowKey, oldRowBytes, oldRawVals, newVals,
			affectedIndexes, s.Returning, s.Pipeline.Columns, origins, tgt.pipelineRow, retBuilder, false, &res,
		)
		releaseRowMem()
		if updErr != nil {
			return nil, ExecResult{}, updErr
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
	tablePRQL []ir.Column,
	tblBT btree.Table,
	oldRowKey int64,
	oldRowBytes []byte,
	oldRawVals, newVals []record.Value,
	affectedIndexes []bool,
	returningAssigns []ir.Assignment,
	pipeCols []ir.Column,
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
			return 0, fmt.Errorf("%w: clustered PK column not found on %q", catalog.ErrNotFound, tbl.Name)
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

	newRowBytes, _, err := record.EncodeRowWithTOASTLimitTo(
		st.ctx,
		st.sctx.RW,
		tbl.RecordSchema(),
		newVals,
		record.DefaultInlineTargetBytes,
		st.maxValueBytes,
		st.encScratch[:0],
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
		if newRowKey != oldRowKey {
			newFull, releaseNew, err := st.detoastForFTS(tbl, newVals)
			if err != nil {
				return 0, err
			}
			defer releaseNew()
			if err := freeReplacedToastPointers(
				st.ctx,
				st.sctx.RW,
				tbl.RecordSchema(),
				oldRowBytes,
				newRowBytes,
			); err != nil {
				return 0, err
			}
			if err := st.ftsOnDelete(tbl, oldRowKey); err != nil {
				return 0, err
			}
			if err := st.ftsOnInsert(tbl, newRowKey, newFull); err != nil {
				return 0, err
			}
		} else if ftsIndexedColsChanged(tbl, oldRawVals, newVals) {
			oldFull, releaseOld, err := st.detoastForFTS(tbl, oldRawVals)
			if err != nil {
				return 0, err
			}
			defer releaseOld()
			newFull, releaseNew, err := st.detoastForFTS(tbl, newVals)
			if err != nil {
				return 0, err
			}
			defer releaseNew()
			if err := freeReplacedToastPointers(
				st.ctx,
				st.sctx.RW,
				tbl.RecordSchema(),
				oldRowBytes,
				newRowBytes,
			); err != nil {
				return 0, err
			}
			if err := st.ftsOnUpdate(tbl, newRowKey, oldFull, newFull); err != nil {
				return 0, err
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
		retRow, relRet, err := buildReturningRow(st, tbl, newVals, returningAssigns, pipeCols, origins, pipelineRow)
		if err != nil {
			return 0, err
		}
		err = retBuilder.addRow(retRow)
		relRet()
		if err != nil {
			return 0, err
		}
	}
	return newRowKey, nil
}

func executeDeleteWithPlan(
	st *execState,
	s *ir.DeleteStmt,
	cd *compiledDelete,
) (exec.Operator, ExecResult, error) {
	cat := st.sctx.WCat.Current()
	tbl, targetAlias, err := resolvePipelineTargetTable(cat, s.Pipeline)
	if err != nil {
		return nil, ExecResult{}, err
	}
	tablePRQL := cat.TablePRQLColumns(tbl)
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
	fkState := newCascadeDeleteState(st.mem)
	defer fkState.release()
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
	tablePRQL []ir.Column,
	tblBT btree.Table,
	rowKey int64,
	returningAssigns []ir.Assignment,
	pipeCols []ir.Column,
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
	if depth > 0 || tableHasIncomingCascade(cat.IncomingFKs(tbl.Name)) {
		if err := fkState.markVisited(tbl.Name, rowKey); err != nil {
			return false, err
		}
	}

	oldRawVals, err := record.DecodeRow(oldRowBytes, tbl.RecordSchema(), nil)
	if err != nil {
		return false, err
	}
	oldToasts, err := record.InspectToastPointers(oldRowBytes, tbl.RecordSchema())
	if err != nil {
		return false, err
	}

	if retBuilder != nil {
		retRow, relRet, err := buildReturningRow(st, tbl, oldRawVals, returningAssigns, pipeCols, origins, pipelineRow)
		if err != nil {
			return false, err
		}
		err = retBuilder.addRow(retRow)
		relRet()
		if err != nil {
			return false, err
		}
	}

	refVals, relRefVals, err := detoastIncomingRefCols(st, cat, tbl, oldRawVals)
	if err != nil {
		return false, err
	}
	defer relRefVals()

	needFTSDelete := st.ftsActive(tbl)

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
		if err := st.ftsOnDelete(tbl, rowKey); err != nil {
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
	param        *ir.Param
	lit          *ir.Literal
}

func matchPointLookup(tbl *catalog.TableDef, p *ir.Pipeline) *dmlPointLookup {
	if tbl == nil || p == nil || p.Relation != nil || p.Subquery != nil || len(p.Transforms) != 1 {
		return nil
	}
	flt, ok := p.Transforms[0].(*ir.Filter)
	if !ok || flt.Predicate == nil {
		return nil
	}
	var left, right ir.Expr
	switch ex := flt.Predicate.(type) {
	case *ir.Binary:
		if ex.Op != token.TokenEq {
			return nil
		}
		left, right = ex.Left, ex.Right
	case *ir.Call:
		if ex.Func != "std.eq" || len(ex.Args) != 2 {
			return nil
		}
		left, right = ex.Args[0].Value, ex.Args[1].Value
	default:
		return nil
	}

	var ref *ir.ColumnRef
	var rhs ir.Expr
	if r, ok := left.(*ir.ColumnRef); ok && len(r.Path) == 0 {
		ref, rhs = r, right
	} else if r, ok := right.(*ir.ColumnRef); ok && len(r.Path) == 0 {
		ref, rhs = r, left
	} else {
		return nil
	}
	if ref.Index < 0 || ref.Index >= len(tbl.Columns) || !strings.EqualFold(tbl.Columns[ref.Index].Name, ref.Name) {
		return nil
	}

	var pNode *ir.Param
	var lNode *ir.Literal
	switch rv := rhs.(type) {
	case *ir.Param:
		pNode = rv
	case *ir.Literal:
		lNode = rv
	default:
		return nil
	}

	col := tbl.Columns[ref.Index]
	if col.Type == ir.TypeFloat || col.Type == ir.TypeEnum {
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
		raw, err = eval.EvalParam(pl.param, st.sctx.Params)
	} else {
		raw, err = eval.EvalLiteral(pl.lit)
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
		return 0, false, fmt.Errorf("%w: unique index slot %d out of range", catalog.ErrNotFound, pl.uniqueIdxPos)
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
	assigns []ir.Assignment,
	pipeCols []ir.Column,
	origins []targetColOrigin,
	pipelineRow []record.Value,
) ([]record.Value, func(), error) {
	noop := func() {}
	if pipelineRow != nil {
		merged := slices.Clone(pipelineRow)
		var releases []func()
		release := func() {
			for _, fn := range releases {
				fn()
			}
			releases = nil
		}
		for i := range pipeCols {
			if i >= len(merged) {
				break
			}
			if i < len(origins) && origins[i].isTarget && origins[i].tableColIdx < len(tableVals) {
				colIdx := origins[i].tableColIdx
				v, rel, err := detoastSingleCol(
					st.ctx, st.sctx.RW, st.mem, tbl.RecordSchema(), colIdx, tableVals[colIdx], st.maxValueBytes,
				)
				if err != nil {
					release()
					return nil, noop, err
				}
				releases = append(releases, rel)
				merged[i] = v
			}
		}
		return merged, release, nil
	}
	exprs := make([]ir.Expr, len(assigns))
	for i, a := range assigns {
		exprs[i] = a.Value
	}
	return detoastSliceIfReferenced(
		st.ctx, st.sctx.RW, st.mem, tbl.RecordSchema(), tableVals, exprs, st.maxValueBytes,
	)
}
