package engine

import (
	"fmt"
	"os"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// replayWAL is the WAL replay entry point used at open. A package-level
// variable so tests can inject replay failures through fault-injecting storage.
var replayWAL = wal.Replay

// recoveredStartup carries the state a file-backed open derives from disk.
type recoveredStartup struct {
	cat              *catalog.Catalog
	provider         *sharedTableProvider
	fm               *storage.FileManager
	pool             *buffer.Pool
	walWriter        *wal.Writer
	checkpointer     *wal.Checkpointer
	header           *storage.Header0
	startTxID        uint32
	durableWatermark uint32
	filePageCount    uint32
	replayedFrames   int
}

// recoverFileDatabase opens a file-backed database: it initializes or loads
// Page 0 and the catalog, replays committed WAL frames into the base file,
// restores user tables and their index trees, and finishes with a clean
// recovery — an automatic checkpoint captures the replayed state in the base
// file, then the log is cleared. The frame sequence continues across the
// cleared log (the writer is seeded from the checkpoint watermark), so page
// stamps stay comparable and the log does not grow across sessions.
//
// Any failure refuses the open: continuing from a half-recovered state would
// present truncated tables or a stale catalog, and the WAL is left untouched
// so a later good open can retry the replay.
func recoverFileDatabase(targetPath string, metrics *telemetry.Collector) (*recoveredStartup, error) {
	cat := catalog.NewCatalog()
	provider := newSharedTableProvider(cat)

	m, err := storage.OpenFileManager(targetPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	fm := m
	pool, err := buffer.NewPool(fm, defaultBufferPoolFrames)
	if err != nil {
		_ = fm.Close()
		return nil, err
	}
	pool.SetObserver(metrics)

	pageCount, err := fm.PageCount()
	if err != nil {
		_ = fm.Close()
		return nil, err
	}
	filePageCount := uint32(pageCount)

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
		if updatedCount, cerr := fm.PageCount(); cerr == nil {
			filePageCount = uint32(updatedCount)
		}
	}

	walPath := targetPath + ".wal"
	w, err := wal.OpenWriter(walPath)
	if err != nil {
		_ = fm.Close()
		return nil, err
	}
	// The frame sequence never moves backwards across sessions: a log cleared
	// by a previous clean recovery recovers LSN 0 here, while the base file's
	// page stamps and the checkpoint watermark are ahead of it. Seeding from
	// the watermark keeps new frames strictly newer than every page the base
	// file carries, so replay after a crash applies them instead of skipping.
	w.ContinueFrom(h0.CheckpointLSN)

	// Replay WAL on startup if companion file exists. A replay write failure
	// leaves the main file partially recovered; refuse to open rather than
	// continue from a half-applied state.
	walData, err := os.ReadFile(walPath)
	if err != nil && !os.IsNotExist(err) {
		_ = w.Close()
		_ = fm.Close()
		return nil, fmt.Errorf("read wal: %w", err)
	}
	replayedFrames := 0
	if len(walData) > 0 {
		applied, err := replayWAL(walData, fm)
		if err != nil {
			_ = w.Close()
			_ = fm.Close()
			return nil, fmt.Errorf("replay wal: %w", err)
		}
		replayedFrames = applied
		loadedCat, err := catalog.LoadCatalog(fm)
		if err != nil {
			_ = w.Close()
			_ = fm.Close()
			return nil, fmt.Errorf("reload catalog after wal replay: %w", err)
		}
		cat = loadedCat
		provider = newSharedTableProvider(cat)
		if updatedCount, cerr := fm.PageCount(); cerr == nil {
			filePageCount = uint32(updatedCount)
		}
	}

	// Restore user tables whether or not the log held frames: the catalog in
	// the base file is the source of truth for what must exist.
	if err := restoreUserTables(cat, provider, pool, fm, metrics); err != nil {
		_ = w.Close()
		_ = fm.Close()
		return nil, err
	}

	// Instantiate the runtime checkpointer after user tables are loaded.
	var checkpointer *wal.Checkpointer
	var headerRef *storage.Header0
	durableWatermark := h0.NextUserPageID
	dirtySrc := &engineDirtySource{cat: cat, provider: provider, pool: pool}
	cp, err := wal.NewCheckpointer(w, fm, dirtySrc, &h0)
	if err != nil {
		_ = w.Close()
		_ = fm.Close()
		return nil, fmt.Errorf("init checkpointer: %w", err)
	}
	cp.SetRetentionSource(dirtySrc)
	checkpointer = cp
	headerRef = &h0

	// Clean recovery: capture the replayed state in the base file, then clear
	// the log. Clearing keeps the frame sequence monotonic, so the next
	// session seeds from the checkpoint watermark above.
	if checkpointer != nil {
		ran, err := checkpointer.MaybeCheckpoint(true)
		if err != nil {
			_ = w.Close()
			_ = fm.Close()
			return nil, fmt.Errorf("startup checkpoint: %w", err)
		}
		if ran {
			if err := w.Clear(); err != nil {
				_ = w.Close()
				_ = fm.Close()
				return nil, fmt.Errorf("clear wal after startup checkpoint: %w", err)
			}
		}
	}

	return &recoveredStartup{
		cat:              cat,
		provider:         provider,
		fm:               fm,
		pool:             pool,
		walWriter:        w,
		checkpointer:     checkpointer,
		header:           headerRef,
		startTxID:        startTxSessionIDOf(walData),
		durableWatermark: durableWatermark,
		filePageCount:    filePageCount,
		replayedFrames:   replayedFrames,
	}, nil
}

// startTxSessionIDOf derives the transaction ID watermark from the WAL: IDs
// must never repeat across sessions, or a committed mark from an earlier
// session would resurrect a later session's aborted frames that reused the
// same ID.
func startTxSessionIDOf(walData []byte) uint32 {
	start := uint32(1)
	if len(walData) == 0 {
		return start
	}
	if rec := wal.AnalyzeWAL(walData); rec.MaxTxID() != ^uint32(0) && rec.MaxTxID()+1 > start {
		start = rec.MaxTxID() + 1
	}
	return start
}

// restoreUserTables rebuilds the in-memory tables and index trees for every
// user table in the catalog. Heap chains are restored through the table
// package's bootstrap API — the engine orchestrates (construct, set root,
// restore, register indexes) and never wraps a slotted page itself. A chain
// read or parse failure refuses the open: continuing would present a
// truncated table whose next insert would orphan the unread pages. An index
// tree that fails to load refuses the open too: silently dropping it would
// leave unique constraints unenforced and queries scanning, hiding the damage.
// Per-slot decode failures mark the slot dead and stay skip-and-count so one
// corrupt row cannot keep the database closed.
func restoreUserTables(
	cat *catalog.Catalog,
	provider *sharedTableProvider,
	pool *buffer.Pool,
	fm *storage.FileManager,
	metrics *telemetry.Collector,
) error {
	for _, tbl := range cat.Tables() {
		if cat.IsSystemTable(tbl.TableID) {
			continue
		}
		tblCopy := tbl
		tblName := cat.TableName(&tblCopy)
		cols, _ := cat.GetColumnsByTableID(tbl.TableID)
		colNames := make([]string, len(cols))
		colMetas := make([]table.ColumnMeta, len(cols))
		for i, col := range cols {
			colCopy := col
			colNames[i] = cat.ColumnName(&colCopy)
			colMetas[i] = table.MetaFromCatalog(
				cat,
				colNames[i],
				col.TypeID,
				col.IsNullable,
				col.IsPrimary,
				col.IsAutoIncrement,
				col.Default,
				col.Check,
			)
		}
		userTbl := table.NewTableWithMeta(colNames, colMetas)
		userTbl.SetRootPageID(tbl.RootPageID)
		userTbl.SetPool(pool)

		if tbl.RootPageID > 0 {
			_, corrupt, err := userTbl.RestoreChain(tbl.RootPageID)
			if err != nil {
				return err
			}
			for range corrupt {
				metrics.RecordError()
			}
		}

		// Restore index trees by walking each chain from its head. The
		// allocator is injected after the Database exists. A corrupt or
		// unreadable tree refuses the open rather than silently dropping the
		// index: an unenforced unique constraint is worse than a failed open.
		for _, catIdx := range cat.GetIndexesByTableID(tbl.TableID) {
			if catIdx.RootPageID == 0 {
				continue
			}
			readFn := func(pageID uint32, buf []byte) error {
				return fm.ReadPage(page.ID(pageID), buf)
			}
			tree, err := index.LoadTree(catIdx.RootPageID, readFn, nil)
			if err != nil {
				return fmt.Errorf(
					"restore index %q on table %q: %w",
					cat.IndexName(&catIdx), tblName, err,
				)
			}
			idxName := cat.IndexName(&catIdx)
			userTbl.RegisterIndex(table.IndexMeta{
				Name:     idxName,
				Columns:  cat.IndexColumns(&catIdx),
				IsUnique: catIdx.IsUnique,
				IsText:   catIdx.IsText,
			}, tree)
		}

		provider.addTable(tblName, userTbl)
	}
	return nil
}
