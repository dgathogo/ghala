package db

import (
	"context"
	"time"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
)

// QueryStartInfo describes a query or DML/DDL execution beginning.
type QueryStartInfo struct {
	Query        string
	ReadOnly     bool
	PlanCacheHit bool
	InTx         bool
}

// QueryDoneInfo summarizes completed query execution (or stream Close).
type QueryDoneInfo struct {
	Query                 string
	OpenDuration          time.Duration
	ExecActiveDuration    time.Duration
	TotalLifetimeDuration time.Duration
	Rows                  int64
	PagesRead             int64
	PeakWorkMemBytes      int64
	PlanCacheHit          bool
	Err                   error
}

// WriteTxStartInfo describes a logical write transaction beginning.
type WriteTxStartInfo struct {
	Mode string
}

// WriteTxDoneInfo summarizes a logical write transaction completing.
type WriteTxDoneInfo struct {
	Mode               string
	LockWaitDuration   time.Duration
	WorkDuration       time.Duration
	SavepointRollbacks int64
	Err                error
}

// PhysicalCommitInfo describes a physical pager WriteTx commit or rollback.
type PhysicalCommitInfo struct {
	GroupCommitSize    int
	DirtyPages         int
	DirtySpills        uint64
	CommitSyncDuration time.Duration
	Duration           time.Duration
	SchemaChanged      bool
	Committed          bool
	Err                error
}

// ReadTxStartInfo describes a snapshot read transaction beginning.
type ReadTxStartInfo struct {
	SnapshotLSN uint64
}

// ReadTxDoneInfo summarizes a finished snapshot read transaction.
type ReadTxDoneInfo struct {
	SnapshotLSN      uint64
	LifetimeDuration time.Duration
	Err              error
}

// LifecycleStartInfo describes a database lifecycle operation starting.
type LifecycleStartInfo struct {
	Op   string
	Mode string
}

// LifecycleDoneInfo summarizes a completed database lifecycle operation.
type LifecycleDoneInfo struct {
	Op                 string
	Mode               string
	Duration           time.Duration
	BlockedByReaderLSN uint64
	PagesCopied        uint32
	WALResetBytes      int64
	WALFramesReplayed  uint64
	SyncDuration       time.Duration
	Err                error
}

// TraceHooks holds optional observability callbacks invoked by Engine.
type TraceHooks struct {
	OnQueryStart     func(ctx context.Context, info QueryStartInfo) context.Context
	OnQueryDone      func(ctx context.Context, info QueryDoneInfo)
	OnWriteTxStart   func(ctx context.Context, info WriteTxStartInfo) context.Context
	OnWriteTxDone    func(ctx context.Context, info WriteTxDoneInfo)
	OnCommit         func(ctx context.Context, info PhysicalCommitInfo)
	OnReadTxStart    func(ctx context.Context, info ReadTxStartInfo) context.Context
	OnReadTxDone     func(ctx context.Context, info ReadTxDoneInfo)
	OnLifecycleStart func(ctx context.Context, info LifecycleStartInfo) context.Context
	OnLifecycleDone  func(ctx context.Context, info LifecycleDoneInfo)
}

func (h *TraceHooks) isZero() bool {
	if h == nil {
		return true
	}
	return h.OnQueryStart == nil &&
		h.OnQueryDone == nil &&
		h.OnWriteTxStart == nil &&
		h.OnWriteTxDone == nil &&
		h.OnCommit == nil &&
		h.OnReadTxStart == nil &&
		h.OnReadTxDone == nil &&
		h.OnLifecycleStart == nil &&
		h.OnLifecycleDone == nil
}

type queryTraceCtxKey struct{}

type queryTrace struct {
	engine          *Engine
	hooks           *TraceHooks
	slowLog         *slowQueryLog
	ctx             context.Context
	query           string
	rawQuery        string
	stmtKind        string
	start           time.Time
	cacheHit        bool
	hasDoneObserver bool
	rowsCount       int64
	pagesRead       int64
	peakMem         int64
	activeDur       time.Duration
	hasActiveDur    bool
}

func queryTraceFromContext(ctx context.Context) *queryTrace {
	if ctx == nil {
		return nil
	}
	qt, _ := ctx.Value(queryTraceCtxKey{}).(*queryTrace)
	return qt
}

func (e *Engine) beginQueryTrace(
	ctx context.Context,
	query string,
	stmtKind string,
	readOnly bool,
	cacheHit bool,
	inTx bool,
) (context.Context, *queryTrace) {
	if e == nil {
		return ctx, nil
	}
	hasStartHook := e.traceHooks != nil && e.traceHooks.OnQueryStart != nil
	hasDoneHook := e.traceHooks != nil && e.traceHooks.OnQueryDone != nil
	hasSlowLog := e.slowLog != nil
	if !hasStartHook && !hasDoneHook && !hasSlowLog {
		return ctx, nil
	}
	if stmtKind == "" {
		stmtKind = "exec"
		if readOnly {
			stmtKind = "query"
		}
	}
	var normQ string
	if hasStartHook || hasDoneHook {
		normQ = prql.NormalizeQuery(query)
	}
	qt := &queryTrace{
		engine:          e,
		hooks:           e.traceHooks,
		slowLog:         e.slowLog,
		ctx:             ctx,
		query:           normQ,
		rawQuery:        query,
		stmtKind:        stmtKind,
		start:           e.now(),
		cacheHit:        cacheHit,
		hasDoneObserver: hasDoneHook || hasSlowLog,
	}
	if hasStartHook {
		if next := e.traceHooks.OnQueryStart(ctx, QueryStartInfo{
			Query:        normQ,
			ReadOnly:     readOnly,
			PlanCacheHit: cacheHit,
			InTx:         inTx,
		}); next != nil {
			qt.ctx = next
		}
	}
	if qt.hasDoneObserver {
		qt.ctx = context.WithValue(qt.ctx, queryTraceCtxKey{}, qt)
	}
	return qt.ctx, qt
}

func (qt *queryTrace) setCacheHit(hit bool) {
	if qt != nil && hit {
		qt.cacheHit = true
	}
}

func (qt *queryTrace) absorbRowsTrace(tr *rowsTraceState) {
	if qt == nil || tr == nil {
		return
	}
	qt.rowsCount += tr.rowsCount
	qt.pagesRead += tr.pagesRead
	qt.peakMem = max(qt.peakMem, tr.peakMem)
	if tr.hasActiveDur {
		qt.activeDur += tr.activeDur
		qt.hasActiveDur = true
	}
}

func (qt *queryTrace) emitDone(now time.Time, activeDur, totalDur time.Duration, err error) {
	if qt.hooks != nil && qt.hooks.OnQueryDone != nil {
		qt.hooks.OnQueryDone(qt.ctx, QueryDoneInfo{
			Query:                 qt.query,
			OpenDuration:          totalDur,
			ExecActiveDuration:    activeDur,
			TotalLifetimeDuration: totalDur,
			Rows:                  qt.rowsCount,
			PagesRead:             qt.pagesRead,
			PeakWorkMemBytes:      qt.peakMem,
			PlanCacheHit:          qt.cacheHit,
			Err:                   err,
		})
	}
	if qt.slowLog != nil {
		qt.slowLog.maybeRecord(
			now,
			activeDur,
			totalDur,
			qt.stmtKind,
			qt.cacheHit,
			qt.rowsCount,
			qt.pagesRead,
			qt.peakMem,
			err,
			qt.query,
			qt.rawQuery,
		)
	}
}

func (qt *queryTrace) finishQuery(rows *Rows, err error) {
	if qt == nil || !qt.hasDoneObserver {
		return
	}
	if err != nil || rows == nil {
		now := qt.engine.now()
		dur := max(now.Sub(qt.start), 0)
		activeDur := qt.activeDur
		if !qt.hasActiveDur {
			activeDur = dur
		}
		qt.emitDone(now, activeDur, dur, err)
		return
	}
	now := qt.engine.now()
	openDur := max(now.Sub(qt.start), 0)
	hadTrace := rows.trace != nil
	tr := rows.trace
	if tr == nil {
		tr = &rowsTraceState{nowFn: qt.engine.now}
		rows.trace = tr
	}
	tr.hooks = qt.hooks
	tr.slowLog = qt.slowLog
	tr.ctx = qt.ctx
	tr.query = qt.query
	tr.rawQuery = qt.rawQuery
	tr.stmtKind = qt.stmtKind
	tr.openStart = qt.start
	tr.openDur = openDur
	if qt.hasActiveDur {
		tr.activeDur += qt.activeDur
		tr.hasActiveDur = true
	} else if !hadTrace {
		tr.activeDur = openDur
		tr.hasActiveDur = true
	}
	tr.rowsCount += qt.rowsCount
	tr.pagesRead += qt.pagesRead
	tr.peakMem = max(tr.peakMem, qt.peakMem)
	tr.cacheHit = qt.cacheHit
}

func (qt *queryTrace) finishExec(rows *Rows, err error) {
	if qt == nil || !qt.hasDoneObserver {
		return
	}
	now := qt.engine.now()
	dur := max(now.Sub(qt.start), 0)
	if rows != nil && rows.trace != nil {
		// absorbRowsTrace runs in Rows.Close; only copy if Close wasn't called yet.
		if !rows.closed.Load() {
			qt.absorbRowsTrace(rows.trace)
		}
	}
	// Exec and non-streaming Run/Execute run synchronously without caller think-time.
	qt.emitDone(now, dur, dur, err)
}

type queryScope struct {
	engine *Engine
	ctx    context.Context
	query  string
	start  time.Time
	track  bool
	qt     *queryTrace
}

func (e *Engine) startQueryScope(
	ctx context.Context,
	query, stmtKind string,
	readOnly, inTx bool,
) (context.Context, queryScope) {
	qStart, qTrack := e.startQueryLogTimer(ctx)
	ctx, qt := e.beginQueryTrace(ctx, query, stmtKind, readOnly, false, inTx)
	return ctx, queryScope{
		engine: e,
		ctx:    ctx,
		query:  query,
		start:  qStart,
		track:  qTrack,
		qt:     qt,
	}
}

func (qs queryScope) setCacheHit(hit bool) {
	qs.qt.setCacheHit(hit)
}

func (qs queryScope) endQuery(rows *Rows, err error) {
	qs.engine.finishQueryMetric(qs.ctx, qs.start, qs.track, qs.query, err)
	qs.qt.finishQuery(rows, err)
}

func (qs queryScope) endExec(rows *Rows, err error) {
	qs.engine.finishQueryMetric(qs.ctx, qs.start, qs.track, qs.query, err)
	qs.qt.finishExec(rows, err)
}

type lifecycleTrace struct {
	nowFn func() time.Time
	hooks *TraceHooks
	ctx   context.Context
	op    string
	mode  string
	start time.Time
}

func beginLifecycleTrace(
	ctx context.Context,
	hooks *TraceHooks,
	nowFn func() time.Time,
	op, mode string,
) (context.Context, *lifecycleTrace) {
	if ctx == nil {
		ctx = context.Background()
	}
	if hooks == nil || (hooks.OnLifecycleStart == nil && hooks.OnLifecycleDone == nil) {
		return ctx, nil
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	lt := &lifecycleTrace{
		nowFn: nowFn,
		hooks: hooks,
		ctx:   ctx,
		op:    op,
		mode:  mode,
		start: nowFn(),
	}
	if hooks.OnLifecycleStart != nil {
		if next := hooks.OnLifecycleStart(ctx, LifecycleStartInfo{Op: op, Mode: mode}); next != nil {
			lt.ctx = next
		}
	}
	return lt.ctx, lt
}

func (lt *lifecycleTrace) done(info LifecycleDoneInfo) {
	if lt == nil || lt.hooks.OnLifecycleDone == nil {
		return
	}
	info.Op = lt.op
	if info.Mode == "" {
		info.Mode = lt.mode
	}
	info.Duration = lt.nowFn().Sub(lt.start)
	lt.hooks.OnLifecycleDone(lt.ctx, info)
}

func sumOperatorPagesRead(op exec.Operator) int64 {
	if op == nil {
		return 0
	}
	total := op.Stats().PagesRead
	for _, ch := range op.Children() {
		total += sumOperatorPagesRead(ch)
	}
	return total
}
