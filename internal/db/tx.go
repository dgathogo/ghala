package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/trace"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
)

type txState uint8

const (
	txStateActive txState = iota
	txStateCommitted
	txStateRolledBack
)

var batchSavepointSeq atomic.Uint64

// BeginRead starts a non-blocking MVCC snapshot read transaction.
func (e *Engine) BeginRead(ctx context.Context) (*ReadTx, error) {
	if err := e.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var traceStart time.Time
	hasReadTrace := e.traceHooks != nil &&
		(e.traceHooks.OnReadTxStart != nil || e.traceHooks.OnReadTxDone != nil)
	if hasReadTrace {
		traceStart = e.now()
	}
	rtx, err := e.pager.BeginRead()
	if err != nil {
		return nil, NormalizeError(err)
	}
	cat, err := e.catMgr.CatalogForReadTx(ctx, rtx)
	if err != nil {
		_ = rtx.Close()
		return nil, NormalizeError(err)
	}
	snapLSN := rtx.SnapshotLSN()
	traceCtx := ctx
	if e.traceHooks != nil && e.traceHooks.OnReadTxStart != nil {
		if next := e.traceHooks.OnReadTxStart(ctx, ReadTxStartInfo{SnapshotLSN: snapLSN}); next != nil {
			traceCtx = next
		}
	}
	return &ReadTx{
		engine:     e,
		tx:         rtx,
		cat:        cat,
		snapLSN:    snapLSN,
		traceStart: traceStart,
		traceCtx:   traceCtx,
	}, nil
}

// View runs fn inside a managed read-only snapshot transaction.
func (e *Engine) View(ctx context.Context, fn func(*ReadTx) error) error {
	if err := e.checkOpen(); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("%w: nil View callback", ErrInvalidArgument)
	}
	rtx, err := e.BeginRead(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = rtx.Close() }()
	return fn(rtx)
}

// BeginWrite starts an explicit serialized read-write transaction.
func (e *Engine) BeginWrite(ctx context.Context) (*WriteTx, error) {
	if err := e.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.readOnly {
		return nil, ErrReadOnly
	}

	var (
		traceStart   time.Time
		traceCtx     = ctx
		hasWriteHook = e.traceHooks != nil &&
			(e.traceHooks.OnWriteTxStart != nil || e.traceHooks.OnWriteTxDone != nil)
	)
	if hasWriteHook {
		traceStart = e.now()
		if e.traceHooks.OnWriteTxStart != nil {
			if next := e.traceHooks.OnWriteTxStart(ctx, WriteTxStartInfo{Mode: "explicit"}); next != nil {
				traceCtx = next
			}
		}
	}
	emitBeginFail := func(err error) {
		if e.traceHooks != nil && e.traceHooks.OnWriteTxDone != nil {
			e.traceHooks.OnWriteTxDone(traceCtx, WriteTxDoneInfo{
				Mode:             "explicit",
				LockWaitDuration: e.now().Sub(traceStart),
				Err:              err,
			})
		}
	}

	acqCtx := ctx
	if !e.noBusyTimeout && e.busyTimeout > 0 {
		var cancel context.CancelFunc
		acqCtx, cancel = context.WithTimeout(ctx, e.busyTimeout)
		defer cancel()
	}
	if err := e.enterWrite(ctx, acqCtx); err != nil {
		emitBeginFail(err)
		return nil, err
	}

	var (
		ptx *pager.WriteTx
		err error
	)
	if e.noBusyTimeout {
		ptx, err = e.pager.TryBeginWrite(ctx)
	} else {
		ptx, err = e.pager.BeginWrite(acqCtx)
	}
	if err != nil {
		e.leaveWrite()
		if errors.Is(err, pager.ErrBusy) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
			e.telemetry.RecordGateBusy()
			werr := e.wrapWriteLockErr(err)
			emitBeginFail(werr)
			return nil, werr
		}
		normErr := NormalizeError(err)
		emitBeginFail(normErr)
		return nil, normErr
	}

	wcat, err := e.catMgr.BeginWrite(ctx, ptx)
	if err != nil {
		_ = ptx.Rollback()
		e.leaveWrite()
		normErr := NormalizeError(err)
		emitBeginFail(normErr)
		return nil, normErr
	}

	e.telemetry.IncActiveTx()
	workStart := e.now()
	var lockWait time.Duration
	if hasWriteHook {
		lockWait = workStart.Sub(traceStart)
	}

	return &WriteTx{
		engine:        e,
		tx:            ptx,
		wcat:          wcat,
		baseEpoch:     wcat.Current().Epoch(),
		startTime:     workStart,
		writeHeld:     true,
		traceCtx:      traceCtx,
		traceLockWait: lockWait,
	}, nil
}

// Update runs fn inside a group-commit-eligible write transaction.
func (e *Engine) Update(ctx context.Context, fn func(*WriteTx) error) error {
	if err := e.checkOpen(); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("%w: nil Update callback", ErrInvalidArgument)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.readOnly {
		return ErrReadOnly
	}

	var (
		traceStart   time.Time
		traceCtx     = ctx
		hasWriteHook = e.traceHooks != nil &&
			(e.traceHooks.OnWriteTxStart != nil || e.traceHooks.OnWriteTxDone != nil)
		lockWaitSet bool
		workStart   time.Time
		lockWaitDur time.Duration
		spRollbacks atomic.Int64
	)
	if hasWriteHook {
		traceStart = e.now()
		if e.traceHooks.OnWriteTxStart != nil {
			if next := e.traceHooks.OnWriteTxStart(ctx, WriteTxStartInfo{Mode: "update"}); next != nil {
				traceCtx = next
			}
		}
	}

	acqCtx := ctx
	if !e.noBusyTimeout && e.busyTimeout > 0 {
		var cancel context.CancelFunc
		acqCtx, cancel = context.WithTimeout(ctx, e.busyTimeout)
		defer cancel()
	}
	if err := e.enterWrite(ctx, acqCtx); err != nil {
		if e.traceHooks != nil && e.traceHooks.OnWriteTxDone != nil {
			e.traceHooks.OnWriteTxDone(traceCtx, WriteTxDoneInfo{
				Mode:             "update",
				LockWaitDuration: e.now().Sub(traceStart),
				Err:              err,
			})
		}
		return err
	}
	defer e.leaveWrite()

	err := e.pager.UpdateWithLockWait(ctx, acqCtx, e.noBusyTimeout, func(rw pager.PageReadWriter) error {
		if hasWriteHook && !lockWaitSet {
			lockWaitSet = true
			workStart = e.now()
			lockWaitDur = workStart.Sub(traceStart)
		}
		batch, berr := e.acquireBatchForWriter(ctx, rw)
		if berr != nil {
			return berr
		}
		if batch.lastSP != "" {
			_ = batch.wcat.ReleaseSavepoint(batch.lastSP)
			batch.lastSP = ""
		}
		spName := "__ghala_batch_" + strconv.FormatUint(batchSavepointSeq.Add(1), 10)
		if err := batch.wcat.Savepoint(spName); err != nil {
			return err
		}
		batch.lastSP = spName

		settled := false
		spRolledBack := false
		rw.OnSavepointRollback(func() {
			if !spRolledBack {
				spRolledBack = true
				e.telemetry.RecordSavepointRollback()
				spRollbacks.Add(1)
			}
			if settled {
				return
			}
			settled = true
			if batch.lastSP == spName {
				batch.lastSP = ""
			}
			clean := batch.wcat.RollbackTo(spName)
			rel := batch.wcat.ReleaseSavepoint(spName)
			if clean != nil || rel != nil {
				e.invalidateBatch(batch)
			}
		})

		wtx := &WriteTx{
			engine:    e,
			tx:        rw,
			wcat:      batch.wcat,
			baseEpoch: batch.baseEpoch,
			startTime: batch.startTime,
			managed:   true,
		}
		cbErr := fn(wtx)
		wtx.closeManaged()

		if cbErr != nil {
			settled = true
			if !spRolledBack {
				spRolledBack = true
				e.telemetry.RecordSavepointRollback()
				spRollbacks.Add(1)
			}
			if batch.lastSP == spName {
				batch.lastSP = ""
			}
			clean := batch.wcat.RollbackTo(spName)
			rel := batch.wcat.ReleaseSavepoint(spName)
			if clean != nil || rel != nil {
				e.invalidateBatch(batch)
			}
			return cbErr
		}
		rw.OnCommit(func() {
			e.onBatchCommitted(batch)
		})
		return nil
	})
	var finalErr error
	if err != nil {
		if errors.Is(err, pager.ErrBusy) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
			e.telemetry.RecordGateBusy()
			finalErr = e.wrapWriteLockErr(err)
		} else {
			finalErr = NormalizeError(err)
		}
	} else {
		e.telemetry.RecordUpdateCallCommitted()
	}
	if e.traceHooks != nil && e.traceHooks.OnWriteTxDone != nil {
		var workDur time.Duration
		now := e.now()
		if !lockWaitSet {
			lockWaitDur = now.Sub(traceStart)
		} else {
			workDur = now.Sub(workStart)
		}
		e.traceHooks.OnWriteTxDone(traceCtx, WriteTxDoneInfo{
			Mode:               "update",
			LockWaitDuration:   lockWaitDur,
			WorkDuration:       workDur,
			SavepointRollbacks: spRollbacks.Load(),
			Err:                finalErr,
		})
	}
	return finalErr
}

func (e *Engine) wrapWriteLockErr(cause error) error {
	if e.logger != nil && e.logger.Enabled(context.Background(), slog.LevelWarn) {
		e.logger.Warn("write lock contention",
			slog.Bool("no_busy_timeout", e.noBusyTimeout),
			slog.Duration("busy_timeout", e.busyTimeout),
			slog.String("error", redactedErrorCategory(cause)),
		)
	}
	if e.noBusyTimeout {
		return fmt.Errorf("%w: write lock unavailable (busy timeout disabled): %w", ErrLocked, cause)
	}
	return fmt.Errorf("%w: write busy timeout (%s) exceeded: %w", ErrLocked, e.busyTimeout, cause)
}

func (e *Engine) acquireBatchForWriter(ctx context.Context, rw pager.PageReadWriter) (*activeBatch, error) {
	var txID uint64
	if pwt, ok := rw.(*pager.WriteTx); ok {
		txID = pwt.TxID()
	}
	e.batchMu.Lock()
	defer e.batchMu.Unlock()

	if e.activeBatch != nil && txID != 0 && e.activeBatch.txID == txID {
		cur := e.activeBatch.wcat.Current()
		sb := rw.Superblock()
		if cur != nil && cur.Epoch() == sb.SchemaEpoch && cur.SchemaRootPageID() == sb.SchemaRootPageID {
			return e.activeBatch, nil
		}
	}

	wcat, err := e.catMgr.BeginWrite(ctx, rw)
	if err != nil {
		return nil, err
	}
	b := &activeBatch{
		txID:      txID,
		wcat:      wcat,
		baseEpoch: wcat.Current().Epoch(),
		startTime: e.now(),
	}
	if txID != 0 {
		e.activeBatch = b
	}
	e.telemetry.IncActiveTx()
	rw.OnTxRollback(func() {
		e.onBatchAborted(b)
	})
	return b, nil
}

func (e *Engine) invalidateBatch(batch *activeBatch) {
	e.batchMu.Lock()
	if e.activeBatch == batch {
		e.activeBatch = nil
	}
	e.batchMu.Unlock()
}

func (e *Engine) onBatchCommitted(batch *activeBatch) {
	if !batch.settled.CompareAndSwap(false, true) {
		return
	}
	curCat := batch.wcat.Current()
	schemaChanged := curCat.Epoch() != batch.baseEpoch
	batch.wcat.PublishCommitted()
	if schemaChanged {
		e.ftsCache.InvalidateBeforeEpoch(curCat.Epoch())
	}
	e.invalidateBatch(batch)
	if e.traceHooks != nil && e.traceHooks.OnCommit != nil {
		e.lastCommitSchemaChanged.Store(schemaChanged)
	}
	e.telemetry.DecActiveTx()
	e.telemetry.RecordTxCommitted()
	e.telemetry.RecordGroupCommitBatch()
	if e.commitHook != nil {
		e.commitHook(CommitInfo{
			SchemaChanged: schemaChanged,
			Duration:      e.now().Sub(batch.startTime),
		})
	}
}

func (e *Engine) onBatchAborted(batch *activeBatch) {
	if !batch.settled.CompareAndSwap(false, true) {
		return
	}
	e.invalidateBatch(batch)
	e.telemetry.DecActiveTx()
	e.telemetry.RecordTxAborted()
}

// Query executes a row-producing query (pipeline, EXPLAIN, or DML | returning) autocommitted.
func (e *Engine) Query(ctx context.Context, query string, args ...any) (rowsOut *Rows, errOut error) {
	if err := e.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qStart, qTrack := e.startQueryLogTimer(ctx)
	ctx, qt := e.beginQueryTrace(ctx, query, true, false, false)
	defer func() {
		e.finishQueryMetric(ctx, qStart, qTrack, query, errOut)
		qt.finishQuery(rowsOut, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pa, err := parseArgs(args)
	if err != nil {
		return nil, err
	}

	if rows, _, hit, err := e.tryExecuteCached(ctx, query, pa, true); hit || err != nil {
		qt.setCacheHit(hit)
		if err == nil && rows == nil {
			rows = newEmptyRows()
		}
		return rows, err
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return nil, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("%w: empty query", ErrInvalidArgument)
	}

	rows, _, err := e.runStatelessScript(ctx, query, parsed, pa, true)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return newEmptyRows(), nil
	}
	return rows, nil
}

// Exec executes one or more statements autocommitted and returns mutation counts.
func (e *Engine) Exec(ctx context.Context, query string, args ...any) (resOut ExecResult, errOut error) {
	if err := e.checkOpen(); err != nil {
		return ExecResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qStart, qTrack := e.startQueryLogTimer(ctx)
	ctx, qt := e.beginQueryTrace(ctx, query, false, false, false)
	var tracedRows *Rows
	defer func() {
		e.finishQueryMetric(ctx, qStart, qTrack, query, errOut)
		qt.finishExec(tracedRows, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	pa, err := parseArgs(args)
	if err != nil {
		return ExecResult{}, err
	}

	if rows, res, hit, err := e.tryExecuteCached(ctx, query, pa, false); hit || err != nil {
		qt.setCacheHit(hit)
		if rows != nil {
			derr := drainAndCloseRows(rows)
			tracedRows = rows
			if err == nil {
				err = derr
			}
		}
		return res, err
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return ExecResult{}, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return ExecResult{}, nil
	}

	rows, res, err := e.runStatelessScript(ctx, query, parsed, pa, false)
	if rows != nil {
		_ = rows.Close()
		tracedRows = rows
	}
	return res, err
}

func (e *Engine) tryExecuteCached(
	ctx context.Context,
	query string,
	pa parsedArgs,
	wantRows bool,
) (*Rows, ExecResult, bool, error) {
	if e.planCacheSize <= 0 {
		return nil, ExecResult{}, false, nil
	}
	latest := e.catMgr.Latest()
	if latest == nil {
		return nil, ExecResult{}, false, nil
	}
	cp, cd, spec, ok := e.planCache.getEntry(latest.Epoch(), query)
	if !ok {
		return nil, ExecResult{}, false, nil
	}

	if cp != nil {
		rtx, err := e.pager.BeginRead()
		if err != nil {
			return nil, ExecResult{}, true, NormalizeError(err)
		}
		cat, err := e.catMgr.CatalogForReadTx(ctx, rtx)
		if err != nil {
			_ = rtx.Close()
			return nil, ExecResult{}, true, NormalizeError(err)
		}
		if cat.Epoch() != latest.Epoch() {
			cp, spec, ok = e.planCache.get(cat.Epoch(), query)
			if !ok {
				_ = rtx.Close()
				return nil, ExecResult{}, false, nil
			}
		}
		rows, err := e.executeCompiledPipeline(ctx, cp, spec, pa, rtx, cat, nil, rtx.Close, false)
		if err != nil {
			return nil, ExecResult{}, true, err
		}
		return rows, ExecResult{}, true, nil
	}

	if cd != nil {
		if e.readOnly {
			return nil, ExecResult{}, true, ErrReadOnly
		}
		var (
			outRows *Rows
			outRes  ExecResult
		)
		uerr := e.Update(ctx, func(wtx *WriteTx) error {
			curCat := wtx.wcat.Current()
			curDML := cd
			curSpec := spec
			if wtx.wcat.HasUncommittedDDL() || curCat.Epoch() != latest.Epoch() {
				var (
					nextDML  *stmt.CompiledDML
					nextSpec stmtParamSpec
					hit      bool
				)
				if !wtx.wcat.HasUncommittedDDL() {
					_, nextDML, nextSpec, hit = e.planCache.getEntry(curCat.Epoch(), query)
				}
				if hit && nextDML != nil {
					curDML = nextDML
					curSpec = nextSpec
				} else {
					parsed, perr := prql.ParseStatements(query)
					if perr != nil {
						return NormalizeQueryError(perr, query)
					}
					if len(parsed) != 1 {
						return fmt.Errorf("%w: cached DML query shape changed", ErrInvalidArgument)
					}
					lowered, lerr := prql.NewCompiler().Lower(parsed[0], curCat)
					if lerr != nil {
						return NormalizeQueryError(lerr, query)
					}
					r, res, xerr := e.execLoweredInWriteTx(
						ctx, query, lowered, pa, wtx.tx, wtx.wcat, wantRows, true, false, false, nil,
					)
					if xerr != nil {
						return xerr
					}
					outRows = r
					outRes = res
					return nil
				}
			}
			r, res, xerr := e.executeCompiledDMLInTx(
				ctx, curDML, curSpec, pa, wtx.tx, wtx.wcat, wantRows, true,
			)
			if xerr != nil {
				return xerr
			}
			outRows = r
			outRes = res
			return nil
		})
		if uerr != nil {
			if outRows != nil {
				_ = outRows.Close()
			}
			return nil, ExecResult{}, true, uerr
		}
		return outRows, outRes, true, nil
	}

	return nil, ExecResult{}, false, nil
}

func (e *Engine) runStatelessScript(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	pa parsedArgs,
	wantRows bool,
) (*Rows, ExecResult, error) {
	compiler := prql.NewCompiler()
	latest := e.catMgr.Latest()
	hasLets := false

	idx := 0
	for idx < len(parsed) {
		lowered, err := compiler.Lower(parsed[idx], latest)
		if err != nil {
			return nil, ExecResult{}, NormalizeQueryError(err, query)
		}
		if _, isLet := lowered.(*prql.LetStmt); isLet {
			hasLets = true
			idx++
			continue
		}
		if idx == len(parsed)-1 {
			switch s := lowered.(type) {
			case *prql.PipelineStmt:
				rtx, err := e.pager.BeginRead()
				if err != nil {
					return nil, ExecResult{}, NormalizeError(err)
				}
				cat, err := e.catMgr.CatalogForReadTx(ctx, rtx)
				if err != nil {
					_ = rtx.Close()
					return nil, ExecResult{}, NormalizeError(err)
				}
				if cat.Epoch() != latest.Epoch() {
					reCompiler := prql.NewCompiler()
					for j := range idx + 1 {
						lowered, err = reCompiler.Lower(parsed[j], cat)
						if err != nil {
							_ = rtx.Close()
							return nil, ExecResult{}, NormalizeQueryError(err, query)
						}
					}
					s = lowered.(*prql.PipelineStmt)
				}
				allowCache := !hasLets && !s.Pipeline.Explain
				rows, err := e.executePipelineStmt(
					ctx, query, s.Pipeline, pa, rtx, cat, nil, rtx.Close, false, allowCache,
				)
				if err != nil {
					return nil, ExecResult{}, err
				}
				if !wantRows {
					return nil, ExecResult{}, drainAndCloseRows(rows)
				}
				return rows, ExecResult{}, nil

			case *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
				if e.readOnly {
					return nil, ExecResult{}, ErrReadOnly
				}
				if !hasLets && idx == 0 {
					cdml, cerr := stmt.CompileDML(latest, lowered)
					if cerr != nil {
						return nil, ExecResult{}, NormalizeError(cerr)
					}
					spec := collectStmtParams(lowered)
					var (
						outRows *Rows
						outRes  ExecResult
					)
					uerr := e.Update(ctx, func(wtx *WriteTx) error {
						curCat := wtx.wcat.Current()
						if !wtx.wcat.HasUncommittedDDL() &&
							curCat.Epoch() == latest.Epoch() &&
							curCat.SchemaRootPageID() == latest.SchemaRootPageID() {
							if e.planCacheSize > 0 {
								e.planCache.putDML(curCat.Epoch(), query, cdml, spec)
							}
							r, res, xerr := e.executeCompiledDMLInTx(
								ctx, cdml, spec, pa, wtx.tx, wtx.wcat, wantRows, true,
							)
							if xerr != nil {
								return xerr
							}
							outRows = r
							outRes = res
							return nil
						}
						reLowered, lerr := prql.NewCompiler().Lower(parsed[idx], curCat)
						if lerr != nil {
							return NormalizeQueryError(lerr, query)
						}
						r, res, xerr := e.execLoweredInWriteTx(
							ctx, query, reLowered, pa, wtx.tx, wtx.wcat, wantRows, true, false, false, nil,
						)
						if xerr != nil {
							return xerr
						}
						outRows = r
						outRes = res
						return nil
					})
					if uerr != nil {
						if outRows != nil {
							_ = outRows.Close()
						}
						return nil, ExecResult{}, uerr
					}
					return outRows, outRes, nil
				}

			case *prql.BeginStmt, *prql.ReleaseStmt:
				return nil, ExecResult{}, ErrTxState
			case *prql.VacuumStmt:
				if e.readOnly {
					return nil, ExecResult{}, ErrReadOnly
				}
				if err := validateNoVacuumArgs(pa, false); err != nil {
					return nil, ExecResult{}, err
				}
				if err := e.Vacuum(ctx); err != nil {
					return nil, ExecResult{}, err
				}
				return nil, ExecResult{}, nil
			case *prql.AdminStmt:
				return e.runStatelessAdmin(ctx, query, s, pa)
			}
		}
		break
	}

	if idx == len(parsed) {
		if wantRows {
			return nil, ExecResult{}, fmt.Errorf("%w: query contains no executable statement", ErrInvalidArgument)
		}
		return nil, ExecResult{}, nil
	}

	// Execute remaining script via segments: contiguous DML/DDL/Pipeline segments
	// run atomically inside Engine.Update, while read-only segments run in ReadTx and
	// admin/vacuum statements run outside Update.
	var lastRows *Rows
	var totalRes ExecResult
	usedNamed := make(map[string]bool)

	if handled, rRows, _, rHasLets, rErr := e.tryRunReadOnlyScript(
		ctx, query, parsed[idx:], compiler, hasLets, pa, wantRows, len(parsed) > 1, usedNamed,
	); handled {
		_ = rHasLets
		if rErr != nil {
			return nil, ExecResult{}, rErr
		}
		if len(parsed) > 1 && pa.isNamed {
			if err := validateNamedArgsUsed(pa, usedNamed); err != nil {
				if rRows != nil {
					_ = rRows.Close()
				}
				return nil, ExecResult{}, err
			}
		}
		return rRows, ExecResult{}, nil
	}

	for idx < len(parsed) {
		if err := ctx.Err(); err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, err
		}

		// Try lowering against latest to inspect if this is an admin/tx/vacuum statement.
		probe, err := compiler.Lower(parsed[idx], e.catMgr.Latest())
		if err == nil {
			switch s := probe.(type) {
			case *prql.LetStmt:
				idx++
				continue
			case *prql.BeginStmt, *prql.ReleaseStmt:
				return nil, ExecResult{}, ErrTxState
			case *prql.VacuumStmt:
				if lastRows != nil {
					_ = lastRows.Close()
					lastRows = nil
				}
				if err := validateNoVacuumArgs(pa, len(parsed) > 1); err != nil {
					return nil, ExecResult{}, err
				}
				if err := e.Vacuum(ctx); err != nil {
					return nil, ExecResult{}, err
				}
				idx++
				continue
			case *prql.AdminStmt:
				spec := collectStmtParams(s)
				if len(parsed) > 1 && pa.isNamed {
					markUsedNamed(spec, usedNamed)
				}
				if _, _, aerr := e.runStatelessAdmin(
					ctx,
					query,
					s,
					filterNamedArgs(spec, pa, len(parsed) > 1),
				); aerr != nil {
					return nil, ExecResult{}, aerr
				}
				idx++
				continue
			}
		}

		// Collect contiguous mutating/query segment up to next admin/tx/vacuum statement.
		segStart := idx
		segEnd := len(parsed)
		if e.readOnly {
			return nil, ExecResult{}, ErrReadOnly
		}
		var segRows *Rows
		var segRes ExecResult
		uerr := e.Update(ctx, func(wtx *WriteTx) error {
			segCompiler := prql.NewCompiler()
			// Replay prior lets into segCompiler so later segments see them.
			for j := range segStart {
				if _, lerr := segCompiler.Lower(parsed[j], wtx.wcat.Current()); lerr != nil {
					// If an earlier DDL statement isn't re-applicable as let, ignore non-let statements here.
					continue
				}
			}
			var prevRows *Rows
			for k := segStart; k < len(parsed); k++ {
				lowered, lerr := segCompiler.Lower(parsed[k], wtx.wcat.Current())
				if lerr != nil {
					if prevRows != nil {
						_ = prevRows.Close()
					}
					return NormalizeQueryError(lerr, query)
				}
				switch s := lowered.(type) {
				case *prql.LetStmt:
					continue
				case *prql.BeginStmt, *prql.ReleaseStmt:
					if prevRows != nil {
						_ = prevRows.Close()
					}
					return ErrTxState
				case *prql.VacuumStmt:
					segEnd = k
					segRows = prevRows
					return nil
				case *prql.AdminStmt:
					switch s.Kind {
					case "commit", "rollback", "savepoint", "rollback_to":
						if prevRows != nil {
							_ = prevRows.Close()
						}
						return ErrTxState
					case "checkpoint", "backup":
						segEnd = k
						segRows = prevRows
						return nil
					}
				}
				if prevRows != nil {
					_ = prevRows.Close()
					prevRows = nil
				}
				isLast := k == len(parsed)-1
				r, res, xerr := e.execLoweredInWriteTx(
					ctx, query, lowered, pa, wtx.tx, wtx.wcat,
					wantRows && isLast, true, len(parsed) > 1, false, usedNamed,
				)
				if xerr != nil {
					return xerr
				}
				segRes.RowsAffected += res.RowsAffected
				if res.LastInsertID != 0 {
					segRes.LastInsertID = res.LastInsertID
				}
				prevRows = r
			}
			segRows = prevRows
			return nil
		})
		if uerr != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, uerr
		}
		if lastRows != nil {
			_ = lastRows.Close()
		}
		lastRows = segRows
		totalRes.RowsAffected += segRes.RowsAffected
		if segRes.LastInsertID != 0 {
			totalRes.LastInsertID = segRes.LastInsertID
		}
		idx = segEnd
	}

	if len(parsed) > 1 && pa.isNamed {
		if err := validateNamedArgsUsed(pa, usedNamed); err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, err
		}
	}
	return lastRows, totalRes, nil
}

func probeReadOnlyScript(
	stmts []prql.ParsedStatement,
	baseCompiler *prql.Compiler,
	latest *catalog.Catalog,
) (int, bool) {
	probe := baseCompiler.Clone()
	lastPipeIdx := -1
	for i, ps := range stmts {
		lowered, err := probe.Lower(ps, latest)
		if err != nil {
			return -1, false
		}
		switch lowered.(type) {
		case *prql.LetStmt:
		case *prql.PipelineStmt:
			lastPipeIdx = i
		default:
			return -1, false
		}
	}
	return lastPipeIdx, lastPipeIdx >= 0
}

func (e *Engine) tryRunReadOnlyScript(
	ctx context.Context,
	query string,
	stmts []prql.ParsedStatement,
	baseCompiler *prql.Compiler,
	baseHasLets bool,
	pa parsedArgs,
	wantRows bool,
	allowUnusedNamed bool,
	usedNamed map[string]bool,
) (bool, *Rows, *prql.Compiler, bool, error) {
	if len(stmts) == 0 {
		return false, nil, baseCompiler, baseHasLets, nil
	}
	lastPipeIdx, ok := probeReadOnlyScript(stmts, baseCompiler, e.catMgr.Latest())
	if !ok {
		return false, nil, baseCompiler, baseHasLets, nil
	}

	rtx, err := e.pager.BeginRead()
	if err != nil {
		return true, nil, baseCompiler, baseHasLets, NormalizeError(err)
	}
	cat, err := e.catMgr.CatalogForReadTx(ctx, rtx)
	if err != nil {
		_ = rtx.Close()
		return true, nil, baseCompiler, baseHasLets, NormalizeError(err)
	}

	runCompiler := baseCompiler.Clone()
	hasLets := baseHasLets
	var outRows *Rows
	for i, ps := range stmts {
		lowered, lerr := runCompiler.Lower(ps, cat)
		if lerr != nil {
			if outRows != nil {
				_ = outRows.Close()
			} else {
				_ = rtx.Close()
			}
			return true, nil, baseCompiler, baseHasLets, NormalizeQueryError(lerr, query)
		}
		switch s := lowered.(type) {
		case *prql.LetStmt:
			hasLets = true
		case *prql.PipelineStmt:
			spec := collectStmtParams(s)
			if allowUnusedNamed && pa.isNamed {
				markUsedNamed(spec, usedNamed)
			}
			isLastPipe := i == lastPipeIdx
			var onClose func() error
			if isLastPipe {
				onClose = rtx.Close
			}
			allowCache := len(stmts) == 1 && !hasLets && !s.Pipeline.Explain
			r, rerr := e.executePipelineStmt(
				ctx, query, s.Pipeline, filterNamedArgs(spec, pa, allowUnusedNamed),
				rtx, cat, nil, onClose, false, allowCache,
			)
			if rerr != nil {
				if outRows != nil {
					_ = outRows.Close()
				}
				if !isLastPipe {
					_ = rtx.Close()
				}
				return true, nil, baseCompiler, baseHasLets, rerr
			}
			if !wantRows || !isLastPipe {
				if derr := drainAndCloseRows(r); derr != nil {
					if !isLastPipe {
						_ = rtx.Close()
					}
					return true, nil, baseCompiler, baseHasLets, derr
				}
				continue
			}
			outRows = r
		}
	}
	return true, outRows, runCompiler, hasLets, nil
}

func (e *Engine) runStatelessAdmin(
	ctx context.Context,
	_ string,
	s *prql.AdminStmt,
	pa parsedArgs,
) (*Rows, ExecResult, error) {
	switch s.Kind {
	case "checkpoint":
		if e.readOnly {
			return nil, ExecResult{}, ErrReadOnly
		}
		if _, err := bindStmtParams(stmtParamSpec{}, pa, false); err != nil {
			return nil, ExecResult{}, err
		}
		if _, err := e.Checkpoint(ctx, pager.CheckpointPassive); err != nil {
			return nil, ExecResult{}, err
		}
		return nil, ExecResult{}, nil
	case "backup":
		dstPath := s.Name
		if s.ParamIndex > 0 {
			spec := collectStmtParams(s)
			params, err := bindStmtParams(spec, pa, false)
			if err != nil {
				return nil, ExecResult{}, err
			}
			val := params[s.ParamIndex-1]
			if val.IsNull() || val.Type() != record.TypeText {
				return nil, ExecResult{}, fmt.Errorf(
					"%w: backup destination parameter must be text",
					ErrInvalidArgument,
				)
			}
			dstPath = val.Text()
		} else if _, err := bindStmtParams(stmtParamSpec{}, pa, false); err != nil {
			return nil, ExecResult{}, err
		}
		if err := e.Backup(ctx, dstPath); err != nil {
			return nil, ExecResult{}, err
		}
		return nil, ExecResult{}, nil
	default:
		return nil, ExecResult{}, ErrTxState
	}
}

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
	p *prql.Pipeline,
	pa parsedArgs,
	txReader pager.PageReader,
	cat *catalog.Catalog,
	wcat *catalog.WriteCatalog,
	onClose func() error,
	materialize bool,
	allowCache bool,
) (*Rows, error) {
	spec := collectStmtParams(&prql.PipelineStmt{Pipeline: p})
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
			_, pagesRead, cerr = materializeAndCloseOperatorWithStats(ctx, op, collectTrace)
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
		rows := newExplainRows(planText)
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
		matRows, pagesRead, merr := materializeAndCloseOperatorWithStats(ctx, op, collectTrace)
		if onClose != nil {
			if cerr := onClose(); cerr != nil && merr == nil {
				merr = cerr
			}
		}
		if merr != nil {
			return nil, NormalizeError(merr)
		}
		rows := newMaterializedRows(colNames, colTypes, prqlCols, matRows)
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
	lowered prql.Statement,
	pa parsedArgs,
	rw pager.PageReadWriter,
	wcat *catalog.WriteCatalog,
	needRows bool,
	materialize bool,
	allowUnusedNamed bool,
	allowCache bool,
	usedNamed map[string]bool,
) (*Rows, ExecResult, error) {
	switch s := lowered.(type) {
	case *prql.PipelineStmt:
		spec := collectStmtParams(s)
		stmtPA := pa
		if allowUnusedNamed && pa.isNamed {
			markUsedNamed(spec, usedNamed)
		}
		rows, err := e.executePipelineStmt(
			ctx, query, s.Pipeline, filterNamedArgs(spec, stmtPA, allowUnusedNamed),
			rw, wcat.Current(), wcat, nil, materialize || !needRows, false,
		)
		if err != nil {
			return nil, ExecResult{}, err
		}
		if !needRows {
			return nil, ExecResult{}, drainAndCloseRows(rows)
		}
		return rows, ExecResult{}, nil

	case *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
		spec := collectStmtParams(s)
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
						ctx, cdml, spec, pa, rw, wcat, needRows, materialize,
					)
				}
			}
		}
		params, err := bindStmtParams(spec, pa, allowUnusedNamed)
		if err != nil {
			return nil, ExecResult{}, err
		}
		sctx := e.newStmtContext(rw, wcat, params)
		op, res, err := stmt.ExecuteDML(ctx, sctx, s)
		if err != nil {
			return nil, ExecResult{}, NormalizeError(err)
		}
		return e.wrapDMLResult(ctx, sctx, op, res, s, needRows, materialize)

	case *prql.CreateTypeStmt, *prql.CreateEnumStmt, *prql.CreateTableStmt,
		*prql.ImportTableStmt, *prql.CreateViewStmt, *prql.DropViewStmt,
		*prql.CreateIndexStmt, *prql.DropStmt, *prql.AlterTableStmt:
		if _, err := bindStmtParams(stmtParamSpec{}, pa, allowUnusedNamed); err != nil {
			return nil, ExecResult{}, err
		}
		sctx := e.newStmtContext(rw, wcat, nil)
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
	rw pager.PageReadWriter,
	wcat *catalog.WriteCatalog,
	needRows bool,
	materialize bool,
) (*Rows, ExecResult, error) {
	params, err := bindStmtParams(spec, pa, false)
	if err != nil {
		return nil, ExecResult{}, err
	}
	sctx := e.newStmtContext(rw, wcat, params)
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
	s prql.Statement,
	needRows bool,
	materialize bool,
) (*Rows, ExecResult, error) {
	outRes := ExecResult{RowsAffected: res.RowsAffected, LastInsertID: res.LastInsertID}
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
		matRows, pagesRead, merr := materializeAndCloseOperatorWithStats(ctx, op, collectTrace)
		if merr != nil {
			return nil, ExecResult{}, NormalizeError(merr)
		}
		rows := newMaterializedRows(colNames, colTypes, prqlCols, matRows)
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
		var mem *exec.MemoryAccount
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

func returningAssignments(s prql.Statement) []prql.Assignment {
	switch v := s.(type) {
	case *prql.InsertStmt:
		return v.Returning
	case *prql.UpdateStmt:
		return v.Returning
	case *prql.DeleteStmt:
		return v.Returning
	default:
		return nil
	}
}

func columnNamesFromPRQL(cols []prql.Column, count int) []string {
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

func columnNamesFromAssignments(assigns []prql.Assignment, count int) ([]string, []prql.Column) {
	n := max(len(assigns), count)
	names := make([]string, n)
	cols := make([]prql.Column, n)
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
		cols[i] = prql.Column{Name: name, Segments: segs}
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

// ReadTx is a non-blocking MVCC read-only database transaction.
type ReadTx struct {
	engine     *Engine
	tx         *pager.ReadTx
	cat        *catalog.Catalog
	closed     bool
	activeRows []*Rows
	snapLSN    uint64
	traceStart time.Time
	traceCtx   context.Context
}

// Catalog returns the catalog snapshot visible to this ReadTx.
func (tx *ReadTx) Catalog() *catalog.Catalog {
	if tx == nil {
		return nil
	}
	return tx.cat
}

// Verify verifies the database as of this ReadTx snapshot.
func (tx *ReadTx) Verify(ctx context.Context, opts VerifyOptions) (VerifyReport, error) {
	if tx == nil || tx.closed {
		return VerifyReport{}, ErrTxState
	}
	if opts.MaxValueBytes == 0 {
		opts.MaxValueBytes = tx.engine.maxValueBytes
	}
	if opts.TextIndexVerifier == nil {
		opts.TextIndexVerifier = tx.engine.textIndexVerifier
	}
	opts.Tx = tx.tx
	return VerifyDatabase(ctx, tx.engine.pager, tx.cat, opts)
}

// Query executes a read query against this transaction's MVCC snapshot.
func (tx *ReadTx) Query(ctx context.Context, query string, args ...any) (rowsOut *Rows, errOut error) {
	if tx == nil || tx.closed {
		return nil, ErrTxState
	}
	if err := tx.engine.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qStart, qTrack := tx.engine.startQueryLogTimer(ctx)
	ctx, qt := tx.engine.beginQueryTrace(ctx, query, true, false, true)
	defer func() {
		tx.engine.finishQueryMetric(ctx, qStart, qTrack, query, errOut)
		qt.finishQuery(rowsOut, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pa, err := parseArgs(args)
	if err != nil {
		return nil, err
	}

	if tx.engine.planCacheSize > 0 {
		if cp, spec, ok := tx.engine.planCache.get(tx.cat.Epoch(), query); ok {
			qt.setCacheHit(true)
			rows, err := tx.engine.executeCompiledPipeline(ctx, cp, spec, pa, tx.tx, tx.cat, nil, nil, false)
			if err != nil {
				return nil, err
			}
			tx.activeRows = append(tx.activeRows, rows)
			return rows, nil
		}
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return nil, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("%w: empty query", ErrInvalidArgument)
	}

	rows, err := tx.execStatements(ctx, query, parsed, pa, true)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return newEmptyRows(), nil
	}
	return rows, nil
}

// Exec rejects mutating or transaction-control statements inside a ReadTx.
func (tx *ReadTx) Exec(ctx context.Context, query string, args ...any) (resOut ExecResult, errOut error) {
	if tx == nil || tx.closed {
		return ExecResult{}, ErrTxState
	}
	if err := tx.engine.checkOpen(); err != nil {
		return ExecResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qStart, qTrack := tx.engine.startQueryLogTimer(ctx)
	ctx, qt := tx.engine.beginQueryTrace(ctx, query, false, false, true)
	defer func() {
		tx.engine.finishQueryMetric(ctx, qStart, qTrack, query, errOut)
		qt.finishExec(nil, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	pa, err := parseArgs(args)
	if err != nil {
		return ExecResult{}, err
	}
	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return ExecResult{}, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return ExecResult{}, nil
	}
	rows, err := tx.execStatements(ctx, query, parsed, pa, false)
	if rows != nil {
		derr := drainAndCloseRows(rows)
		if err == nil {
			err = derr
		}
	}
	return ExecResult{}, err
}

func (tx *ReadTx) execStatements(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	pa parsedArgs,
	wantRows bool,
) (*Rows, error) {
	compiler := prql.NewCompiler()
	hasLets := false
	usedNamed := make(map[string]bool)
	var lastRows *Rows

	for i, ps := range parsed {
		lowered, err := compiler.Lower(ps, tx.cat)
		if err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, NormalizeQueryError(err, query)
		}
		switch s := lowered.(type) {
		case *prql.LetStmt:
			hasLets = true
		case *prql.PipelineStmt:
			if lastRows != nil {
				_ = lastRows.Close()
				lastRows = nil
			}
			spec := collectStmtParams(s)
			if len(parsed) > 1 && pa.isNamed {
				markUsedNamed(spec, usedNamed)
			}
			isLast := i == len(parsed)-1
			allowCache := len(parsed) == 1 && !hasLets && !s.Pipeline.Explain
			rows, rerr := tx.engine.executePipelineStmt(
				ctx, query, s.Pipeline, filterNamedArgs(spec, pa, len(parsed) > 1),
				tx.tx, tx.cat, nil, nil, false, allowCache,
			)
			if rerr != nil {
				return nil, rerr
			}
			if !wantRows || !isLast {
				if derr := drainAndCloseRows(rows); derr != nil {
					return nil, derr
				}
				continue
			}
			tx.activeRows = append(tx.activeRows, rows)
			lastRows = rows
		case *prql.BeginStmt, *prql.ReleaseStmt, *prql.VacuumStmt:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ErrTxState
		case *prql.AdminStmt:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			switch s.Kind {
			case "commit", "rollback", "savepoint", "rollback_to", "backup":
				return nil, ErrTxState
			default:
				return nil, ErrReadOnly
			}
		default:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ErrReadOnly
		}
	}

	if len(parsed) > 1 && pa.isNamed {
		if err := validateNamedArgsUsed(pa, usedNamed); err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, err
		}
	}
	if wantRows && lastRows == nil {
		return nil, fmt.Errorf("%w: query contains no executable statement", ErrInvalidArgument)
	}
	return lastRows, nil
}

// Close finishes the read transaction and releases pins.
func (tx *ReadTx) Close() error {
	if tx == nil || tx.closed {
		return nil
	}
	tx.closed = true
	var firstErr error
	for _, r := range tx.activeRows {
		if err := r.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	tx.activeRows = nil
	if err := tx.tx.Close(); err != nil && firstErr == nil {
		firstErr = NormalizeError(err)
	}
	if tx.engine != nil && tx.engine.traceHooks != nil && tx.engine.traceHooks.OnReadTxDone != nil {
		tctx := tx.traceCtx
		if tctx == nil {
			tctx = context.Background()
		}
		tx.engine.traceHooks.OnReadTxDone(tctx, ReadTxDoneInfo{
			SnapshotLSN:      tx.snapLSN,
			LifetimeDuration: tx.engine.now().Sub(tx.traceStart),
			Err:              firstErr,
		})
	}
	return firstErr
}

// WriteTx is a serialized read-write database transaction.
type WriteTx struct {
	engine        *Engine
	tx            pager.PageReadWriter
	wcat          *catalog.WriteCatalog
	baseEpoch     uint64
	startTime     time.Time
	managed       bool
	writeHeld     bool
	state         txState
	activeRows    []*Rows
	traceCtx      context.Context
	traceLockWait time.Duration
	spRollbacks   int64
	traceDone     bool
}

func (tx *WriteTx) emitWriteTxDone(err error) {
	if tx == nil || tx.managed || tx.traceDone {
		return
	}
	if tx.engine == nil || tx.engine.traceHooks == nil || tx.engine.traceHooks.OnWriteTxDone == nil {
		return
	}
	tx.traceDone = true
	tctx := tx.traceCtx
	if tctx == nil {
		tctx = context.Background()
	}
	tx.engine.traceHooks.OnWriteTxDone(tctx, WriteTxDoneInfo{
		Mode:               "explicit",
		LockWaitDuration:   tx.traceLockWait,
		WorkDuration:       tx.engine.now().Sub(tx.startTime),
		SavepointRollbacks: tx.spRollbacks,
		Err:                err,
	})
}

func (tx *WriteTx) checkActive() error {
	if tx == nil || tx.state != txStateActive {
		return ErrTxState
	}
	return tx.engine.checkOpen()
}

func (tx *WriteTx) closeActiveRows() error {
	var firstErr error
	for _, r := range tx.activeRows {
		if err := r.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	tx.activeRows = nil
	return firstErr
}

func (tx *WriteTx) closeManaged() {
	_ = tx.closeActiveRows()
	tx.state = txStateCommitted
}

// Catalog returns the current staged catalog visible to this WriteTx.
func (tx *WriteTx) Catalog() *catalog.Catalog {
	if tx == nil || tx.wcat == nil {
		return nil
	}
	return tx.wcat.Current()
}

// Verify verifies the database as of this WriteTx's uncommitted state.
func (tx *WriteTx) Verify(ctx context.Context, opts VerifyOptions) (VerifyReport, error) {
	if err := tx.checkActive(); err != nil {
		return VerifyReport{}, err
	}
	if opts.MaxValueBytes == 0 {
		opts.MaxValueBytes = tx.engine.maxValueBytes
	}
	if opts.TextIndexVerifier == nil {
		opts.TextIndexVerifier = tx.engine.textIndexVerifier
	}
	opts.Tx = tx.tx
	return VerifyDatabase(ctx, tx.engine.pager, tx.wcat.Current(), opts)
}

// Savepoint creates a named savepoint spanning storage and catalog state.
func (tx *WriteTx) Savepoint(ctx context.Context, name string) error {
	if err := tx.checkActive(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := tx.tx.Savepoint(ctx, name); err != nil {
		return NormalizeError(err)
	}
	if err := tx.wcat.Savepoint(name); err != nil {
		cleanCtx := context.WithoutCancel(ctx)
		_ = tx.tx.RollbackTo(cleanCtx, name)
		_ = tx.tx.ReleaseSavepoint(name)
		return NormalizeError(err)
	}
	return nil
}

// RollbackTo rolls back storage and catalog state to savepoint name.
func (tx *WriteTx) RollbackTo(ctx context.Context, name string) error {
	if err := tx.checkActive(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_ = tx.closeActiveRows()
	if err := tx.tx.RollbackTo(ctx, name); err != nil {
		return NormalizeError(err)
	}
	if err := tx.wcat.RollbackTo(name); err != nil {
		return NormalizeError(err)
	}
	tx.engine.telemetry.RecordSavepointRollback()
	tx.spRollbacks++
	return nil
}

// ReleaseSavepoint discards savepoint name and any newer savepoints.
func (tx *WriteTx) ReleaseSavepoint(name string) error {
	if err := tx.checkActive(); err != nil {
		return err
	}
	if err := tx.tx.ReleaseSavepoint(name); err != nil {
		return NormalizeError(err)
	}
	if err := tx.wcat.ReleaseSavepoint(name); err != nil {
		return NormalizeError(err)
	}
	return nil
}

// Query executes a read query or row-returning DML within this WriteTx.
func (tx *WriteTx) Query(ctx context.Context, query string, args ...any) (rowsOut *Rows, errOut error) {
	if err := tx.checkActive(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qStart, qTrack := tx.engine.startQueryLogTimer(ctx)
	ctx, qt := tx.engine.beginQueryTrace(ctx, query, false, false, true)
	defer func() {
		tx.engine.finishQueryMetric(ctx, qStart, qTrack, query, errOut)
		qt.finishQuery(rowsOut, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pa, err := parseArgs(args)
	if err != nil {
		return nil, err
	}
	if tx.engine.planCacheSize > 0 && !tx.wcat.HasUncommittedDDL() {
		if cp, cd, spec, ok := tx.engine.planCache.getEntry(tx.wcat.Current().Epoch(), query); ok {
			qt.setCacheHit(true)
			if cp != nil {
				rows, err := tx.engine.executeCompiledPipeline(
					ctx, cp, spec, pa, tx.tx, tx.wcat.Current(), tx.wcat, nil, true,
				)
				if err != nil {
					return nil, err
				}
				if !tx.managed {
					tx.activeRows = append(tx.activeRows, rows)
				}
				return rows, nil
			}
			if cd != nil {
				rows, _, err := tx.engine.executeCompiledDMLInTx(
					ctx, cd, spec, pa, tx.tx, tx.wcat, true, true,
				)
				if err != nil {
					return nil, err
				}
				if rows == nil {
					return newEmptyRows(), nil
				}
				if !tx.managed {
					tx.activeRows = append(tx.activeRows, rows)
				}
				return rows, nil
			}
		}
	}
	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return nil, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("%w: empty query", ErrInvalidArgument)
	}
	rows, _, err := tx.execStatements(ctx, query, parsed, pa, true)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return newEmptyRows(), nil
	}
	return rows, nil
}

// Exec executes DML, DDL, or savepoint statements within this WriteTx.
func (tx *WriteTx) Exec(ctx context.Context, query string, args ...any) (resOut ExecResult, errOut error) {
	if err := tx.checkActive(); err != nil {
		return ExecResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qStart, qTrack := tx.engine.startQueryLogTimer(ctx)
	ctx, qt := tx.engine.beginQueryTrace(ctx, query, false, false, true)
	var tracedRows *Rows
	defer func() {
		tx.engine.finishQueryMetric(ctx, qStart, qTrack, query, errOut)
		qt.finishExec(tracedRows, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	pa, err := parseArgs(args)
	if err != nil {
		return ExecResult{}, err
	}
	if tx.engine.planCacheSize > 0 && !tx.wcat.HasUncommittedDDL() {
		if cp, cd, spec, ok := tx.engine.planCache.getEntry(tx.wcat.Current().Epoch(), query); ok {
			qt.setCacheHit(true)
			if cp != nil {
				rows, err := tx.engine.executeCompiledPipeline(
					ctx, cp, spec, pa, tx.tx, tx.wcat.Current(), tx.wcat, nil, true,
				)
				if err != nil {
					return ExecResult{}, err
				}
				if rows != nil {
					tracedRows = rows
					if derr := drainAndCloseRows(rows); derr != nil {
						return ExecResult{}, derr
					}
				}
				return ExecResult{}, nil
			}
			if cd != nil {
				rows, res, err := tx.engine.executeCompiledDMLInTx(
					ctx, cd, spec, pa, tx.tx, tx.wcat, false, true,
				)
				if rows != nil {
					_ = rows.Close()
					tracedRows = rows
				}
				return res, err
			}
		}
	}
	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return ExecResult{}, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return ExecResult{}, nil
	}
	rows, res, err := tx.execStatements(ctx, query, parsed, pa, false)
	if rows != nil {
		_ = rows.Close()
		tracedRows = rows
	}
	return res, err
}

func (tx *WriteTx) execStatements(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	pa parsedArgs,
	wantRows bool,
) (*Rows, ExecResult, error) {
	compiler := prql.NewCompiler()
	usedNamed := make(map[string]bool)
	var totalRes ExecResult
	var lastRows *Rows

	for i, ps := range parsed {
		lowered, err := compiler.Lower(ps, tx.wcat.Current())
		if err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, NormalizeQueryError(err, query)
		}
		switch s := lowered.(type) {
		case *prql.LetStmt:
			continue
		case *prql.BeginStmt:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, ErrTxState
		case *prql.ReleaseStmt:
			if err := tx.ReleaseSavepoint(s.Name); err != nil {
				if lastRows != nil {
					_ = lastRows.Close()
				}
				return nil, ExecResult{}, err
			}
			continue
		case *prql.VacuumStmt:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, ErrTxState
		case *prql.AdminStmt:
			switch s.Kind {
			case "savepoint":
				if err := tx.Savepoint(ctx, s.Name); err != nil {
					if lastRows != nil {
						_ = lastRows.Close()
					}
					return nil, ExecResult{}, err
				}
				continue
			case "rollback_to":
				if err := tx.RollbackTo(ctx, s.Name); err != nil {
					if lastRows != nil {
						_ = lastRows.Close()
					}
					return nil, ExecResult{}, err
				}
				continue
			default:
				if lastRows != nil {
					_ = lastRows.Close()
				}
				return nil, ExecResult{}, ErrTxState
			}
		}

		if lastRows != nil {
			_ = lastRows.Close()
			lastRows = nil
		}
		isLast := i == len(parsed)-1
		r, res, xerr := tx.engine.execLoweredInWriteTx(
			ctx, query, lowered, pa, tx.tx, tx.wcat,
			wantRows && isLast, tx.managed, len(parsed) > 1, len(parsed) == 1, usedNamed,
		)
		if xerr != nil {
			return nil, ExecResult{}, xerr
		}
		totalRes.RowsAffected += res.RowsAffected
		if res.LastInsertID != 0 {
			totalRes.LastInsertID = res.LastInsertID
		}
		if r != nil && !tx.managed {
			tx.activeRows = append(tx.activeRows, r)
		}
		lastRows = r
	}

	if len(parsed) > 1 && pa.isNamed {
		if err := validateNamedArgsUsed(pa, usedNamed); err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, err
		}
	}
	return lastRows, totalRes, nil
}

// Commit commits the write transaction durably to the WAL.
func (tx *WriteTx) Commit(ctx context.Context) error {
	if tx == nil || tx.managed || tx.state != txStateActive {
		return ErrTxState
	}
	if err := tx.engine.checkOpen(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_ = tx.closeActiveRows()

	pwt, ok := tx.tx.(*pager.WriteTx)
	if !ok {
		return ErrTxState
	}

	var hookFired bool
	pwt.OnCommit(func() {
		hookFired = true
		curEpoch := tx.wcat.Current().Epoch()
		schemaChanged := curEpoch != tx.baseEpoch
		if schemaChanged {
			tx.engine.ftsCache.InvalidateBeforeEpoch(curEpoch)
		}
		tx.engine.telemetry.RecordTxCommitted()
		if tx.engine.traceHooks != nil && tx.engine.traceHooks.OnCommit != nil {
			tx.engine.lastCommitSchemaChanged.Store(schemaChanged)
		}
		if tx.engine.commitHook != nil {
			tx.engine.commitHook(CommitInfo{
				SchemaChanged: schemaChanged,
				Duration:      tx.engine.now().Sub(tx.startTime),
			})
		}
	})

	err := pwt.Commit(ctx)
	if err != nil {
		normErr := NormalizeError(err)
		if !pwt.IsActive() || !errors.Is(err, pager.ErrPinnedPages) {
			tx.state = txStateRolledBack
			if tx.writeHeld {
				tx.writeHeld = false
				tx.engine.leaveWrite()
			}
			tx.engine.telemetry.DecActiveTx()
			if !hookFired {
				tx.engine.telemetry.RecordTxAborted()
			}
			tx.emitWriteTxDone(normErr)
		}
		return normErr
	}

	tx.state = txStateCommitted
	if tx.writeHeld {
		tx.writeHeld = false
		tx.engine.leaveWrite()
	}
	tx.engine.telemetry.DecActiveTx()
	tx.emitWriteTxDone(nil)
	return nil
}

// Rollback aborts the write transaction and releases writer serialization.
func (tx *WriteTx) Rollback() error {
	if tx == nil || tx.managed {
		return ErrTxState
	}
	if tx.state == txStateRolledBack {
		return nil
	}
	if tx.state == txStateCommitted {
		return ErrTxState
	}
	_ = tx.closeActiveRows()
	pwt, ok := tx.tx.(*pager.WriteTx)
	if !ok {
		return ErrTxState
	}
	err := pwt.Rollback()
	tx.state = txStateRolledBack
	if tx.writeHeld {
		tx.writeHeld = false
		tx.engine.leaveWrite()
	}
	tx.engine.telemetry.DecActiveTx()
	tx.engine.telemetry.RecordTxAborted()
	var normErr error
	if err != nil {
		normErr = NormalizeError(err)
	}
	tx.emitWriteTxDone(normErr)
	return normErr
}
