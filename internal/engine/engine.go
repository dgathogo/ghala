package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/epoch"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
	"github.com/dgathogo/zenithdb/internal/wal"
)

var (
	registryMu sync.Mutex
	registry   = make(map[string]*Database)
)

// replayWAL is the WAL replay entry point used at open. A package-level
// variable so tests can inject replay failures through fault-injecting storage.
var replayWAL = wal.Replay

// busyTimeoutOrDefault resolves the configured busy timeout, falling back to
// the default when unset or non-positive.
func busyTimeoutOrDefault(opts Options) time.Duration {
	if opts.BusyTimeout <= 0 {
		return defaultBusyTimeout
	}
	return opts.BusyTimeout
}

// defaultBufferPoolFrames is the number of page frames in each database's
// buffer pool (8 MiB at 8 KiB per page).
const defaultBufferPoolFrames = 1024

// Open opens or creates a database at cleanPath.
func Open(cleanPath string) (*Database, error) {
	return GetOrCreate(cleanPath)
}

// GetOrCreate returns an existing open Database for cleanPath, or opens a new one.
func GetOrCreate(cleanPath string) (*Database, error) {
	return GetOrCreateWithOptions(cleanPath, Options{})
}

// GetOrCreateWithOptions returns an existing open Database for cleanPath, or
// opens a new one configured by opts. When the database is already open the
// existing instance is returned and opts are ignored: the first opener's
// configuration wins for the lifetime of the instance.
func GetOrCreateWithOptions(cleanPath string, opts Options) (*Database, error) {
	registryMu.Lock()
	defer registryMu.Unlock()

	targetPath := cleanPath
	if cleanPath != ":memory:" {
		abs, err := filepath.Abs(cleanPath)
		if err == nil {
			targetPath = abs
		}
	}

	if db, exists := registry[targetPath]; exists && !db.IsClosed() {
		db.Acquire()
		return db, nil
	}

	cat := catalog.NewCatalog()
	provider := newSharedTableProvider(cat)

	var walWriter *wal.Writer
	var fm *storage.FileManager
	var checkpointer *wal.Checkpointer
	var headerRef *storage.Header0
	var durableWatermark uint32
	var filePageCount uint32
	var startTxID uint32 = 1
	var pool *buffer.Pool

	if targetPath != ":memory:" {
		m, err := storage.OpenFileManager(targetPath, os.O_CREATE|os.O_RDWR)
		if err != nil {
			return nil, err
		}
		fm = m
		pool, err = buffer.NewPool(fm, defaultBufferPoolFrames)
		if err != nil {
			_ = fm.Close()
			return nil, err
		}

		pageCount, err := fm.PageCount()
		if err != nil {
			_ = fm.Close()
			return nil, err
		}
		filePageCount = uint32(pageCount)

		h0 := storage.NewDefaultHeader0()
		if pageCount == 0 {
			// Initialize Page 0
			buf0 := make([]byte, page.PageSize)
			if err := h0.Encode(buf0); err != nil {
				_ = fm.Close()
				return nil, err
			}
			if err := fm.WritePage(0, buf0); err != nil {
				_ = fm.Close()
				return nil, err
			}
			// Save bootstrap catalog
			if err := cat.Save(fm); err != nil {
				_ = fm.Close()
				return nil, err
			}
		} else {
			// Existing database: load catalog from the system catalog pages
			buf0 := make([]byte, page.PageSize)
			if err := fm.ReadPage(0, buf0); err != nil {
				_ = fm.Close()
				return nil, fmt.Errorf("read header0: %w", err)
			}
			var decodedH0 storage.Header0
			if err := decodedH0.Decode(buf0); err != nil {
				_ = fm.Close()
				return nil, fmt.Errorf("decode header0: %w", err)
			}
			h0 = decodedH0

			loadedCat, err := catalog.LoadCatalog(fm)
			if err != nil {
				_ = fm.Close()
				return nil, fmt.Errorf("load catalog: %w", err)
			}
			cat = loadedCat
			provider = newSharedTableProvider(cat)
		}

		walPath := targetPath + ".wal"
		var startTxSessionID uint32 = 1
		w, err := wal.OpenWriter(walPath)
		if err == nil {
			walWriter = w
			// Replay WAL on startup if companion file exists. A replay write
			// failure leaves the main file partially recovered; refuse to open
			// rather than continue from a half-applied state.
			walData, err := os.ReadFile(walPath)
			if err == nil && len(walData) > 0 {
				// The transaction ID watermark derives from the WAL itself: IDs
				// must never repeat across sessions, or a committed mark from an
				// earlier session would resurrect a later session's aborted
				// frames that reused the same ID.
				if rec := wal.AnalyzeWAL(
					walData,
				); rec.MaxTxID() != ^uint32(0) &&
					rec.MaxTxID()+1 > startTxSessionID {
					startTxSessionID = rec.MaxTxID() + 1
				}
				if _, err := replayWAL(walData, fm); err != nil {
					_ = w.Close()
					_ = fm.Close()
					return nil, fmt.Errorf("replay wal: %w", err)
				}
				loadedCat, err := catalog.LoadCatalog(fm)
				if err != nil {
					_ = w.Close()
					_ = fm.Close()
					return nil, fmt.Errorf("reload catalog after wal replay: %w", err)
				}
				cat = loadedCat
				provider = newSharedTableProvider(cat)
			}

			// Restore existing user tables into provider
			for _, tbl := range cat.Tables() {
				if !cat.IsSystemTable(tbl.TableID) {
					tblCopy := tbl
					tblName := cat.TableName(&tblCopy)
					cols, _ := cat.GetColumnsByTableID(tbl.TableID)
					colNames := make([]string, len(cols))
					colMetas := make([]table.ColumnMeta, len(cols))
					compFieldsList := make([][]catalog.CompositeField, len(cols))
					for i, col := range cols {
						colCopy := col
						colNames[i] = cat.ColumnName(&colCopy)
						var enumValues []string
						if et, ok := cat.GetEnumTypeByID(col.TypeID); ok {
							enumValues = et.Values
						}
						var compFields []catalog.CompositeField
						if ct, ok := cat.GetCompositeTypeByID(col.TypeID); ok {
							compFields = ct.Fields
						}
						compFieldsList[i] = compFields
						colMetas[i] = table.ColumnMeta{
							Name:            colNames[i],
							TypeID:          col.TypeID,
							IsNullable:      col.IsNullable,
							IsPrimary:       col.IsPrimary,
							EnumValues:      enumValues,
							CompositeFields: compFields,
						}
					}
					userTbl := table.NewTableWithMeta(colNames, colMetas)
					userTbl.SetRootPageID(tbl.RootPageID)
					userTbl.SetPool(pool)

					// Restore the heap page chain from the root. The pages are loaded
					// lazily from the buffer pool; restore walks the chain once to
					// register its page IDs and to validate each slot. A chain read or
					// parse failure refuses the open: continuing would present a
					// truncated table whose next insert would orphan the unread pages.
					// Per-slot decode failures mark the slot dead and stay
					// skip-and-count so one corrupt row cannot keep the database
					// closed.
					if tbl.RootPageID > 0 {
						_, corrupt, rerr := userTbl.RestoreChain(tbl.RootPageID)
						if rerr != nil {
							_ = w.Close()
							_ = fm.Close()
							return nil, rerr
						}
						for range corrupt {
							telemetry.Default.RecordError()
						}
					}

					// Restore index trees by walking each chain from its head.
					// The allocator is injected after the Database exists.
					for _, catIdx := range cat.GetIndexesByTableID(tbl.TableID) {
						if catIdx.RootPageID == 0 {
							continue
						}
						readFn := func(pageID uint32, buf []byte) error {
							return fm.ReadPage(page.ID(pageID), buf)
						}
						tree, err := index.LoadTree(catIdx.RootPageID, readFn, nil)
						if err != nil {
							continue
						}
						idxName := cat.IndexName(&catIdx)
						userTbl.RegisterIndex(table.IndexMeta{
							Name:     idxName,
							Column:   cat.IndexColumn(&catIdx),
							IsUnique: catIdx.IsUnique,
						}, tree)
					}

					provider.addTable(tblName, userTbl)
				}
			}

			// Instantiate runtime checkpointer after user tables are loaded
			reclaimer := epoch.NewReclaimer(64)
			dirtySrc := &engineDirtySource{cat: cat, reclaimer: reclaimer, provider: provider}
			cp, err := wal.NewCheckpointer(walWriter, fm, dirtySrc, &h0)
			if err == nil {
				cp.SetRetentionSource(dirtySrc)
				checkpointer = cp
			}
			headerRef = &h0
			durableWatermark = h0.NextUserPageID
			startTxID = startTxSessionID
		}
	}

	// In-memory databases use a RAM-backed page store so the buffer pool and
	// table code paths are identical to file-backed databases.
	if pool == nil {
		memPool, perr := buffer.NewPool(storage.NewMemIO(), defaultBufferPoolFrames)
		if perr != nil {
			return nil, perr
		}
		pool = memPool
	}

	// Derive the durable page watermark and re-derive orphans left unswept by
	// a crash. Pages below the watermark that the catalog no longer references
	// are registered so the next checkpoint sweep reclaims them; the sweep is
	// idempotent, so a page swept before the crash is simply not re-derived.
	referenced := cat.ReferencedRootPages()
	watermark := durableWatermark
	if watermark < firstRootPageID {
		watermark = firstRootPageID
	}
	for pg := range referenced {
		if pg >= watermark && pg < ^uint32(0) {
			watermark = pg + 1
		}
	}

	db := &Database{
		path:           targetPath,
		cat:            cat,
		provider:       provider,
		walWriter:      walWriter,
		fm:             fm,
		pool:           pool,
		checkpointer:   checkpointer,
		header:         headerRef,
		nextUserPageID: watermark,
		orphans:        newOrphanRegistry(),
		stmtCache:      make(map[string]*prql.Pipeline, 64),
		stmtListCache:  make(map[string][]prql.ParsedStatement, 64),
		busyTimeout:    busyTimeoutOrDefault(opts),
	}
	for _, pg := range rederiveOrphans(watermark, filePageCount, referenced) {
		db.orphans.Orphan(pg)
	}
	// Wire loaded tables and index trees to the engine's page allocator for
	// heap overflow and index splits, and to the buffer pool that backs their
	// heap pages.
	if db.provider != nil {
		alloc := func() (uint32, error) {
			return db.allocateUserPage(), nil
		}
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
	// frame is not yet fsynced. With the gate active, a flush or eviction of an
	// undurable page fails loudly instead of silently persisting uncommitted
	// rows.
	if pool != nil && walWriter != nil {
		pool.SetDurableLSNProvider(walWriter.DurableLSN)
	}
	db.nextTxID.Store(startTxID)
	db.connCount.Store(1)

	registry[targetPath] = db
	return db, nil
}

// restoreHeapChain was relocated into the table package as Table.RestoreChain:
// startup recovery orchestrates (construct, set root, restore, register
// indexes) and the storage package owns all page surgery.

// Database represents shared database state across connections.
type Database struct {
	mu           sync.RWMutex
	path         string
	cat          *catalog.Catalog
	provider     *sharedTableProvider
	walWriter    *wal.Writer
	fm           *storage.FileManager
	pool         *buffer.Pool
	checkpointer *wal.Checkpointer
	closed       bool
	connCount    atomic.Int64
	nextTxID     atomic.Uint32

	// activeTxs counts open write transactions. While it is non-zero, the
	// checkpointer must not run: a checkpoint copies live pool images, and a
	// page mutated by the open transaction holds uncommitted rows.
	activeTxs atomic.Int64

	// gate implements single-writer multi-reader concurrency: write
	// transactions and autocommit mutations hold it exclusively for their
	// duration; reader queries hold it shared while their rows stream.
	gate writeGate

	// busyTimeout bounds a writer's wait for the gate.
	busyTimeout time.Duration

	// header points at the Page 0 header whose NextUserPageID watermark the
	// checkpointer persists at every checkpoint. nil for :memory: databases.
	header *storage.Header0

	// pageMu guards the monotonic user-page allocation watermark. It never
	// rolls back with a catalog snapshot: pages allocated by a rolled-back
	// DDL are deferred to the orphan registry instead of being reused.
	pageMu         sync.Mutex
	nextUserPageID uint32

	// orphans tracks DDL-allocated pages awaiting checkpoint-driven sweep.
	orphans *orphanRegistry

	// stmtCache caches resolved IR pipelines keyed by query text, avoiding
	// repeated lexing, parsing, and semantic resolution for hot queries. The
	// cache is invalidated whenever the catalog epoch advances.
	stmtCacheMu sync.RWMutex
	stmtCache   map[string]*prql.Pipeline

	// stmtListCache mirrors stmtCache for ExecStatements inputs (DML, DDL,
	// and admin statement lists), caching parsed statements.
	stmtListCache map[string][]prql.ParsedStatement

	cachedCatalogEpoch uint64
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
func (db *Database) Release() error {
	if db.connCount.Add(-1) <= 0 {
		return db.Close()
	}
	return nil
}

// Close closes all database resources, WAL writer, checkpointer, and file manager.
func (db *Database) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if db.closed {
		return nil
	}
	db.closed = true

	if db.checkpointer != nil {
		if db.activeTxs.Load() > 0 {
			// Shutdown with an open transaction: skip the checkpoint so
			// uncommitted pages never reach the base file. Committed data
			// remains in the WAL for replay at the next open.
			db.checkpointer.Close()
		} else {
			if ran, _ := db.checkpointer.MaybeCheckpoint(true); ran {
				db.sweepOrphans()
			}
			db.checkpointer.Close()
		}
	}
	if db.walWriter != nil {
		_ = db.walWriter.Close()
	}

	// Flush heap pages and index trees of tables that still exist in the
	// catalog. A dropped table must not have its stale image written back over
	// the sweep.
	if db.provider != nil {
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
			if db.pool != nil {
				for _, id := range heapIDs {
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
							telemetry.Default.RecordError()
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

	registryMu.Lock()
	delete(registry, db.path)
	registryMu.Unlock()

	return nil
}

// Snapshot returns a point-in-time snapshot of engine metrics.
func (db *Database) Snapshot() telemetry.Snapshot {
	return telemetry.Default.Snapshot()
}

// ResetTelemetry zeroes all metrics counters and gauges.
func (db *Database) ResetTelemetry() {
	telemetry.Default.Reset()
}

// BeginTx creates a new transaction session in the engine. The transaction
// holds the database's exclusive write gate until Commit or Rollback, so at
// most one write transaction is active at a time; a caller whose wait exceeds
// the busy timeout receives ErrDatabaseBusy.
func (db *Database) BeginTx(ctx context.Context) (*Tx, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	release, err := db.gate.acquireWrite(db.busyTimeout)
	if err != nil {
		return nil, err
	}

	txID := db.nextTxID.Add(1)
	tx, err := db.beginTxWithID(txID)
	if err != nil {
		release()
		return nil, err
	}
	return tx, nil
}

// allocateUserPage returns the next user root page ID from the durable
// monotonic watermark. The watermark advances even when the allocating DDL
// later rolls back — the abandoned page is deferred to the orphan registry
// for the checkpoint sweep instead of being reused.
func (db *Database) allocateUserPage() uint32 {
	db.pageMu.Lock()
	defer db.pageMu.Unlock()

	id := db.nextUserPageID
	if id < firstRootPageID {
		id = firstRootPageID
	}
	db.nextUserPageID = id + 1

	if db.header != nil && db.header.NextUserPageID < db.nextUserPageID {
		db.header.NextUserPageID = db.nextUserPageID
	}
	return id
}

// maybeCheckpointSweep runs a possibly-forced checkpoint and, when one
// actually executed, reclaims orphaned pages. Sweeping only after a real
// checkpoint keeps the replay barrier (PageLSN stamp) consistent with the
// persisted CheckpointLSN.
func (db *Database) maybeCheckpointSweep(force bool) {
	if db.checkpointer == nil {
		return
	}
	if db.activeTxs.Load() > 0 {
		// An open transaction's pages hold uncommitted rows; a checkpoint
		// copies live pool images and would persist them. Skip; the next
		// sweep after the transaction closes runs instead.
		return
	}
	if ran, _ := db.checkpointer.MaybeCheckpoint(force); ran {
		db.sweepOrphans()
	}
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
