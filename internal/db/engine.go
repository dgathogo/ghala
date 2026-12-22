package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
)

// Engine defaults.
const (
	DefaultBusyTimeout      = 5 * time.Second
	DefaultPlanCacheSize    = 256
	MaxParamIndex           = prql.MaxParamIndex
	defaultSlowLogThreshold = 100 * time.Millisecond
)

// NamedParam binds a Go value to a named PRQL parameter ($name).
type NamedParam struct {
	Name  string
	Value any
}

// ExecResult summarizes the row mutation outcome of Exec or Session.Execute.
type ExecResult = stmt.ExecResult

// Stats reports live storage, plan cache, and engine telemetry counters.
type Stats struct {
	Pager            pager.Stats
	PlanCacheHits    uint64
	PlanCacheMisses  uint64
	PlanCacheEntries int
	Telemetry        []Metric
}

// Options configures db.Open, db.OpenReaderAt, and db.VerifyFile.
type Options struct {
	FS                    vfs.FS
	EmbedFS               fs.FS
	ReadOnly              bool
	NoCreate              bool
	EncryptionKey         []byte
	ReservedBytes         uint16
	CacheSizeBytes        int64
	WorkMemBytes          int64
	UnlimitedWorkMem      bool
	MaxValueBytes         uint32
	MaxWALSizeBytes       int64
	Durability            pager.DurabilityMode
	AutoCheckpointPages   uint32
	DisableAutoCheckpoint bool
	BusyTimeout           time.Duration
	NoBusyTimeout         bool
	PlanCacheSize         int
	TraceHooks            *TraceHooks
	Logger                *slog.Logger
	Now                   func() time.Time
	TrackReaderStacks     bool
	SlowQueryThreshold    time.Duration
	SlowQueryCapacity     int
}

type activeBatch struct {
	txID       uint64
	wcat       *catalog.WriteCatalog
	baseEpoch  uint64
	startTime  time.Time
	settled    atomic.Bool
	superseded atomic.Bool
	lastSP     string
}

// Engine coordinates storage, catalog snapshots, plan caching, query/statement
// execution, transactions, sessions, and telemetry for a single database.
type Engine struct {
	pager                   *pager.Pager
	catMgr                  *catalog.Manager
	telemetry               *Collector
	planCache               *planCache
	checkCache              stmt.CheckCache
	ftsCache                *ftsindex.SegmentCache
	extFS                   vfs.FS
	readOnly                bool
	workMemBytes            int64
	unlimitedWorkMem        bool
	cacheSizeBytes          int64
	maxValueBytes           uint32
	busyTimeout             time.Duration
	noBusyTimeout           bool
	planCacheSize           int
	traceHooks              *TraceHooks
	slowLog                 *slowQueryLog
	lastCommitSchemaChanged atomic.Bool
	logger                  *slog.Logger
	nowFn                   func() time.Time

	closed  atomic.Bool
	closeMu sync.Mutex

	batchMu     sync.Mutex
	activeBatch *activeBatch

	writeMu       sync.Mutex
	closing       bool
	vacActive     bool
	activeWriters int
	writersZeroCh chan struct{}
	vacDoneCh     chan struct{}
}

// ParseDurabilityMode parses a durability mode name ("process-crash", "os-crash", or "power-loss").
func ParseDurabilityMode(s string) (pager.DurabilityMode, error) {
	mode, err := pager.ParseDurabilityMode(s)
	if err != nil {
		return 0, NormalizeError(err)
	}
	return mode, nil
}

// Validate checks field-level bounds and mutual conflicts on Options without normalizing defaults.
func (o Options) Validate() error {
	if o.WorkMemBytes < 0 {
		return fmt.Errorf("%w: negative WorkMemBytes %d", ErrInvalidArgument, o.WorkMemBytes)
	}
	if o.UnlimitedWorkMem && o.WorkMemBytes > 0 {
		return fmt.Errorf(
			"%w: UnlimitedWorkMem and WorkMemBytes (%d) cannot both be set",
			ErrInvalidArgument,
			o.WorkMemBytes,
		)
	}
	if o.MaxValueBytes > record.MaxAllowedValueBytes {
		return fmt.Errorf(
			"%w: MaxValueBytes %d exceeds %d",
			ErrInvalidArgument,
			o.MaxValueBytes,
			record.MaxAllowedValueBytes,
		)
	}
	if o.CacheSizeBytes < 0 {
		return fmt.Errorf("%w: negative CacheSizeBytes %d", ErrInvalidArgument, o.CacheSizeBytes)
	}
	if o.MaxWALSizeBytes < 0 {
		return fmt.Errorf("%w: negative MaxWALSizeBytes %d", ErrInvalidArgument, o.MaxWALSizeBytes)
	}
	if !o.Durability.Valid() {
		return fmt.Errorf("%w: invalid DurabilityMode %d", ErrInvalidArgument, o.Durability)
	}
	if o.BusyTimeout < 0 {
		return fmt.Errorf("%w: negative BusyTimeout %s", ErrInvalidArgument, o.BusyTimeout)
	}
	if len(o.EncryptionKey) != 0 && len(o.EncryptionKey) != 32 {
		return fmt.Errorf("%w: encryption key must be 32 bytes", ErrInvalidKey)
	}
	if o.ReservedBytes != 0 {
		if len(o.EncryptionKey) == 0 {
			return fmt.Errorf(
				"%w: ReservedBytes %d requires encryption key",
				ErrInvalidArgument,
				o.ReservedBytes,
			)
		}
		if o.ReservedBytes < page.MinEncryptedReserve || o.ReservedBytes > page.MaxEncryptedReserve {
			return fmt.Errorf(
				"%w: ReservedBytes %d must be between %d and %d",
				ErrInvalidArgument,
				o.ReservedBytes,
				page.MinEncryptedReserve,
				page.MaxEncryptedReserve,
			)
		}
	}
	if o.SlowQueryThreshold < 0 {
		return fmt.Errorf("%w: negative SlowQueryThreshold %s", ErrInvalidArgument, o.SlowQueryThreshold)
	}
	if o.SlowQueryCapacity < 0 || o.SlowQueryCapacity > MaxSlowQueryLogCapacity {
		return fmt.Errorf(
			"%w: SlowQueryCapacity %d must be between 0 and %d",
			ErrInvalidArgument,
			o.SlowQueryCapacity,
			MaxSlowQueryLogCapacity,
		)
	}
	return nil
}

func validateAndNormalizeOptions(path string, opts Options, isReaderAt bool) (Options, error) {
	if isReaderAt {
		if opts.EmbedFS != nil {
			return opts, fmt.Errorf("%w: EmbedFS and ReaderAt cannot both be set", ErrInvalidArgument)
		}
		if opts.NoCreate {
			return opts, fmt.Errorf("%w: NoCreate cannot be set with OpenReaderAt", ErrInvalidArgument)
		}
		opts.ReadOnly = true
	} else {
		if path == "" {
			return opts, fmt.Errorf("%w: empty database path", ErrInvalidArgument)
		}
		if path == ":memory:" {
			if opts.EmbedFS != nil || opts.ReadOnly || opts.NoCreate {
				return opts, fmt.Errorf(
					"%w: :memory: database cannot be ReadOnly, NoCreate, or EmbedFS",
					ErrInvalidArgument,
				)
			}
		}
		if opts.EmbedFS != nil {
			if opts.NoCreate {
				return opts, fmt.Errorf("%w: EmbedFS cannot be combined with NoCreate", ErrInvalidArgument)
			}
			opts.ReadOnly = true
		}
		if opts.ReadOnly && opts.NoCreate {
			return opts, fmt.Errorf("%w: ReadOnly and NoCreate cannot both be set", ErrInvalidArgument)
		}
	}

	if err := opts.Validate(); err != nil {
		return opts, err
	}
	if !opts.UnlimitedWorkMem && opts.WorkMemBytes == 0 {
		opts.WorkMemBytes = eval.DefaultWorkMemBytes
	}
	if opts.MaxValueBytes == 0 {
		opts.MaxValueBytes = record.DefaultMaxValueBytes
	}
	if !opts.NoBusyTimeout && opts.BusyTimeout == 0 {
		opts.BusyTimeout = DefaultBusyTimeout
	}
	if opts.PlanCacheSize == 0 {
		opts.PlanCacheSize = DefaultPlanCacheSize
	} else if opts.PlanCacheSize < 0 {
		opts.PlanCacheSize = 0
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.TraceHooks.isZero() {
		opts.TraceHooks = nil
	}
	return opts, nil
}

// Open opens or creates a database at path (or an isolated in-memory database when path == ":memory:").
func Open(ctx context.Context, path string, opts Options) (*Engine, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	normOpts, err := validateAndNormalizeOptions(path, opts, false)
	if err != nil {
		return nil, err
	}
	ctx, lc := beginLifecycleTrace(ctx, normOpts.TraceHooks, normOpts.Now, "open", "")

	extFS := normOpts.FS
	if extFS == nil {
		extFS = vfs.NewOSFS()
	}

	var dbFS vfs.FS
	dbPath := path
	switch {
	case path == ":memory:":
		dbFS = vfs.NewMemFS()
		dbPath = "memory.db"
	case normOpts.EmbedFS != nil:
		dbFS = vfs.FromFS(normOpts.EmbedFS)
	default:
		dbFS = extFS
	}

	var p *pager.Pager
	var eng *Engine
	var commitTraceFn func(pager.CommitTraceInfo)
	if normOpts.TraceHooks != nil && normOpts.TraceHooks.OnCommit != nil {
		commitTraceFn = func(info pager.CommitTraceInfo) {
			if eng == nil || eng.traceHooks == nil || eng.traceHooks.OnCommit == nil {
				return
			}
			schemaChanged := eng.lastCommitSchemaChanged.Swap(false)
			eng.traceHooks.OnCommit(context.Background(), PhysicalCommitInfo{
				GroupCommitSize:    info.GroupCommitSize,
				DirtyPages:         info.DirtyPages,
				DirtySpills:        info.DirtySpills,
				CommitSyncDuration: info.CommitSyncDuration,
				Duration:           info.Duration,
				SchemaChanged:      schemaChanged,
				Committed:          info.Committed,
				Err:                NormalizeError(info.Err),
			})
		}
	}
	p, err = pager.Open(ctx, dbPath, pager.Options{
		FS:                    dbFS,
		ReadOnly:              normOpts.ReadOnly,
		NoCreate:              normOpts.NoCreate,
		EncryptionKey:         normOpts.EncryptionKey,
		ReservedBytes:         normOpts.ReservedBytes,
		CacheSizeBytes:        normOpts.CacheSizeBytes,
		Durability:            normOpts.Durability,
		AutoCheckpointPages:   normOpts.AutoCheckpointPages,
		DisableAutoCheckpoint: normOpts.DisableAutoCheckpoint,
		MaxWALSizeBytes:       normOpts.MaxWALSizeBytes,
		Logger:                normOpts.Logger,
		CommitTrace:           commitTraceFn,
		Now:                   normOpts.Now,
		TrackReaderStacks:     normOpts.TrackReaderStacks,
	})
	if err != nil {
		normErr := NormalizeError(err)
		lc.done(LifecycleDoneInfo{Err: normErr})
		return nil, normErr
	}
	eng, err = initEngineFromPager(ctx, p, extFS, normOpts)
	if err != nil {
		lc.done(LifecycleDoneInfo{Err: err})
		return nil, err
	}
	lc.done(LifecycleDoneInfo{WALFramesReplayed: p.Stats().WALFramesReplayed})
	return eng, nil
}

// OpenReaderAt opens a read-only database backed by r with byte length size.
func OpenReaderAt(ctx context.Context, r io.ReaderAt, size int64, opts Options) (*Engine, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("%w: nil ReaderAt", ErrInvalidArgument)
	}
	if size < 0 {
		return nil, fmt.Errorf("%w: negative ReaderSize %d", ErrInvalidArgument, size)
	}
	normOpts, err := validateAndNormalizeOptions("", opts, true)
	if err != nil {
		return nil, err
	}
	ctx, lc := beginLifecycleTrace(ctx, normOpts.TraceHooks, normOpts.Now, "open", "reader_at")

	extFS := normOpts.FS
	if extFS == nil {
		extFS = vfs.NewOSFS()
	}
	p, err := pager.OpenReaderAt(r, size, pager.Options{
		ReadOnly:          true,
		EncryptionKey:     normOpts.EncryptionKey,
		ReservedBytes:     normOpts.ReservedBytes,
		CacheSizeBytes:    normOpts.CacheSizeBytes,
		Logger:            normOpts.Logger,
		Now:               normOpts.Now,
		TrackReaderStacks: normOpts.TrackReaderStacks,
	})
	if err != nil {
		normErr := NormalizeError(err)
		lc.done(LifecycleDoneInfo{Err: normErr})
		return nil, normErr
	}
	eng, err := initEngineFromPager(ctx, p, extFS, normOpts)
	if err != nil {
		lc.done(LifecycleDoneInfo{Err: err})
		return nil, err
	}
	lc.done(LifecycleDoneInfo{})
	return eng, nil
}

func initEngineFromPager(ctx context.Context, p *pager.Pager, extFS vfs.FS, opts Options) (*Engine, error) {
	var mgr *catalog.Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var lerr error
		mgr, lerr = catalog.Load(ctx, rtx)
		return lerr
	}); err != nil {
		_ = p.Close()
		return nil, NormalizeError(err)
	}

	return &Engine{
		pager:            p,
		catMgr:           mgr,
		telemetry:        NewCollector(),
		planCache:        newPlanCache(opts.PlanCacheSize),
		ftsCache:         ftsindex.NewSegmentCache(ftsCacheBudget(opts.CacheSizeBytes)),
		extFS:            extFS,
		readOnly:         opts.ReadOnly || p.ReadOnly(),
		workMemBytes:     opts.WorkMemBytes,
		unlimitedWorkMem: opts.UnlimitedWorkMem,
		cacheSizeBytes:   opts.CacheSizeBytes,
		maxValueBytes:    opts.MaxValueBytes,
		busyTimeout:      opts.BusyTimeout,
		noBusyTimeout:    opts.NoBusyTimeout,
		planCacheSize:    opts.PlanCacheSize,
		traceHooks:       opts.TraceHooks,
		slowLog:          newSlowQueryLog(opts.SlowQueryThreshold, opts.SlowQueryCapacity),
		logger:           opts.Logger,
		nowFn:            opts.Now,
	}, nil
}

func ftsCacheBudget(cacheSizeBytes int64) int64 {
	if cacheSizeBytes <= 0 {
		return ftsindex.DefaultSegmentCacheBytes
	}
	return min(ftsindex.DefaultSegmentCacheBytes, max(1<<20, cacheSizeBytes/2))
}

// VerifyFile opens path read-only and performs full 100%-page-accounting structural verification.
func VerifyFile(ctx context.Context, path string, opts Options) (VerifyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}
	if path == "" || path == ":memory:" {
		return VerifyReport{}, fmt.Errorf("%w: VerifyFile requires a persistent database path", ErrInvalidArgument)
	}
	opts.ReadOnly = true
	opts.NoCreate = false
	opts.DisableAutoCheckpoint = true

	eng, err := Open(ctx, path, opts)
	if err != nil {
		return VerifyReport{}, err
	}
	rep, verr := eng.Verify(ctx, VerifyOptions{
		MaxValueBytes: opts.MaxValueBytes,
	})
	cerr := eng.Close()
	if verr != nil {
		return rep, verr
	}
	return rep, cerr
}

func (e *Engine) checkOpen() error {
	if e == nil || e.closed.Load() {
		return ErrClosed
	}
	return nil
}

func (e *Engine) now() time.Time {
	if e != nil && e.nowFn != nil {
		return e.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (e *Engine) startQueryLogTimer(ctx context.Context) (time.Time, bool) {
	if e == nil || e.logger == nil || !e.logger.Enabled(ctx, slog.LevelDebug) {
		return time.Time{}, false
	}
	return e.now(), true
}

func (e *Engine) finishQueryMetric(
	ctx context.Context,
	start time.Time,
	trackLog bool,
	query string,
	err error,
) {
	if e == nil || e.telemetry == nil {
		return
	}
	e.telemetry.RecordQuery()
	if err != nil {
		e.telemetry.RecordQueryError()
	}
	if !trackLog || e.logger == nil || !e.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	dur := e.now().Sub(start)
	if err != nil {
		e.logger.DebugContext(ctx, "statement error",
			slog.String("query", prql.NormalizeQuery(query)),
			slog.Duration("duration", dur),
			slog.String("error", redactedErrorCategory(err)),
		)
		return
	}
	if dur >= defaultSlowLogThreshold {
		e.logger.DebugContext(ctx, "slow query",
			slog.String("query", prql.NormalizeQuery(query)),
			slog.Duration("duration", dur),
		)
	}
}

// Close closes the underlying pager and releases engine resources.
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.closeMu.Lock()
	defer e.closeMu.Unlock()
	if e.closed.Load() {
		return nil
	}
	e.writeMu.Lock()
	if e.vacActive || e.activeWriters > 0 {
		e.writeMu.Unlock()
		return ErrTxState
	}
	e.closing = true
	e.writeMu.Unlock()

	err := e.pager.Close()
	if err != nil {
		if errors.Is(err, pager.ErrTxActive) {
			e.writeMu.Lock()
			e.closing = false
			e.writeMu.Unlock()
			return NormalizeError(err)
		}
		e.closed.Store(true)
		return NormalizeError(err)
	}
	e.closed.Store(true)
	return nil
}

// IsClosed reports whether the engine handle is nil or closed.
func (e *Engine) IsClosed() bool {
	return e == nil || e.closed.Load()
}

// ReadOnly reports whether the engine was opened in read-only mode.
func (e *Engine) ReadOnly() bool {
	return e != nil && e.readOnly
}

// Catalog returns the latest committed *catalog.Catalog snapshot.
func (e *Engine) Catalog() *catalog.Catalog {
	if e == nil || e.catMgr == nil {
		return nil
	}
	return e.catMgr.Latest()
}

// Stats returns a live snapshot of pager, plan-cache, and telemetry statistics.
func (e *Engine) Stats() Stats {
	if e == nil || e.pager == nil {
		return Stats{}
	}
	ps := e.pager.Stats()
	hits, misses, entries := e.planCache.stats()
	return Stats{
		Pager:            ps,
		PlanCacheHits:    hits,
		PlanCacheMisses:  misses,
		PlanCacheEntries: entries,
		Telemetry:        e.buildTelemetrySnapshot(ps, hits, misses, entries),
	}
}

// ActiveReaders returns metadata for every currently open snapshot ReadTx in oldest-to-newest order.
func (e *Engine) ActiveReaders() []pager.ActiveReaderInfo {
	if e == nil || e.checkOpen() != nil || e.pager == nil {
		return nil
	}
	return e.pager.ActiveReadersSnapshot()
}

// SlowQueries returns captured slow or errored statements in chronological order,
// or nil when the slow-query ring buffer is disabled or empty or the engine is closed.
func (e *Engine) SlowQueries() []SlowQueryEntry {
	if e == nil || e.checkOpen() != nil || e.slowLog == nil {
		return nil
	}
	return e.slowLog.snapshot()
}

func (e *Engine) collectQueryStats() bool {
	return e != nil && ((e.traceHooks != nil && e.traceHooks.OnQueryDone != nil) || e.slowLog != nil)
}

func (e *Engine) liveTelemetryMetrics() []Metric {
	if e == nil || e.pager == nil {
		return nil
	}
	ps := e.pager.Stats()
	hits, misses, entries := e.planCache.stats()
	return e.buildTelemetrySnapshot(ps, hits, misses, entries)
}

func (e *Engine) buildTelemetrySnapshot(
	ps pager.Stats,
	planHits, planMisses uint64,
	planEntries int,
) []Metric {
	errTotal := ps.BackgroundErrors
	oldestAgeMs := ps.OldestReaderAge.Milliseconds()
	return []Metric{
		{Name: "pool_hits_total", Value: ClampUint64ToInt64(ps.CacheHits), Kind: KindCounter},
		{Name: "pool_misses_total", Value: ClampUint64ToInt64(ps.CacheMisses), Kind: KindCounter},
		{
			Name:  "pages_evicted_total",
			Value: ClampUint64ToInt64(ps.CacheEvictions),
			Kind:  KindCounter,
		},
		{Name: "pages_flushed_total", Value: ClampUint64ToInt64(ps.DirtySpills), Kind: KindCounter},
		{
			Name:  "in_place_slot_reuses_total",
			Value: ClampUint64ToInt64(ps.InPlaceSlotReuses),
			Kind:  KindCounter,
		},
		{
			Name:  "wal_frames_written_total",
			Value: ClampUint64ToInt64(ps.WALFramesWritten),
			Kind:  KindCounter,
		},
		{
			Name:  "wal_frames_committed_total",
			Value: ClampUint64ToInt64(ps.WALFramesCommitted),
			Kind:  KindCounter,
		},
		{
			Name:  "wal_frames_replayed_total",
			Value: ClampUint64ToInt64(ps.WALFramesReplayed),
			Kind:  KindCounter,
		},
		{Name: "wal_size_bytes", Value: ps.WALSizeBytes, Kind: KindGauge},
		{Name: "active_readers", Value: ps.ActiveReaders, Kind: KindGauge},
		{Name: "pinned_frames", Value: ps.PinnedFrames, Kind: KindGauge},
		{Name: "oldest_reader_lsn", Value: ClampUint64ToInt64(ps.OldestReaderLSN), Kind: KindGauge},
		{Name: "oldest_reader_age_ms", Value: oldestAgeMs, Kind: KindGauge},
		{
			Name:  "checkpoints_completed_total",
			Value: ClampUint64ToInt64(ps.CheckpointsCompleted),
			Kind:  KindCounter,
		},
		{
			Name:  "encrypted_page_writes_total",
			Value: ClampUint64ToInt64(ps.EncryptedPageWrites),
			Kind:  KindCounter,
		},
		{Name: "free_pages_available", Value: int64(ps.FreePagesAvailable), Kind: KindGauge},
		{Name: "free_pages_pending", Value: int64(ps.FreePagesPending), Kind: KindGauge},
		{Name: "plan_cache_hits_total", Value: ClampUint64ToInt64(planHits), Kind: KindCounter},
		{Name: "plan_cache_misses_total", Value: ClampUint64ToInt64(planMisses), Kind: KindCounter},
		{Name: "plan_cache_entries", Value: int64(planEntries), Kind: KindGauge},
		{
			Name:  "tx_committed_total",
			Value: ClampUint64ToInt64(e.telemetry.TxCommitted()),
			Kind:  KindCounter,
		},
		{
			Name:  "tx_aborted_total",
			Value: ClampUint64ToInt64(e.telemetry.TxAborted()),
			Kind:  KindCounter,
		},
		{Name: "tx_active", Value: e.telemetry.TxActive(), Kind: KindGauge},
		{
			Name:  "tx_group_commit_batches_total",
			Value: ClampUint64ToInt64(e.telemetry.TxGroupCommitBatches()),
			Kind:  KindCounter,
		},
		{
			Name:  "tx_update_calls_committed_total",
			Value: ClampUint64ToInt64(e.telemetry.TxUpdateCallsCommitted()),
			Kind:  KindCounter,
		},
		{
			Name:  "tx_savepoint_rollbacks_total",
			Value: ClampUint64ToInt64(e.telemetry.TxSavepointRollbacks()),
			Kind:  KindCounter,
		},
		{
			Name:  "gate_busy_total",
			Value: ClampUint64ToInt64(e.telemetry.GateBusy()),
			Kind:  KindCounter,
		},
		{
			Name:  "queries_total",
			Value: ClampUint64ToInt64(e.telemetry.Queries()),
			Kind:  KindCounter,
		},
		{
			Name:  "query_errors_total",
			Value: ClampUint64ToInt64(e.telemetry.QueryErrors()),
			Kind:  KindCounter,
		},
		{Name: "errors_total", Value: ClampUint64ToInt64(errTotal), Kind: KindCounter},
	}
}

// Verify performs structural verification inside a consistent snapshot.
func (e *Engine) Verify(ctx context.Context, opts VerifyOptions) (VerifyReport, error) {
	if err := e.checkOpen(); err != nil {
		return VerifyReport{}, err
	}
	if opts.MaxValueBytes == 0 {
		opts.MaxValueBytes = e.maxValueBytes
	}
	var cat *catalog.Catalog
	if opts.Tx == nil {
		rtx, err := e.BeginRead(ctx)
		if err != nil {
			return VerifyReport{}, err
		}
		defer func() { _ = rtx.Close() }()
		opts.Tx = rtx.tx
		cat = rtx.cat
	}
	return VerifyDatabase(ctx, e.pager, cat, opts)
}

// Checkpoint flushes committed WAL frames to the base database file.
func (e *Engine) Checkpoint(ctx context.Context, mode pager.CheckpointMode) (pager.CheckpointResult, error) {
	if err := e.checkOpen(); err != nil {
		return pager.CheckpointResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.readOnly {
		return pager.CheckpointResult{}, ErrReadOnly
	}
	modeStr := "passive"
	if mode == pager.CheckpointRestart {
		modeStr = "restart"
	}
	ctx, lc := beginLifecycleTrace(ctx, e.traceHooks, e.now, "checkpoint", modeStr)
	res, err := e.pager.Checkpoint(ctx, mode)
	if err != nil {
		normErr := NormalizeError(err)
		lc.done(LifecycleDoneInfo{
			BlockedByReaderLSN: res.BlockedByReaderLSN,
			PagesCopied:        res.PagesCheckpointed,
			WALResetBytes:      res.WALResetBytes,
			SyncDuration:       res.SyncDuration,
			Err:                normErr,
		})
		return res, normErr
	}
	lc.done(LifecycleDoneInfo{
		BlockedByReaderLSN: res.BlockedByReaderLSN,
		PagesCopied:        res.PagesCheckpointed,
		WALResetBytes:      res.WALResetBytes,
		SyncDuration:       res.SyncDuration,
	})
	return res, nil
}

// Backup writes an online consistent snapshot of the database to dstPath.
func (e *Engine) Backup(ctx context.Context, dstPath string) error {
	if err := e.checkOpen(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, lc := beginLifecycleTrace(ctx, e.traceHooks, e.now, "backup", "")
	if err := e.pager.BackupTo(ctx, e.extFS, dstPath); err != nil {
		normErr := NormalizeError(err)
		lc.done(LifecycleDoneInfo{Err: normErr})
		return normErr
	}
	lc.done(LifecycleDoneInfo{})
	return nil
}

func allSequenceWatermarksReader(
	r pager.PageReader,
	wcat *catalog.WriteCatalog,
) func(context.Context, []*catalog.TableDef) (map[string]int64, error) {
	return func(ctx context.Context, tables []*catalog.TableDef) (map[string]int64, error) {
		wms, err := catalog.ReadAllSequenceWatermarks(ctx, r)
		if err != nil {
			return nil, err
		}
		if wcat != nil {
			for _, tbl := range tables {
				if v, ok := wcat.StagedSequenceVal(tbl.Name); ok {
					if wms == nil {
						wms = make(map[string]int64)
					}
					wms[strings.ToLower(tbl.Name)] = v
				}
			}
		}
		return wms, nil
	}
}

func sequenceWatermarkReader(
	r pager.PageReader,
	wcat *catalog.WriteCatalog,
) func(context.Context, string) (int64, bool, error) {
	return func(ctx context.Context, tableName string) (int64, bool, error) {
		if wcat != nil {
			if v, ok := wcat.StagedSequenceVal(tableName); ok {
				return v, true, nil
			}
		}
		return catalog.ReadSequenceWatermark(ctx, r, tableName)
	}
}

func (e *Engine) newMemoryAccount() *eval.MemoryAccount {
	if e.unlimitedWorkMem {
		return eval.NewUnlimitedMemoryAccount(nil)
	}
	return eval.NewMemoryAccount(e.workMemBytes, nil)
}

type lazyVirtualTableProvider struct {
	eng          *Engine
	reader       pager.PageReader
	wcat         *catalog.WriteCatalog
	selfReaderID uint64
}

var _ exec.VirtualTableProvider = (*lazyVirtualTableProvider)(nil)

func (p *lazyVirtualTableProvider) OpenVirtual(
	ctx context.Context,
	cat *catalog.Catalog,
	name string,
	cols []uint16,
) (exec.VirtualCursor, error) {
	vt := NewProvider(ProviderConfig{
		ReadSequence:        sequenceWatermarkReader(p.reader, p.wcat),
		ReadAllSequences:    allSequenceWatermarksReader(p.reader, p.wcat),
		LiveMetricsReader:   p.eng.liveTelemetryMetrics,
		StorageStatsReader:  p.eng.newStorageStatsReader(p.reader),
		ActiveReadersReader: p.eng.ActiveReaders,
		SelfReaderID:        p.selfReaderID,
		SlowQueryReader:     p.eng.SlowQueries,
	})
	return vt.OpenVirtual(ctx, cat, name, cols)
}

func (e *Engine) newExecContext(
	txReader pager.PageReader,
	cat *catalog.Catalog,
	wcat *catalog.WriteCatalog,
	params eval.Params,
) *exec.ExecContext {
	var ftsCache *ftsindex.SegmentCache
	var selfReaderID uint64
	if rtx, isReadTx := txReader.(*pager.ReadTx); isReadTx {
		ftsCache = e.ftsCache
		selfReaderID = rtx.ID()
	}
	vt := &lazyVirtualTableProvider{
		eng:          e,
		reader:       txReader,
		wcat:         wcat,
		selfReaderID: selfReaderID,
	}
	return &exec.ExecContext{
		PageReader:    txReader,
		Catalog:       cat,
		Mem:           e.newMemoryAccount(),
		Params:        params,
		VirtualTables: vt,
		Now:           e.now(),
		MaxValueBytes: e.maxValueBytes,
		FTSCache:      ftsCache,
		CollectStats:  e.collectQueryStats(),
	}
}

func (e *Engine) newStmtContext(
	rw pager.PageReadWriter,
	wcat *catalog.WriteCatalog,
	params eval.Params,
) *stmt.StmtContext {
	vt := &lazyVirtualTableProvider{
		eng:    e,
		reader: rw,
		wcat:   wcat,
	}
	return &stmt.StmtContext{
		RW:            rw,
		WCat:          wcat,
		Mem:           e.newMemoryAccount(),
		Params:        params,
		VirtualTables: vt,
		FS:            e.extFS,
		Now:           e.now(),
		MaxValueBytes: e.maxValueBytes,
		Checks:        &e.checkCache,
	}
}

func (e *Engine) newStorageStatsReader(r pager.PageReader) StorageStatsReader {
	return func(ctx context.Context, cat *catalog.Catalog) ([]StorageObjectStats, error) {
		return CollectStorageStats(ctx, r, cat, StorageStatsOptions{
			IncludeToast:  true,
			MaxValueBytes: e.maxValueBytes,
		})
	}
}
