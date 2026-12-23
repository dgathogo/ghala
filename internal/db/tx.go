package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
)

type txState uint8

const (
	txStateActive txState = iota
	txStateCommitted
	txStateRolledBack
)

const batchSavepointPrefix = "__ghala_batch_"

func isReservedBatchSavepoint(name string) bool {
	return len(name) >= len(batchSavepointPrefix) &&
		strings.EqualFold(name[:len(batchSavepointPrefix)], batchSavepointPrefix)
}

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
	rtx, err := e.pager.BeginReadContext(ctx)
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
		spName := batchSavepointPrefix + strconv.FormatUint(batchSavepointSeq.Add(1), 10)
		if err := batch.wcat.Savepoint(spName); err != nil {
			return err
		}
		batch.lastSP = spName

		settled := false
		spRolledBack := false
		rw.OnSavepointRollback(func() {
			e.rollbackBatchSavepoint(batch, spName, &spRolledBack, &settled, &spRollbacks, false)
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
			e.rollbackBatchSavepoint(batch, spName, &spRolledBack, &settled, &spRollbacks, true)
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
		old := e.activeBatch
		old.superseded.Store(true)
		e.activeBatch = nil
		if old.settled.CompareAndSwap(false, true) {
			e.telemetry.DecActiveTx()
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

func (e *Engine) rollbackBatchSavepoint(
	batch *activeBatch,
	spName string,
	spRolledBack, settled *bool,
	spRollbacks *atomic.Int64,
	_ bool,
) {
	if !*spRolledBack {
		*spRolledBack = true
		e.telemetry.RecordSavepointRollback()
		spRollbacks.Add(1)
	}
	if *settled {
		return
	}
	*settled = true
	if batch.lastSP == spName {
		batch.lastSP = ""
	}
	clean := batch.wcat.RollbackTo(spName)
	rel := batch.wcat.ReleaseSavepoint(spName)
	if clean != nil || rel != nil {
		batch.superseded.Store(true)
		e.invalidateBatch(batch)
	}
}

func (e *Engine) onBatchCommitted(batch *activeBatch) {
	if !batch.settled.CompareAndSwap(false, true) {
		return
	}
	if batch.superseded.Load() {
		e.invalidateBatch(batch)
		e.telemetry.DecActiveTx()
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
}

func (e *Engine) onBatchAborted(batch *activeBatch) {
	if !batch.settled.CompareAndSwap(false, true) {
		return
	}
	e.invalidateBatch(batch)
	e.telemetry.DecActiveTx()
	if !batch.superseded.Load() {
		e.telemetry.RecordTxAborted()
	}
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
	ctx, qs := tx.engine.startQueryScope(ctx, query, "query", true, true)
	defer func() {
		qs.endQuery(rowsOut, errOut)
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
			qs.setCacheHit(true)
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

// Exec runs non-mutating statements inside a ReadTx (discarding rows) and rejects mutating or transaction-control statements.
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
	ctx, qs := tx.engine.startQueryScope(ctx, query, "exec", true, true)
	var tracedRows *Rows
	defer func() {
		qs.endExec(tracedRows, errOut)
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
		tracedRows = rows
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
	if len(parsed) > 1 && pa.isNamed {
		if err := precheckMultiStmtNamedArgs(query, pa, false); err != nil {
			return nil, err
		}
	}

	for i, ps := range parsed {
		lowered, err := compiler.Lower(ps, tx.cat)
		if err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, NormalizeQueryError(err, query)
		}
		switch s := lowered.(type) {
		case *ir.LetStmt:
			hasLets = true
		case *ir.PipelineStmt:
			if lastRows != nil {
				_ = lastRows.Close()
				lastRows = nil
			}
			allowCache := len(parsed) == 1 && !hasLets && !s.Pipeline.Explain
			r, rerr := tx.engine.execLoweredInReadTx(
				ctx, query, s, tx.tx, tx.cat, nil, pa,
				len(parsed) > 1, allowCache, wantRows, i == len(parsed)-1, usedNamed,
			)
			if rerr != nil {
				return nil, rerr
			}
			if r != nil {
				tx.activeRows = append(tx.activeRows, r)
				lastRows = r
			}
		case *ir.BeginStmt, *ir.ReleaseStmt, *ir.VacuumStmt:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ErrTxState
		case *ir.AdminStmt:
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
	mem           *eval.MemoryAccount
	stmtVT        lazyVirtualTableProvider
	stmtCtx       stmt.StmtContext
}

func (tx *WriteTx) stmtContextForExec(params eval.Params, skipStmtSavepoint bool) *stmt.StmtContext {
	if tx.engine.collectQueryStats() {
		sctx := tx.engine.newStmtContext(tx.tx, tx.wcat, params)
		sctx.SkipStmtSavepoint = skipStmtSavepoint
		return sctx
	}
	if tx.mem == nil {
		tx.mem = tx.engine.newMemoryAccount()
		tx.stmtVT = lazyVirtualTableProvider{
			eng:    tx.engine,
			reader: tx.tx,
			wcat:   tx.wcat,
		}
		tx.stmtCtx = stmt.StmtContext{
			RW:            tx.tx,
			WCat:          tx.wcat,
			Mem:           tx.mem,
			VirtualTables: &tx.stmtVT,
			FS:            tx.engine.extFS,
			MaxValueBytes: tx.engine.maxValueBytes,
			Checks:        &tx.engine.checkCache,
		}
	}
	tx.stmtCtx.Params = params
	tx.stmtCtx.Now = tx.engine.now()
	tx.stmtCtx.SkipStmtSavepoint = skipStmtSavepoint
	return &tx.stmtCtx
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
	opts.Tx = tx.tx
	return VerifyDatabase(ctx, tx.engine.pager, tx.wcat.Current(), opts)
}

// Savepoint creates a named savepoint spanning storage and catalog state.
func (tx *WriteTx) Savepoint(ctx context.Context, name string) error {
	if err := tx.checkActive(); err != nil {
		return err
	}
	if isReservedBatchSavepoint(name) {
		return fmt.Errorf(
			"%w: savepoint name %q uses reserved prefix %q",
			ErrInvalidArgument,
			name,
			batchSavepointPrefix,
		)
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
	if isReservedBatchSavepoint(name) {
		return fmt.Errorf(
			"%w: savepoint name %q uses reserved prefix %q",
			ErrInvalidArgument,
			name,
			batchSavepointPrefix,
		)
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
	if isReservedBatchSavepoint(name) {
		return fmt.Errorf(
			"%w: savepoint name %q uses reserved prefix %q",
			ErrInvalidArgument,
			name,
			batchSavepointPrefix,
		)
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
	ctx, qs := tx.engine.startQueryScope(ctx, query, "query", false, true)
	defer func() {
		qs.endQuery(rowsOut, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var posBuf [8]record.Value
	pa, err := parseArgsInto(args, &posBuf)
	if err != nil {
		return nil, err
	}
	if tx.engine.planCacheSize > 0 && !tx.wcat.HasUncommittedDDL() {
		if cp, cd, spec, ok := tx.engine.planCache.getEntry(tx.wcat.Current().Epoch(), query); ok {
			qs.setCacheHit(true)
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
					ctx, cd, spec, pa, tx, tx.tx, tx.wcat, true, true, false,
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
	ctx, qs := tx.engine.startQueryScope(ctx, query, "exec", false, true)
	var tracedRows *Rows
	defer func() {
		qs.endExec(tracedRows, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	var posBuf [8]record.Value
	pa, err := parseArgsInto(args, &posBuf)
	if err != nil {
		return ExecResult{}, err
	}
	if tx.engine.planCacheSize > 0 && !tx.wcat.HasUncommittedDDL() {
		if cp, cd, spec, ok := tx.engine.planCache.getEntry(tx.wcat.Current().Epoch(), query); ok {
			qs.setCacheHit(true)
			if cp != nil {
				rows, err := tx.engine.executeCompiledPipeline(
					ctx, cp, spec, pa, tx.tx, tx.wcat.Current(), tx.wcat, nil, false,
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
					ctx, cd, spec, pa, tx, tx.tx, tx.wcat, false, true, false,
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
	if len(parsed) > 1 && pa.isNamed {
		if err := precheckMultiStmtNamedArgs(query, pa, false); err != nil {
			return nil, ExecResult{}, err
		}
	}

	for i, ps := range parsed {
		lowered, err := compiler.Lower(ps, tx.wcat.Current())
		if err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, NormalizeQueryError(err, query)
		}
		switch s := lowered.(type) {
		case *ir.LetStmt:
			continue
		case *ir.BeginStmt:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, ErrTxState
		case *ir.ReleaseStmt:
			if err := tx.ReleaseSavepoint(s.Name); err != nil {
				if lastRows != nil {
					_ = lastRows.Close()
				}
				return nil, ExecResult{}, err
			}
			continue
		case *ir.VacuumStmt:
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, ErrTxState
		case *ir.AdminStmt:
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
			wantRows && isLast, tx.managed, len(parsed) > 1, len(parsed) == 1, usedNamed, false,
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
