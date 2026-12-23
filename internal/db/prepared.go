package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
)

// PreparedStmt is a reusable compiled handle for a single query or DML statement.
type PreparedStmt struct {
	eng    *Engine
	query  string
	parsed []prql.ParsedStatement

	mu          sync.RWMutex
	epoch       uint64
	compiled    *exec.CompiledPlan
	dml         *stmt.CompiledDML
	spec        stmtParamSpec
	rawFallback bool

	closed atomic.Bool
}

// Prepare parses and pre-compiles a single query or DML statement against the latest catalog.
// Multi-statement scripts, DDL, EXPLAIN, and forward-referenced tables fall back at execution time.
func (e *Engine) Prepare(ctx context.Context, query string) (*PreparedStmt, error) {
	if err := e.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("%w: empty query", ErrInvalidArgument)
	}

	ps := &PreparedStmt{
		eng:   e,
		query: query,
	}

	latest := e.catMgr.Latest()
	if latest != nil && e.planCacheSize > 0 {
		if cp, cd, spec, ok := e.planCache.getEntry(latest.Epoch(), query); ok {
			ps.epoch = latest.Epoch()
			ps.compiled = cp
			ps.dml = cd
			ps.spec = spec
			return ps, nil
		}
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return nil, NormalizeQueryError(err, query)
	}
	ps.parsed = parsed
	if len(parsed) != 1 || latest == nil {
		ps.rawFallback = true
		return ps, nil
	}

	if err := ps.compileLockedForCatalog(ctx, latest, parsed, nil); err != nil {
		return nil, err
	}
	return ps, nil
}

func (ps *PreparedStmt) optimizePreparedPipeline(
	ctx context.Context,
	p *ir.Pipeline,
	cat *catalog.Catalog,
	r pager.PageReader,
) (*plan.PhysicalPlan, error) {
	var stats plan.TableStatsProvider
	var statsCtxErr error
	if r != nil {
		stats = makeTableStatsProvider(ctx, r)
	} else {
		var lazyRtx *pager.ReadTx
		defer func() {
			if lazyRtx != nil {
				_ = lazyRtx.Close()
			}
		}()
		var inner plan.TableStatsProvider
		var unavailable bool
		stats = func(tbl *catalog.TableDef) (plan.TableStats, bool) {
			if unavailable {
				return plan.TableStats{}, false
			}
			if inner == nil {
				var err error
				lazyRtx, err = ps.eng.pager.BeginReadContext(ctx)
				if err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						statsCtxErr = err
					}
					unavailable = true
					return plan.TableStats{}, false
				}
				sb := lazyRtx.Superblock()
				if sb.SchemaEpoch != cat.Epoch() || sb.SchemaRootPageID != cat.SchemaRootPageID() {
					_ = lazyRtx.Close()
					lazyRtx = nil
					unavailable = true
					return plan.TableStats{}, false
				}
				inner = makeTableStatsProvider(ctx, lazyRtx)
			}
			return inner(tbl)
		}
	}
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{
		Catalog: cat,
		Folder:  constantFolder{},
		Stats:   stats,
	})
	if statsCtxErr != nil {
		return nil, statsCtxErr
	}
	return phys, err
}

func (ps *PreparedStmt) compileLockedForCatalog(
	ctx context.Context,
	cat *catalog.Catalog,
	parsed []prql.ParsedStatement,
	r pager.PageReader,
) error {
	if len(parsed) != 1 || cat == nil {
		ps.rawFallback = true
		ps.compiled = nil
		ps.dml = nil
		ps.epoch = 0
		return nil
	}
	lowered, err := prql.NewCompiler().Lower(parsed[0], cat)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) || errors.Is(err, ErrNotFound) {
			ps.rawFallback = true
			ps.compiled = nil
			ps.dml = nil
			ps.epoch = 0
			return nil
		}
		return NormalizeQueryError(err, ps.query)
	}

	switch s := lowered.(type) {
	case *ir.PipelineStmt:
		if s.Pipeline.Explain {
			ps.rawFallback = true
			ps.compiled = nil
			ps.dml = nil
			ps.epoch = 0
			return nil
		}
		spec, serr := collectStmtParams(s)
		if serr != nil {
			return serr
		}
		physPlan, err := ps.optimizePreparedPipeline(ctx, s.Pipeline, cat, r)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) || errors.Is(err, ErrNotFound) {
				ps.rawFallback = true
				ps.compiled = nil
				ps.dml = nil
				ps.epoch = 0
				return nil
			}
			return NormalizeQueryError(err, ps.query)
		}
		cp, err := exec.Build(physPlan)
		if err != nil {
			return NormalizeQueryError(err, ps.query)
		}
		ps.rawFallback = false
		ps.epoch = cat.Epoch()
		ps.compiled = cp
		ps.dml = nil
		ps.spec = spec
		if ps.eng.planCacheSize > 0 {
			latest := ps.eng.catMgr.Latest()
			if latest != nil && cat.Epoch() == latest.Epoch() && cat.SchemaRootPageID() == latest.SchemaRootPageID() {
				ps.eng.planCache.put(cat.Epoch(), ps.query, cp, spec)
			}
		}
		return nil

	case *ir.InsertStmt, *ir.UpdateStmt, *ir.DeleteStmt:
		cd, err := stmt.CompileDML(cat, lowered)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) || errors.Is(err, ErrNotFound) {
				ps.rawFallback = true
				ps.compiled = nil
				ps.dml = nil
				ps.epoch = 0
				return nil
			}
			return NormalizeQueryError(err, ps.query)
		}
		spec, serr := collectStmtParams(lowered)
		if serr != nil {
			return serr
		}
		ps.rawFallback = false
		ps.epoch = cat.Epoch()
		ps.compiled = nil
		ps.dml = cd
		ps.spec = spec
		if ps.eng.planCacheSize > 0 {
			latest := ps.eng.catMgr.Latest()
			if latest != nil && cat.Epoch() == latest.Epoch() && cat.SchemaRootPageID() == latest.SchemaRootPageID() {
				ps.eng.planCache.putDML(cat.Epoch(), ps.query, cd, spec)
			}
		}
		return nil

	default:
		ps.rawFallback = true
		ps.compiled = nil
		ps.dml = nil
		ps.epoch = 0
		return nil
	}
}

func (ps *PreparedStmt) ensureForCatalog(
	ctx context.Context,
	cat *catalog.Catalog,
	r pager.PageReader,
) (uint64, bool, *exec.CompiledPlan, *stmt.CompiledDML, stmtParamSpec, bool, error) {
	ps.mu.RLock()
	if ps.rawFallback {
		ps.mu.RUnlock()
		return 0, false, nil, nil, stmtParamSpec{}, true, nil
	}
	if cat != nil && ps.epoch == cat.Epoch() && (ps.compiled != nil || ps.dml != nil) {
		epoch, cp, cd, spec := ps.epoch, ps.compiled, ps.dml, ps.spec
		ps.mu.RUnlock()
		return epoch, true, cp, cd, spec, false, nil
	}
	ps.mu.RUnlock()

	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.rawFallback {
		return 0, false, nil, nil, stmtParamSpec{}, true, nil
	}
	if cat != nil && ps.epoch == cat.Epoch() && (ps.compiled != nil || ps.dml != nil) {
		return ps.epoch, true, ps.compiled, ps.dml, ps.spec, false, nil
	}
	if cat != nil && ps.eng.planCacheSize > 0 {
		if cp, cd, spec, ok := ps.eng.planCache.getEntry(cat.Epoch(), ps.query); ok {
			ps.epoch = cat.Epoch()
			ps.compiled = cp
			ps.dml = cd
			ps.spec = spec
			return ps.epoch, true, cp, cd, spec, false, nil
		}
	}
	if ps.parsed == nil {
		parsed, err := prql.ParseStatements(ps.query)
		if err != nil {
			return 0, false, nil, nil, stmtParamSpec{}, false, NormalizeQueryError(err, ps.query)
		}
		ps.parsed = parsed
	}
	if err := ps.compileLockedForCatalog(ctx, cat, ps.parsed, r); err != nil {
		return 0, false, nil, nil, stmtParamSpec{}, false, err
	}
	return ps.epoch, false, ps.compiled, ps.dml, ps.spec, ps.rawFallback, nil
}

// Close releases the prepared statement handle idempotently.
func (ps *PreparedStmt) Close() error {
	if ps != nil {
		ps.closed.Store(true)
	}
	return nil
}

func (ps *PreparedStmt) checkUsable(ctx context.Context) (context.Context, error) {
	if ps == nil || ps.closed.Load() {
		return nil, ErrClosed
	}
	if err := ps.eng.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return ctx, nil
}

// Exec executes the prepared statement autocommitted and returns mutation counts.
func (ps *PreparedStmt) Exec(ctx context.Context, args ...any) (ExecResult, error) {
	rows, res, err := ps.execAutocommit(ctx, false, args...)
	if rows != nil {
		derr := drainAndCloseRows(rows)
		if err == nil {
			err = derr
		}
	}
	return res, err
}

// Query executes the prepared statement autocommitted and returns result rows.
func (ps *PreparedStmt) Query(ctx context.Context, args ...any) (*Rows, error) {
	rows, _, err := ps.execAutocommit(ctx, true, args...)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return newEmptyRows(), nil
	}
	return rows, nil
}

func preparedStmtKind(wantRows bool) string {
	if wantRows {
		return "query"
	}
	return "exec"
}

func delegatePrepared(
	ctx context.Context,
	wantRows bool,
	query string,
	args []any,
	delegated *bool,
	queryFn func(context.Context, string, ...any) (*Rows, error),
	execFn func(context.Context, string, ...any) (ExecResult, error),
) (*Rows, ExecResult, error) {
	*delegated = true
	if wantRows {
		rows, err := queryFn(ctx, query, args...)
		return rows, ExecResult{}, err
	}
	res, err := execFn(ctx, query, args...)
	return nil, res, err
}

func execPreparedPipeline(
	ctx context.Context,
	eng *Engine,
	cp *exec.CompiledPlan,
	spec stmtParamSpec,
	pa parsedArgs,
	tx pager.PageReader,
	cat *catalog.Catalog,
	wcat *catalog.WriteCatalog,
	onClose func() error,
	materialize bool,
	wantRows bool,
	tracedRows **Rows,
) (*Rows, error) {
	rows, err := eng.executeCompiledPipeline(ctx, cp, spec, pa, tx, cat, wcat, onClose, materialize)
	if err != nil {
		return nil, err
	}
	if !wantRows {
		*tracedRows = rows
		return nil, drainAndCloseRows(rows)
	}
	return rows, nil
}

func (ps *PreparedStmt) execAutocommit(
	ctx context.Context,
	wantRows bool,
	args ...any,
) (rowsOut *Rows, resOut ExecResult, errOut error) {
	ctx, err := ps.checkUsable(ctx)
	if err != nil {
		return nil, ExecResult{}, err
	}
	delegated := false
	stmtKind := preparedStmtKind(wantRows)
	qStart, qTrack := ps.eng.startQueryLogTimer(ctx)
	var qt *queryTrace
	var tracedRows *Rows
	defer func() {
		if !delegated {
			ps.eng.finishQueryMetric(ctx, qStart, qTrack, ps.query, errOut)
			if wantRows && errOut == nil && rowsOut != nil {
				qt.finishQuery(rowsOut, nil)
			} else {
				qt.finishExec(tracedRows, errOut)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, wantRows, false, false)
		return nil, ExecResult{}, err
	}
	var posBuf [8]record.Value
	pa, err := parseArgsInto(args, &posBuf)
	if err != nil {
		_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, wantRows, false, false)
		return nil, ExecResult{}, err
	}
	cachedEpoch, cacheHit, cp, cd, spec, raw, err := ps.ensureForCatalog(ctx, ps.eng.catMgr.Latest(), nil)
	if err != nil {
		_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, wantRows, false, false)
		return nil, ExecResult{}, err
	}
	if raw || (cp == nil && cd == nil) {
		return delegatePrepared(ctx, wantRows, ps.query, args, &delegated, ps.eng.Query, ps.eng.Exec)
	}

	if cp != nil {
		rtx, err := ps.eng.pager.BeginReadContext(ctx)
		if err != nil {
			_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, true, cacheHit, false)
			return nil, ExecResult{}, NormalizeError(err)
		}
		cat, err := ps.eng.catMgr.CatalogForReadTx(ctx, rtx)
		if err != nil {
			_ = rtx.Close()
			_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, true, cacheHit, false)
			return nil, ExecResult{}, NormalizeError(err)
		}
		if cat.Epoch() != cachedEpoch {
			_, cacheHit, cp, _, spec, raw, err = ps.ensureForCatalog(ctx, cat, rtx)
			if err != nil {
				_ = rtx.Close()
				_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, true, false, false)
				return nil, ExecResult{}, err
			}
			if raw || cp == nil {
				_ = rtx.Close()
				return delegatePrepared(ctx, wantRows, ps.query, args, &delegated, ps.eng.Query, ps.eng.Exec)
			}
		}
		ctx, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, true, cacheHit, false)
		rows, err := execPreparedPipeline(
			ctx, ps.eng, cp, spec, pa, rtx, cat, nil, rtx.Close, false, wantRows, &tracedRows,
		)
		return rows, ExecResult{}, err
	}

	if ps.eng.readOnly {
		_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, false, cacheHit, false)
		return nil, ExecResult{}, ErrReadOnly
	}
	var outRows *Rows
	var outRes ExecResult
	uerr := ps.eng.Update(ctx, func(wtx *WriteTx) error {
		if wtx.wcat.HasUncommittedDDL() {
			r, res, err := delegatePrepared(ctx, wantRows, ps.query, args, &delegated, wtx.Query, wtx.Exec)
			outRows = r
			outRes = res
			return err
		}
		curCat := wtx.wcat.Current()
		curDML, curSpec, curRaw := cd, spec, raw
		if curCat.Epoch() != cachedEpoch {
			var curHit bool
			var cerr error
			_, curHit, _, curDML, curSpec, curRaw, cerr = ps.ensureForCatalog(ctx, curCat, wtx.tx)
			if cerr != nil {
				cacheHit = false
				return cerr
			}
			cacheHit = curHit
		}
		if curRaw || curDML == nil {
			r, res, err := delegatePrepared(ctx, wantRows, ps.query, args, &delegated, wtx.Query, wtx.Exec)
			outRows = r
			outRes = res
			return err
		}
		ctx, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, false, cacheHit, false)
		r, res, xerr := ps.eng.executeCompiledDMLInTx(
			ctx, curDML, curSpec, pa, wtx, wtx.tx, wtx.wcat, wantRows, true, true,
		)
		if xerr != nil {
			return xerr
		}
		outRows = r
		outRes = res
		return nil
	})
	if !delegated && qt == nil {
		_, qt = ps.eng.beginQueryTrace(ctx, ps.query, stmtKind, false, cacheHit, false)
	}
	if uerr != nil {
		if outRows != nil {
			_ = outRows.Close()
		}
		return nil, ExecResult{}, uerr
	}
	return outRows, outRes, nil
}

// ExecReadTx executes a non-mutating prepared statement inside an active ReadTx.
func (ps *PreparedStmt) ExecReadTx(ctx context.Context, rtx *ReadTx, args ...any) (ExecResult, error) {
	rows, err := ps.execReadTx(ctx, rtx, false, args...)
	if rows != nil {
		derr := drainAndCloseRows(rows)
		if err == nil {
			err = derr
		}
	}
	return ExecResult{}, err
}

// QueryReadTx executes the prepared statement inside an active ReadTx and returns rows.
func (ps *PreparedStmt) QueryReadTx(ctx context.Context, rtx *ReadTx, args ...any) (*Rows, error) {
	rows, err := ps.execReadTx(ctx, rtx, true, args...)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return newEmptyRows(), nil
	}
	return rows, nil
}

func (ps *PreparedStmt) execReadTx(
	ctx context.Context,
	rtx *ReadTx,
	wantRows bool,
	args ...any,
) (rowsOut *Rows, errOut error) {
	ctx, err := ps.checkUsable(ctx)
	if err != nil {
		return nil, err
	}
	if rtx == nil || rtx.closed {
		return nil, ErrTxState
	}
	if rtx.engine == nil || rtx.engine != ps.eng {
		return nil, fmt.Errorf("%w: transaction belongs to a different engine", ErrInvalidArgument)
	}
	delegated := false
	stmtKind := preparedStmtKind(wantRows)
	qStart, qTrack := rtx.engine.startQueryLogTimer(ctx)
	var qt *queryTrace
	var tracedRows *Rows
	defer func() {
		if !delegated {
			rtx.engine.finishQueryMetric(ctx, qStart, qTrack, ps.query, errOut)
			if wantRows && errOut == nil && rowsOut != nil {
				qt.finishQuery(rowsOut, nil)
			} else {
				qt.finishExec(tracedRows, errOut)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		_, qt = rtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, true, false, true)
		return nil, err
	}
	pa, err := parseArgs(args)
	if err != nil {
		_, qt = rtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, true, false, true)
		return nil, err
	}
	_, cacheHit, cp, cd, spec, raw, err := ps.ensureForCatalog(ctx, rtx.cat, rtx.tx)
	if err != nil {
		_, qt = rtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, true, false, true)
		return nil, err
	}
	if cd != nil {
		_, qt = rtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, true, false, true)
		return nil, ErrReadOnly
	}
	if raw || cp == nil {
		rows, _, err := delegatePrepared(ctx, wantRows, ps.query, args, &delegated, rtx.Query, rtx.Exec)
		return rows, err
	}
	ctx, qt = rtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, true, cacheHit, true)
	rows, err := execPreparedPipeline(
		ctx, rtx.engine, cp, spec, pa, rtx.tx, rtx.cat, nil, nil, false, wantRows, &tracedRows,
	)
	if err != nil {
		return nil, err
	}
	if rows != nil {
		rtx.activeRows = append(rtx.activeRows, rows)
	}
	return rows, nil
}

// ExecWriteTx executes the prepared statement inside an active WriteTx.
func (ps *PreparedStmt) ExecWriteTx(ctx context.Context, wtx *WriteTx, args ...any) (ExecResult, error) {
	rows, res, err := ps.execWriteTx(ctx, wtx, false, args...)
	if rows != nil {
		derr := drainAndCloseRows(rows)
		if err == nil {
			err = derr
		}
	}
	return res, err
}

// QueryWriteTx executes the prepared statement inside an active WriteTx and returns rows.
func (ps *PreparedStmt) QueryWriteTx(ctx context.Context, wtx *WriteTx, args ...any) (*Rows, error) {
	rows, _, err := ps.execWriteTx(ctx, wtx, true, args...)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return newEmptyRows(), nil
	}
	return rows, nil
}

func (ps *PreparedStmt) execWriteTx(
	ctx context.Context,
	wtx *WriteTx,
	wantRows bool,
	args ...any,
) (rowsOut *Rows, resOut ExecResult, errOut error) {
	ctx, err := ps.checkUsable(ctx)
	if err != nil {
		return nil, ExecResult{}, err
	}
	if wtx == nil {
		return nil, ExecResult{}, ErrTxState
	}
	if err := wtx.checkActive(); err != nil {
		return nil, ExecResult{}, err
	}
	if wtx.engine == nil || wtx.engine != ps.eng {
		return nil, ExecResult{}, fmt.Errorf("%w: transaction belongs to a different engine", ErrInvalidArgument)
	}
	delegated := false
	stmtKind := preparedStmtKind(wantRows)
	qStart, qTrack := wtx.engine.startQueryLogTimer(ctx)
	var qt *queryTrace
	var tracedRows *Rows
	defer func() {
		if !delegated {
			wtx.engine.finishQueryMetric(ctx, qStart, qTrack, ps.query, errOut)
			if wantRows && errOut == nil && rowsOut != nil {
				qt.finishQuery(rowsOut, nil)
			} else {
				qt.finishExec(tracedRows, errOut)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		_, qt = wtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, false, false, true)
		return nil, ExecResult{}, err
	}
	if wtx.wcat.HasUncommittedDDL() {
		return delegatePrepared(ctx, wantRows, ps.query, args, &delegated, wtx.Query, wtx.Exec)
	}
	var posBuf [8]record.Value
	pa, err := parseArgsInto(args, &posBuf)
	if err != nil {
		_, qt = wtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, false, false, true)
		return nil, ExecResult{}, err
	}
	_, cacheHit, cp, cd, spec, raw, err := ps.ensureForCatalog(ctx, wtx.wcat.Current(), wtx.tx)
	if err != nil {
		_, qt = wtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, false, false, true)
		return nil, ExecResult{}, err
	}
	if raw || (cp == nil && cd == nil) {
		return delegatePrepared(ctx, wantRows, ps.query, args, &delegated, wtx.Query, wtx.Exec)
	}
	if cp != nil {
		ctx, qt = wtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, false, cacheHit, true)
		rows, err := execPreparedPipeline(
			ctx, wtx.engine, cp, spec, pa, wtx.tx, wtx.wcat.Current(), wtx.wcat, nil, wantRows, wantRows, &tracedRows,
		)
		if err != nil {
			return nil, ExecResult{}, err
		}
		if rows != nil && !wtx.managed {
			wtx.activeRows = append(wtx.activeRows, rows)
		}
		return rows, ExecResult{}, nil
	}
	ctx, qt = wtx.engine.beginQueryTrace(ctx, ps.query, stmtKind, false, cacheHit, true)
	rows, res, err := wtx.engine.executeCompiledDMLInTx(
		ctx, cd, spec, pa, wtx, wtx.tx, wtx.wcat, wantRows, true, false,
	)
	if err != nil {
		return nil, ExecResult{}, err
	}
	if rows != nil && !wtx.managed {
		wtx.activeRows = append(wtx.activeRows, rows)
	}
	return rows, res, nil
}
