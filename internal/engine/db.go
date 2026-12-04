package engine

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"ghala.dev/internal/buffer"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
	"ghala.dev/internal/storage"
	"ghala.dev/internal/table"
	"ghala.dev/internal/telemetry"
	"ghala.dev/internal/wal"
)

var (
	registryMu sync.Mutex
	registry   = make(map[string]*Database)
)

// busyTimeoutOrDefault resolves the configured busy timeout, falling back to
// the default when unset or non-positive.
func busyTimeoutOrDefault(opts Options) time.Duration {
	if opts.BusyTimeout <= 0 {
		return defaultBusyTimeout
	}
	return opts.BusyTimeout
}

// stagedRowLimitOrDefault resolves the configured staged-row limit, falling
// back to the default when unset or non-positive.
func stagedRowLimitOrDefault(opts Options) int {
	if opts.StagedRowLimit <= 0 {
		return table.DefaultStagedRowLimit
	}
	return opts.StagedRowLimit
}

// bufferPoolFramesOrDefault resolves the initial buffer-pool capacity in frames,
// falling back to defaultBufferPoolFrames when unset or non-positive.
func bufferPoolFramesOrDefault(opts Options) int {
	if opts.BufferPoolFrames <= 0 {
		return defaultBufferPoolFrames
	}
	return opts.BufferPoolFrames
}

// maxBufferPoolFramesOrDefault resolves the configured buffer-pool growth cap,
// falling back to the default when unset or non-positive.
func maxBufferPoolFramesOrDefault(opts Options) int {
	if opts.MaxBufferPoolFrames <= 0 {
		return defaultMaxBufferPoolFrames
	}
	return opts.MaxBufferPoolFrames
}

// defaultBufferPoolFrames is the number of page frames in each database's
// buffer pool (8 MiB at 8 KiB per page).
const defaultBufferPoolFrames = 1024

// defaultMaxBufferPoolFrames is the maximum number of page frames a database's
// buffer pool may grow to (128 MiB at 8 KiB per page). The pool starts at
// defaultBufferPoolFrames and grows only when a single transaction's working set
// exceeds it, so the cap bounds memory without limiting ordinary workloads.
const defaultMaxBufferPoolFrames = 16384

// Open opens or creates a database at cleanPath.
func Open(cleanPath string) (*Database, error) {
	return GetOrCreate(cleanPath)
}

// GetOrCreate returns an existing open Database for cleanPath, or opens a new one.
func GetOrCreate(cleanPath string) (*Database, error) {
	return GetOrCreateWithOptions(cleanPath, Options{})
}

// GetOrCreateWithOptions returns an existing open Database for cleanPath, or
// opens a new one configured by opts. When the database is already open with a
// matching mode, the existing instance is returned and opts are ignored. If an
// already-open database has a different read-only mode, ErrDatabaseLocked is
// returned (callers sharing an open RW database for read-only work should use
// db.NewReadOnlySession or BeginTx with ReadOnly).
func GetOrCreateWithOptions(cleanPath string, opts Options) (*Database, error) {
	return getOrCreateWithOptions(cleanPath, opts, false)
}

// OpenSessionWithOptions opens a Session configured by opts, allowing a
// read-only driver connection in the same process to share an already-open RW
// instance via a read-only Session while rejecting RW opens against an RO
// instance with ErrDatabaseLocked.
func OpenSessionWithOptions(cleanPath string, opts Options) (*Session, error) {
	db, err := getOrCreateWithOptions(cleanPath, opts, true)
	if err != nil {
		return nil, err
	}
	var sess *Session
	if opts.ReadOnly {
		sess = db.NewReadOnlySession()
	} else {
		sess = db.NewSession()
	}
	_ = db.Release()
	return sess, nil
}

func getOrCreateWithOptions(cleanPath string, opts Options, allowROShareRW bool) (*Database, error) {
	registryMu.Lock()
	defer registryMu.Unlock()

	targetPath := cleanPath
	if cleanPath != ":memory:" {
		abs, err := filepath.Abs(cleanPath)
		if err == nil {
			targetPath = abs
		}
	}

	ephemeralRO := targetPath == ":memory:" && opts.ReadOnly
	if !ephemeralRO {
		if db, exists := registry[targetPath]; exists && !db.IsClosed() {
			if db.readOnly && !opts.ReadOnly {
				return nil, ErrDatabaseLocked
			}
			if !db.readOnly && opts.ReadOnly && !allowROShareRW {
				return nil, ErrDatabaseLocked
			}
			db.Acquire()
			return db, nil
		}
	}

	var walWriter *wal.Writer
	var fm *storage.FileManager
	var readIO storage.IO
	var checkpointer *wal.Checkpointer
	var dirtySrc *engineDirtySource
	var headerRef *storage.Header0
	var durableWatermark uint32
	var filePageCount uint32
	var startTxID uint32 = 1
	var pool *buffer.Pool
	var replayedFrames int

	metrics := telemetry.NewCollector()

	cat := catalog.NewCatalog()
	provider := newSharedTableProvider(cat)

	baseFrames := bufferPoolFramesOrDefault(opts)
	var recoveredFreePages []uint32
	if targetPath != ":memory:" {
		var rec *recoveredStartup
		var err error
		if opts.ReadOnly {
			rec, err = recoverFileDatabaseReadOnly(targetPath, metrics, baseFrames)
		} else {
			rec, err = recoverFileDatabase(targetPath, metrics, baseFrames)
		}
		if err != nil {
			return nil, err
		}
		cat = rec.cat
		provider = rec.provider
		walWriter = rec.walWriter
		fm = rec.fm
		readIO = rec.readIO
		pool = rec.pool
		checkpointer = rec.checkpointer
		dirtySrc = rec.dirtySrc
		headerRef = rec.header
		durableWatermark = rec.durableWatermark
		filePageCount = rec.filePageCount
		startTxID = rec.startTxID
		replayedFrames = rec.replayedFrames
		recoveredFreePages = rec.freePages
	}

	// In-memory databases use a RAM-backed page store so the buffer pool and
	// table code paths are identical to file-backed databases.
	if pool == nil {
		memPool, perr := buffer.NewPool(storage.NewMemIO(), baseFrames)
		if perr != nil {
			return nil, perr
		}
		pool = memPool
	}
	pool.SetObserver(metrics)
	// Let the pool grow to hold a single transaction's working set. The pool is
	// the only home for a transaction's modified pages until a checkpoint writes
	// them to the base file, so a working set larger than the initial capacity
	// would otherwise abort the apply.
	maxFrames := max(maxBufferPoolFramesOrDefault(opts), baseFrames)
	pool.SetMaxFrames(maxFrames)

	// Derive the durable page watermark across Header0, physical file size, and
	// every live page (root, heap chain, index split, and overflow), then
	// re-derive orphans left unswept by a crash. Pages below the watermark that
	// no live table or catalog entry references are registered so the next
	// checkpoint sweep reclaims them.
	live := collectLivePages(cat, provider)
	watermark := deriveNextUserPageID(durableWatermark, filePageCount, live)
	if !opts.ReadOnly && headerRef != nil && headerRef.NextUserPageID < watermark {
		headerRef.NextUserPageID = watermark
	}

	db := &Database{
		path:           targetPath,
		cat:            cat,
		provider:       provider,
		walWriter:      walWriter,
		fm:             fm,
		readIO:         readIO,
		pool:           pool,
		checkpointer:   checkpointer,
		header:         headerRef,
		nextUserPageID: watermark,
		orphans:        newOrphanRegistry(),
		metrics:        metrics,
		stmtCache:      make(map[string]cachedPipeline, 64),
		stmtListCache:  make(map[string]cachedStatements, 64),
		loweredCache:   make(map[string]cachedLowered, 64),
		planCache:      planCache{entries: make(map[planCacheKey]*planEntry, 64)},
		busyTimeout:    busyTimeoutOrDefault(opts),
		stagedRowLimit: stagedRowLimitOrDefault(opts),
		basePoolFrames: baseFrames,
		durability:     opts.Durability,
		readOnly:       opts.ReadOnly,
		commitGroup:    newCommitGroup(),
	}
	// Wire the per-database collector to the engine's observable seams: the
	// WAL writer (frames, commit and abort marks), the write gate (busy
	// timeouts), and the information_schema.telemetry virtual table.
	if walWriter != nil {
		walWriter.SetHooks(wal.WriterHooks{
			FrameAppended: metrics.RecordWALFrameWritten,
			Committed:     metrics.RecordTxCommitted,
			Aborted:       metrics.RecordTxAborted,
		})
		// The durability mode decides the barrier every commit applies to the
		// WAL. A nil barrier (the default) defers durability to the checkpoint.
		walWriter.SetCommitSync(commitSyncFor(db.durability))
		// Seed the group's watermark from the recovered writer so the first
		// commit does not re-flush frames the previous session already made
		// durable.
		db.commitGroup.durable = walWriter.DurableLSN()
	}
	metrics.RecordWALFrameReplayed(replayedFrames)
	db.gate.onBusy = metrics.RecordGateBusy
	if db.provider != nil {
		db.provider.info.SetMetrics(metrics)
	}
	// Reuse the complete live-page set collected above to recover the freelist
	// and register unswept orphans in memory (read-only instances skip write/
	// allocator wiring, so VerifyIntegrity sees the full recovered page state
	// with zero disk writes).
	if len(recoveredFreePages) > 0 {
		freeSet := make(map[uint32]struct{}, len(recoveredFreePages))
		for _, pg := range recoveredFreePages {
			if _, isLive := live[pg]; !isLive {
				db.freePages = append(db.freePages, pg)
				freeSet[pg] = struct{}{}
			}
		}
		for _, pg := range rederiveOrphans(watermark, filePageCount, live) {
			if _, isFree := freeSet[pg]; !isFree {
				db.orphans.Orphan(pg)
			}
		}
	} else {
		for _, pg := range rederiveOrphans(watermark, filePageCount, live) {
			db.orphans.Orphan(pg)
		}
	}
	if !db.readOnly {
		// Wire loaded tables, index trees, and the system catalog to the engine's
		// page allocator for heap overflow, index splits, and catalog continuation
		// pages, and wire tables to the buffer pool that backs their heap pages.
		alloc := func() (uint32, error) {
			return db.allocateUserPage(), nil
		}
		if db.cat != nil {
			db.cat.SetPageAllocator(alloc)
			db.cat.SetDeferBaseSync(opts.Durability == DurabilityProcessCrash)
		}
		if db.provider != nil {
			db.provider.mu.RLock()
			for _, tbl := range db.provider.tables {
				tbl.SetPool(pool)
				tbl.SetHeapAllocator(alloc)
				for _, idx := range tbl.Indexes() {
					if tree := tbl.IndexTree(idx.Name); tree != nil {
						tree.SetAllocator(alloc)
					}
				}
			}
			db.provider.mu.RUnlock()
		}
		// Durability tripwire: the pool must never write a page image whose WAL
		// frame is not yet fsynced. During an online backup, the durable watermark
		// is additionally clamped to the backup snapshot LSN so post-snapshot
		// mutations stay in the WAL/pool and never overwrite the base file while it
		// is being copied.
		if pool != nil && walWriter != nil {
			pool.SetDurableLSNProvider(func() uint64 {
				d := walWriter.DurableLSN()
				if db.activeBackups.Load() > 0 {
					if freeze := db.backupFreezeLSN.Load(); freeze < d {
						return freeze
					}
				}
				return d
			})
		}
	}
	db.nextTxID.Store(startTxID)
	db.connCount.Store(1)
	if checkpointer != nil {
		checkpointer.SetHeaderLock(&db.pageMu)
	}
	if dirtySrc != nil {
		dirtySrc.activeBackups = &db.activeBackups
		dirtySrc.activeTxs = &db.activeTxs
	}
	if db.checkpointer != nil {
		db.bgCheckpointCtx, db.bgCheckpointCancel = context.WithCancel(context.Background())
		db.bgCheckpointCh = make(chan struct{}, 1)
		db.bgCheckpointStop = make(chan struct{})
		db.bgCheckpointDone = make(chan struct{})
		go db.backgroundCheckpointLoop()
	}

	if !ephemeralRO {
		registry[targetPath] = db
	}
	return db, nil
}

// restoreHeapChain was relocated into the table package as Table.RestoreChain:
// startup recovery orchestrates (construct, set root, restore, register
// indexes) and the storage package owns all page surgery.

// Database represents shared database state across connections.
type Database struct {
	mu                 sync.RWMutex
	path               string
	cat                *catalog.Catalog
	provider           *sharedTableProvider
	walWriter          *wal.Writer
	fm                 *storage.FileManager
	readIO             storage.IO
	pool               *buffer.Pool
	checkpointer       *wal.Checkpointer
	bgCheckpointCh     chan struct{}
	bgCheckpointStop   chan struct{}
	bgCheckpointDone   chan struct{}
	bgCheckpointOnce   sync.Once
	bgCheckpointCtx    context.Context
	bgCheckpointCancel context.CancelFunc
	closing            atomic.Bool
	closed             bool
	readOnly           bool
	connCount          atomic.Int64
	nextTxID           atomic.Uint32

	// activeTxs counts open write transactions. While it is non-zero, the
	// checkpointer does not run: the open transaction's changes are staged in
	// its workspace, and the skip keeps a checkpoint from racing the commit's
	// apply burst.
	activeTxs atomic.Int64

	// gate implements reader exclusion: reader queries hold it shared while
	// their rows stream; writers hold it exclusively only while mutating
	// committed pages (DDL statements, autocommit applies, and a commit's
	// apply burst).
	gate writeGate

	// writerMu serializes writers: write transactions hold it from BeginTx
	// to Commit/Rollback, autocommit mutations per statement. It is what
	// keeps staging single-writer and committed state frozen while a
	// transaction's constraint checks run.
	writerMu writerLock

	// busyTimeout bounds a writer's wait for the writer mutex or the
	// apply-burst gate.
	busyTimeout time.Duration

	// stagedRowLimit caps the rows one transaction may stage.
	stagedRowLimit int

	// basePoolFrames is the configured initial buffer-pool capacity in frames.
	basePoolFrames int

	// durability is the commit barrier every commit applies to the WAL.
	durability Durability

	// commitGroup batches the WAL commit barrier across concurrent commits so
	// N concurrent small commits pay one barrier instead of N.
	commitGroup *commitGroup

	// header points at the Page 0 header whose NextUserPageID watermark the
	// checkpointer persists at every checkpoint. nil for :memory: databases.
	header *storage.Header0

	// pageMu guards the monotonic user-page allocation watermark. It never
	// rolls back with a catalog snapshot: pages allocated by a rolled-back
	// DDL are deferred to the orphan registry instead of being reused.
	pageMu         sync.Mutex
	nextUserPageID uint32
	freePages      []uint32

	// orphans tracks DDL-allocated pages awaiting checkpoint-driven sweep.
	orphans *orphanRegistry

	// Online backup snapshot freeze state: while activeBackups > 0, checkpoints
	// are deferred and pool write-backs are clamped to backupFreezeLSN so the
	// base file stays immutable during io.CopyN while writers keep committing.
	activeBackups   atomic.Int32
	backupFreezeLSN atomic.Uint64

	// metrics is this database's collector. Each open database owns an
	// independent set of counters; there is no process-global telemetry state.
	metrics *telemetry.Collector

	// stmtCache caches resolved IR pipelines keyed by query text; each entry
	// records the catalog epoch it was compiled against and is served only
	// while that epoch matches the current one, so DDL retires entries without
	// discarding the whole cache.
	stmtCacheMu sync.RWMutex
	stmtCache   map[string]cachedPipeline

	// stmtListCache mirrors stmtCache for ExecStatements inputs (DML, DDL,
	// and admin statement lists), caching parsed statements per epoch.
	stmtListCache map[string]cachedStatements

	// loweredCache caches the lowered statements for ExecStatements inputs,
	// keyed by query text, so a repeated DML statement skips semantic lowering
	// (schema resolution, expression resolution, and the fresh compilation
	// environment). Each entry records the catalog epoch it was lowered against
	// and is served only while that epoch matches.
	loweredCache map[string]cachedLowered

	// planCache reuses built physical plans (operator trees) for repeated
	// executions of the same query text within one catalog epoch, so a re-run —
	// the dominant OLTP pattern — does not repeat BuildPlan's planning and
	// operator allocation. Entries match on the bound parameters and are retired
	// by DDL. It applies only to the commit-snapshot read path.
	planCache planCache
}

// pageIO exposes the database's page I/O as a storage.IO interface, preserving a
// true nil for in-memory databases. Passing a nil *storage.FileManager directly
// into a storage.IO parameter would yield a non-nil interface holding a nil
// pointer, defeating the exec layer's nil checks and dereferencing nil on write.
func (db *Database) pageIO() storage.IO {
	if db.fm == nil {
		return nil
	}
	return db.fm
}

// commitBarrierEnabled reports whether commits apply a WAL barrier. Under
// deferred durability there is no barrier to apply or batch.
func (db *Database) commitBarrierEnabled() bool {
	return db.walWriter != nil && db.durability != DurabilityProcessCrash
}

// IsClosed reports whether the database instance is closed.
func (db *Database) IsClosed() bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.closed
}

// Acquire increments the active connection count.
func (db *Database) Acquire() {
	db.connCount.Add(1)
}

// Release decrements the active connection count and closes the database if 0.
// Holding registryMu across closeLocked ensures a concurrent GetOrCreate cannot
// observe a closing instance or race with the file lock being released.
func (db *Database) Release() error {
	registryMu.Lock()
	defer registryMu.Unlock()
	if db.connCount.Add(-1) > 0 {
		return nil
	}
	err := db.closeLocked()
	if registry[db.path] == db {
		delete(registry, db.path)
	}
	return err
}

// Close closes all database resources, WAL writer, checkpointer, and file manager.
func (db *Database) Close() error {
	registryMu.Lock()
	defer registryMu.Unlock()
	err := db.closeLocked()
	if registry[db.path] == db {
		delete(registry, db.path)
	}
	return err
}

func (db *Database) closeLocked() error {
	db.stopBackgroundCheckpointer()

	db.mu.Lock()
	defer db.mu.Unlock()

	if db.closed {
		return nil
	}
	db.closed = true

	if db.checkpointer != nil {
		// The forced checkpoint skips while a transaction is open, so shutdown
		// with an open transaction leaves committed data in the WAL for replay
		// at the next open and never persists uncommitted pages.
		_ = db.forcedCheckpoint()
		db.checkpointer.Close()
	}
	if db.walWriter != nil {
		_ = db.walWriter.Close()
	}

	// Flush heap pages and index trees of tables that still exist in the
	// catalog. A dropped table must not have its stale image written back over
	// the sweep. Read-only instances never write or sync on close.
	if !db.readOnly && db.provider != nil {
		db.provider.mu.RLock()
		for name, tbl := range db.provider.tables {
			if _, live := db.cat.GetTableByName(name); !live {
				continue
			}
			tbl.ReadLock()
			heapIDs := tbl.HeapPageIDs()
			trees := make(map[string]*index.Tree, len(tbl.Indexes()))
			for _, idx := range tbl.Indexes() {
				if tr := tbl.IndexTree(idx.Name); tr != nil {
					trees[idx.Name] = tr
				}
			}
			tbl.ReadUnlock()
			overflowIDs := tbl.OverflowPageIDs()
			if db.pool != nil {
				for _, id := range heapIDs {
					_ = db.pool.FlushPage(id)
				}
				for _, id := range overflowIDs {
					_ = db.pool.FlushPage(id)
				}
			}
			if db.fm != nil {
				for _, idx := range tbl.Indexes() {
					tree := trees[idx.Name]
					if tree == nil {
						continue
					}
					if catIdx, ok := db.cat.GetIndexByName(idx.Name); ok && catIdx.RootPageID > 0 {
						if err := tree.Flush(func(pageID uint32, buf []byte) error {
							return db.fm.WritePage(page.ID(pageID), buf)
						}); err != nil {
							db.metrics.RecordError()
						}
					}
				}
			}
		}
		db.provider.mu.RUnlock()
		if db.fm != nil {
			_ = db.fm.Sync()
		}
	}

	if db.fm != nil {
		_ = db.fm.Close()
	}

	return nil
}

// Metrics returns a point-in-time snapshot of this database's engine metrics,
// in registry order.
func (db *Database) Metrics() []telemetry.Metric {
	return db.metrics.Snapshot()
}

// currentFreeListHead returns the current head page ID of the persistent
// freelist (or 0 if empty).
func (db *Database) currentFreeListHead() page.ID {
	db.pageMu.Lock()
	defer db.pageMu.Unlock()
	if n := len(db.freePages); n > 0 {
		return page.ID(db.freePages[n-1])
	}
	return 0
}

// allocateUserPage returns a recycled free page ID if available, otherwise
// advances the durable monotonic watermark.
func (db *Database) allocateUserPage() uint32 {
	db.pageMu.Lock()

	if n := len(db.freePages); n > 0 {
		id := db.freePages[n-1]
		db.freePages = db.freePages[:n-1]
		if db.header != nil {
			if len(db.freePages) > 0 {
				db.header.FreeListHead = page.ID(db.freePages[len(db.freePages)-1])
			} else {
				db.header.FreeListHead = 0
			}
		}
		db.pageMu.Unlock()
		if db.pool != nil {
			_ = db.pool.DeletePage(page.ID(id))
		}
		return id
	}

	id := max(db.nextUserPageID, firstRootPageID)
	db.nextUserPageID = id + 1

	if db.header != nil && db.header.NextUserPageID < db.nextUserPageID {
		db.header.NextUserPageID = db.nextUserPageID
	}
	db.pageMu.Unlock()
	return id
}

// recycleFreePage returns a swept orphan page to the freelist so
// future table/heap/index/overflow allocations reuse it instead of growing the file.
func (db *Database) recycleFreePage(id uint32) {
	if id < firstRootPageID {
		return
	}
	db.pageMu.Lock()
	db.freePages = append(db.freePages, id)
	if db.header != nil {
		db.header.FreeListHead = page.ID(id)
	}
	db.pageMu.Unlock()
}

// RemoveForTest closes and cleans up a database instance from the registry.
func RemoveForTest(path string) {
	registryMu.Lock()
	targetPath := path
	if path != ":memory:" {
		if abs, err := filepath.Abs(path); err == nil {
			targetPath = abs
		}
	}
	db, ok := registry[targetPath]
	registryMu.Unlock()

	if ok && db != nil {
		_ = db.Close()
	}
	_ = os.Remove(targetPath)
	_ = os.Remove(targetPath + ".wal")
}
