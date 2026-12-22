package db

import (
	"context"
	"fmt"
	"runtime/trace"
	"slices"
	"strconv"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
)

func makeTableStatsProvider(ctx context.Context, r pager.PageReader) plan.TableStatsProvider {
	if r == nil {
		return nil
	}
	var cache map[page.ID]plan.TableStats
	return func(tbl *catalog.TableDef) (plan.TableStats, bool) {
		if tbl == nil || tbl.RootPageID == page.SuperblockPageID {
			return plan.TableStats{}, false
		}
		if cache != nil {
			if st, ok := cache[tbl.RootPageID]; ok {
				return st, true
			}
		}
		st, err := (btree.Table{Root: tbl.RootPageID}).EstimateStats(ctx, r)
		if err != nil {
			return plan.TableStats{}, false
		}
		out := plan.TableStats{
			RowCount:  st.RowCount,
			LeafPages: st.LeafPages,
			Depth:     st.Depth,
		}
		if cache == nil {
			cache = make(map[page.ID]plan.TableStats, 4)
		}
		cache[tbl.RootPageID] = out
		return out, true
	}
}

func (e *Engine) executePipelineStmt(
	ctx context.Context,
	query string,
	p *ir.Pipeline,
	pa parsedArgs,
	txReader pager.PageReader,
	cat *catalog.Catalog,
	wcat *catalog.WriteCatalog,
	onClose func() error,
	materialize bool,
	allowCache bool,
) (*Rows, error) {
	spec, serr := collectStmtParams(&ir.PipelineStmt{Pipeline: p})
	if serr != nil {
		if onClose != nil {
			_ = onClose()
		}
		return nil, serr
	}
	var compileReg *trace.Region
	if trace.IsEnabled() {
		compileReg = trace.StartRegion(ctx, "ghala.query_compile")
	}
	physPlan, err := plan.OptimizeQuery(p, plan.OptimizeOptions{
		Catalog: cat,
		Folder:  constantFolder{},
		Stats:   makeTableStatsProvider(ctx, txReader),
	})
	if err != nil {
		if compileReg != nil {
			compileReg.End()
		}
		if onClose != nil {
			_ = onClose()
		}
		return nil, NormalizeQueryError(err, query)
	}
	cp, err := exec.Build(physPlan)
	if compileReg != nil {
		compileReg.End()
	}
	if err != nil {
		if onClose != nil {
			_ = onClose()
		}
		return nil, NormalizeQueryError(err, query)
	}
	if allowCache && e.planCacheSize > 0 && !p.Explain {
		e.planCache.recordMiss()
		latest := e.catMgr.Latest()
		if latest != nil && cat.Epoch() == latest.Epoch() && cat.SchemaRootPageID() == latest.SchemaRootPageID() {
			e.planCache.put(cat.Epoch(), query, cp, spec)
		}
	}
	if trace.IsEnabled() {
		defer trace.StartRegion(ctx, "ghala.query_exec").End()
	}
	return e.executeCompiledPipeline(ctx, cp, spec, pa, txReader, cat, wcat, onClose, materialize)
}

func (e *Engine) executeCompiledPipeline(
	ctx context.Context,
	cp *exec.CompiledPlan,
	spec stmtParamSpec,
	pa parsedArgs,
	txReader pager.PageReader,
	cat *catalog.Catalog,
	wcat *catalog.WriteCatalog,
	onClose func() error,
	materialize bool,
) (*Rows, error) {
	params, err := bindStmtParams(spec, pa, false)
	if err != nil {
		if onClose != nil {
			_ = onClose()
		}
		return nil, err
	}
	collectTrace := e.collectQueryStats()
	ectx := e.newExecContext(txReader, cat, wcat, params)
	op, err := cp.NewExecution(ectx)
	if err != nil {
		if onClose != nil {
			_ = onClose()
		}
		return nil, NormalizeError(err)
	}

	if cp.IsExplain() {
		var pagesRead int64
		var tMat time.Time
		if collectTrace {
			tMat = e.now()
		}
		if cp.IsAnalyze() {
			var cerr error
			_, pagesRead, cerr = materializeAndCloseOperatorWithStats(ctx, op, ectx.Mem, collectTrace, false)
			if cerr != nil {
				if onClose != nil {
					_ = onClose()
				}
				return nil, NormalizeError(cerr)
			}
		}
		planText := op.Explain().Format(cp.IsAnalyze())
		_ = op.Close()
		if onClose != nil {
			if cerr := onClose(); cerr != nil {
				return nil, NormalizeError(cerr)
			}
		}
		rows, rerr := newExplainRows(planText)
		if rerr != nil {
			return nil, NormalizeError(rerr)
		}
		if collectTrace {
			rows.trace = &rowsTraceState{
				execSink:     queryTraceFromContext(ctx),
				nowFn:        e.now,
				pagesRead:    pagesRead,
				peakMem:      ectx.Mem.Peak(),
				activeDur:    e.now().Sub(tMat),
				hasActiveDur: cp.IsAnalyze(),
			}
		}
		return rows, nil
	}

	prqlCols := cp.PRQLSchema()
	colNames := columnNamesFromPRQL(prqlCols, len(cp.Schema()))
	colTypes := cp.Schema()

	if materialize {
		var tMat time.Time
		if collectTrace {
			tMat = e.now()
		}
		matChunks, pagesRead, merr := materializeAndCloseOperatorWithStats(ctx, op, ectx.Mem, collectTrace, true)
		if onClose != nil {
			if cerr := onClose(); cerr != nil && merr == nil {
				merr = cerr
			}
		}
		if merr != nil {
			closeChunks(matChunks)
			return nil, NormalizeError(merr)
		}
		rows := newMaterializedRows(colNames, colTypes, prqlCols, matChunks)
		if collectTrace {
			rows.trace = &rowsTraceState{
				execSink:     queryTraceFromContext(ctx),
				nowFn:        e.now,
				pagesRead:    pagesRead,
				peakMem:      ectx.Mem.Peak(),
				activeDur:    e.now().Sub(tMat),
				hasActiveDur: true,
			}
		}
		return rows, nil
	}

	var tOpen time.Time
	if collectTrace {
		tOpen = e.now()
	}
	rows, err := newStreamingRows(ctx, op, colNames, colTypes, prqlCols, onClose)
	if err != nil {
		return nil, err
	}
	if collectTrace {
		rows.trace = &rowsTraceState{
			execSink:     queryTraceFromContext(ctx),
			nowFn:        e.now,
			mem:          ectx.Mem,
			activeDur:    e.now().Sub(tOpen),
			hasActiveDur: true,
		}
	}
	return rows, nil
}

func (e *Engine) execLoweredInWriteTx(
	ctx context.Context,
	query string,
	lowered ir.Statement,
	pa parsedArgs,
	rw pager.PageReadWriter,
	wcat *catalog.WriteCatalog,
	needRows bool,
	materialize bool,
	allowUnusedNamed bool,
	allowCache bool,
	usedNamed map[string]bool,
	skipStmtSavepoint bool,
) (*Rows, ExecResult, error) {
	switch s := lowered.(type) {
	case *ir.PipelineStmt:
		spec, serr := collectStmtParams(s)
		if serr != nil {
			return nil, ExecResult{}, serr
		}
		stmtPA := pa
		if allowUnusedNamed && pa.isNamed {
			markUsedNamed(spec, usedNamed)
		}
		rows, err := e.executePipelineStmt(
			ctx, query, s.Pipeline, filterNamedArgs(spec, stmtPA, allowUnusedNamed),
			rw, wcat.Current(), wcat, nil, materialize, false,
		)
		if err != nil {
			return nil, ExecResult{}, err
		}
		if !needRows {
			return nil, ExecResult{}, drainAndCloseRows(rows)
		}
		return rows, ExecResult{}, nil

	case *ir.InsertStmt, *ir.UpdateStmt, *ir.DeleteStmt:
		spec, serr := collectStmtParams(s)
		if serr != nil {
			return nil, ExecResult{}, serr
		}
		if allowUnusedNamed && pa.isNamed {
			markUsedNamed(spec, usedNamed)
		}
		if allowCache && e.planCacheSize > 0 && !allowUnusedNamed && !wcat.HasUncommittedDDL() {
			curCat := wcat.Current()
			latest := e.catMgr.Latest()
			if latest != nil && curCat.Epoch() == latest.Epoch() &&
				curCat.SchemaRootPageID() == latest.SchemaRootPageID() {
				if cdml, cerr := stmt.CompileDML(curCat, s); cerr == nil {
					e.planCache.putDML(curCat.Epoch(), query, cdml, spec)
					return e.executeCompiledDMLInTx(
						ctx, cdml, spec, pa, nil, rw, wcat, needRows, materialize, skipStmtSavepoint,
					)
				}
			}
		}
		params, err := bindStmtParams(spec, pa, allowUnusedNamed)
		if err != nil {
			return nil, ExecResult{}, err
		}
		sctx := e.newStmtContext(rw, wcat, params)
		sctx.SkipStmtSavepoint = skipStmtSavepoint
		op, res, err := stmt.ExecuteDML(ctx, sctx, s)
		if err != nil {
			return nil, ExecResult{}, NormalizeError(err)
		}
		return e.wrapDMLResult(ctx, sctx, op, res, s, needRows, materialize)

	case *ir.CreateTypeStmt, *ir.CreateEnumStmt, *ir.CreateTableStmt,
		*ir.ImportTableStmt, *ir.CreateViewStmt, *ir.DropViewStmt,
		*ir.CreateIndexStmt, *ir.DropStmt, *ir.AlterTableStmt:
		if _, err := bindStmtParams(stmtParamSpec{}, pa, allowUnusedNamed); err != nil {
			return nil, ExecResult{}, err
		}
		sctx := e.newStmtContext(rw, wcat, nil)
		sctx.SkipStmtSavepoint = skipStmtSavepoint
		if err := stmt.ExecuteDDL(ctx, sctx, s); err != nil {
			return nil, ExecResult{}, NormalizeError(err)
		}
		return nil, ExecResult{}, nil

	default:
		return nil, ExecResult{}, fmt.Errorf("%w: unsupported statement %T", ErrInvalidArgument, lowered)
	}
}

func (e *Engine) executeCompiledDMLInTx(
	ctx context.Context,
	cd *stmt.CompiledDML,
	spec stmtParamSpec,
	pa parsedArgs,
	wtx *WriteTx,
	rw pager.PageReadWriter,
	wcat *catalog.WriteCatalog,
	needRows bool,
	materialize bool,
	skipStmtSavepoint bool,
) (*Rows, ExecResult, error) {
	params, err := bindStmtParams(spec, pa, false)
	if err != nil {
		return nil, ExecResult{}, err
	}
	var sctx *stmt.StmtContext
	reused := false
	if wtx != nil && (!needRows || len(returningAssignments(cd.Stmt())) == 0) {
		sctx = wtx.stmtContextForExec(params, skipStmtSavepoint)
		reused = sctx == &wtx.stmtCtx
	} else {
		sctx = e.newStmtContext(rw, wcat, params)
		sctx.SkipStmtSavepoint = skipStmtSavepoint
	}
	if reused {
		defer func() {
			sctx.Params = nil
		}()
	}
	op, res, err := stmt.ExecuteCompiledDML(ctx, sctx, cd)
	if err != nil {
		return nil, ExecResult{}, NormalizeError(err)
	}
	return e.wrapDMLResult(ctx, sctx, op, res, cd.Stmt(), needRows, materialize)
}

func (e *Engine) wrapDMLResult(
	ctx context.Context,
	sctx *stmt.StmtContext,
	op exec.Operator,
	res stmt.ExecResult,
	s ir.Statement,
	needRows bool,
	materialize bool,
) (*Rows, ExecResult, error) {
	outRes := res
	if op == nil {
		return nil, outRes, nil
	}
	if !needRows {
		_ = op.Close()
		return nil, outRes, nil
	}
	assigns := returningAssignments(s)
	colTypes := op.Schema()
	colNames, prqlCols := columnNamesFromAssignments(assigns, len(colTypes))
	collectTrace := e.collectQueryStats()
	if materialize {
		var mem *eval.MemoryAccount
		if sctx != nil {
			mem = sctx.Mem
		}
		matChunks, pagesRead, merr := materializeAndCloseOperatorWithStats(ctx, op, mem, collectTrace, true)
		if merr != nil {
			return nil, ExecResult{}, NormalizeError(merr)
		}
		rows := newMaterializedRows(colNames, colTypes, prqlCols, matChunks)
		if collectTrace {
			qt := queryTraceFromContext(ctx)
			var activeDur time.Duration
			if qt != nil {
				activeDur = max(e.now().Sub(qt.start)-qt.activeDur, 0)
			}
			var peakMem int64
			if sctx != nil && sctx.Mem != nil {
				peakMem = sctx.Mem.Peak()
			}
			rows.trace = &rowsTraceState{
				execSink:     qt,
				nowFn:        e.now,
				pagesRead:    pagesRead,
				peakMem:      peakMem,
				activeDur:    activeDur,
				hasActiveDur: true,
			}
		}
		return rows, outRes, nil
	}
	rows, rerr := newStreamingRows(ctx, op, colNames, colTypes, prqlCols, nil)
	if rerr == nil && collectTrace {
		qt := queryTraceFromContext(ctx)
		var activeDur time.Duration
		if qt != nil {
			activeDur = max(e.now().Sub(qt.start)-qt.activeDur, 0)
		}
		var mem *eval.MemoryAccount
		if sctx != nil {
			mem = sctx.Mem
		}
		rows.trace = &rowsTraceState{
			execSink:     qt,
			nowFn:        e.now,
			mem:          mem,
			activeDur:    activeDur,
			hasActiveDur: true,
		}
	}
	return rows, outRes, rerr
}

func markUsedNamed(spec stmtParamSpec, used map[string]bool) {
	if used == nil {
		return
	}
	for idx := 1; idx < len(spec.names); idx++ {
		if spec.names[idx] != "" {
			used[spec.names[idx]] = true
		}
	}
}

func filterNamedArgs(spec stmtParamSpec, pa parsedArgs, allowUnused bool) parsedArgs {
	if !allowUnused || !pa.isNamed {
		return pa
	}
	sub := make(map[string]record.Value, len(spec.names))
	for idx := 1; idx < len(spec.names); idx++ {
		name := spec.names[idx]
		if name != "" {
			if val, ok := pa.named[name]; ok {
				sub[name] = val
			}
		}
	}
	return parsedArgs{isNamed: true, named: sub}
}

func returningAssignments(s ir.Statement) []ir.Assignment {
	switch v := s.(type) {
	case *ir.InsertStmt:
		return v.Returning
	case *ir.UpdateStmt:
		return v.Returning
	case *ir.DeleteStmt:
		return v.Returning
	default:
		return nil
	}
}

func columnNamesFromPRQL(cols []ir.Column, count int) []string {
	n := max(len(cols), count)
	names := make([]string, n)
	for i := range n {
		if i < len(cols) && cols[i].Name != "" {
			names[i] = cols[i].Name
		} else {
			names[i] = "col_" + strconv.Itoa(i)
		}
	}
	return names
}

func columnNamesFromAssignments(assigns []ir.Assignment, count int) ([]string, []ir.Column) {
	n := max(len(assigns), count)
	names := make([]string, n)
	cols := make([]ir.Column, n)
	for i := range n {
		var name string
		var segs []string
		if i < len(assigns) {
			name = assigns[i].Name
			segs = slices.Clone(assigns[i].Segments)
			if name == "" && len(segs) > 0 {
				name = segs[len(segs)-1]
			}
		}
		if name == "" {
			name = "col_" + strconv.Itoa(i)
		}
		names[i] = name
		cols[i] = ir.Column{Name: name, Segments: segs}
	}
	return names, cols
}

func drainAndCloseRows(r *Rows) error {
	if r == nil {
		return nil
	}
	for r.Next() {
	}
	err := r.Err()
	cerr := r.Close()
	if err != nil {
		return err
	}
	return cerr
}
