package engine

import (
	"fmt"
	"os"
	"sync"

	"ghala.dev/internal/buffer"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
	"ghala.dev/internal/storage"
	"ghala.dev/internal/table"
	"ghala.dev/internal/telemetry"
	"ghala.dev/internal/wal"
)

// replayWAL is an optional test hook for WAL replay at open. When nil (the
// default), recovery streams the WAL file from disk via wal.ReplayFile without
// reading the entire log into memory.
var replayWAL func([]byte, storage.IO) (int, error)

// recoveredStartup carries the state a file-backed open derives from disk.
type recoveredStartup struct {
	cat              *catalog.Catalog
	provider         *sharedTableProvider
	fm               *storage.FileManager
	readIO           storage.IO
	pool             *buffer.Pool
	walWriter        *wal.Writer
	checkpointer     *wal.Checkpointer
	dirtySrc         *engineDirtySource
	header           *storage.Header0
	startTxID        uint32
	durableWatermark uint32
	filePageCount    uint32
	replayedFrames   int
	freePages        []uint32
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
func recoverFileDatabase(
	targetPath string,
	metrics *telemetry.Collector,
	poolFrames int,
) (*recoveredStartup, error) {
	cat := catalog.NewCatalog()
	provider := newSharedTableProvider(cat)

	if poolFrames <= 0 {
		poolFrames = defaultBufferPoolFrames
	}

	m, err := storage.OpenFileManager(targetPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	fm := m
	pool, err := buffer.NewPool(fm, poolFrames)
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
	rec, err := wal.RecoverWALFile(walPath)
	if err != nil {
		_ = w.Close()
		_ = fm.Close()
		return nil, fmt.Errorf("recover wal: %w", err)
	}
	startTxID := uint32(1)
	if rec.MaxTxID() != ^uint32(0) && rec.MaxTxID()+1 > startTxID {
		startTxID = rec.MaxTxID() + 1
	}
	replayedFrames := 0
	if rec.FrameCount() > 0 {
		var applied int
		if replayWAL != nil {
			walData, rerr := os.ReadFile(walPath)
			if rerr != nil {
				_ = w.Close()
				_ = fm.Close()
				return nil, fmt.Errorf("read wal: %w", rerr)
			}
			applied, err = replayWAL(walData, fm)
		} else {
			applied, err = rec.RedoFile(walPath, fm)
		}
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

	// Derive the true user-page allocation watermark across Header0, file size,
	// and all recovered live pages (including non-root heap, index split, and
	// overflow pages) before the startup checkpoint persists Header0.
	live := collectLivePages(cat, provider)
	durableWatermark := deriveNextUserPageID(h0.NextUserPageID, filePageCount, live)
	headerDirty := false
	if h0.NextUserPageID < durableWatermark {
		h0.NextUserPageID = durableWatermark
		headerDirty = true
	}
	freePages := loadFreeList(fm, h0.FreeListHead, filePageCount, live)
	reconciledHead := page.ID(0)
	if len(freePages) > 0 {
		reconciledHead = page.ID(freePages[len(freePages)-1])
	}
	if h0.FreeListHead != reconciledHead {
		h0.FreeListHead = reconciledHead
		headerDirty = true
	}

	// Instantiate the runtime checkpointer after user tables are loaded.
	var checkpointer *wal.Checkpointer
	var headerRef *storage.Header0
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
	// session seeds from the checkpoint watermark above. Skip the checkpoint
	// and WAL clear on an already-clean database open (non-empty base file, no
	// replayed or recorded frames, clean header0, and an empty WAL).
	walStat, walStatErr := os.Stat(walPath)
	walEmpty := walStatErr == nil && walStat.Size() == 0
	needStartupCheckpoint := pageCount == 0 || replayedFrames > 0 || rec.FrameCount() > 0 || headerDirty || !walEmpty
	if checkpointer != nil && needStartupCheckpoint {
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
		} else if headerDirty {
			hdrBuf := make([]byte, page.PageSize)
			if err := h0.Encode(hdrBuf); err != nil {
				_ = w.Close()
				_ = fm.Close()
				return nil, fmt.Errorf("encode reconciled header0: %w", err)
			}
			if err := fm.WritePage(0, hdrBuf); err != nil {
				_ = w.Close()
				_ = fm.Close()
				return nil, fmt.Errorf("write reconciled header0: %w", err)
			}
			if err := fm.Sync(); err != nil {
				_ = w.Close()
				_ = fm.Close()
				return nil, fmt.Errorf("sync reconciled header0: %w", err)
			}
		}
	}

	return &recoveredStartup{
		cat:              cat,
		provider:         provider,
		fm:               fm,
		readIO:           fm,
		pool:             pool,
		walWriter:        w,
		checkpointer:     checkpointer,
		dirtySrc:         dirtySrc,
		header:           headerRef,
		startTxID:        startTxID,
		durableWatermark: durableWatermark,
		filePageCount:    filePageCount,
		replayedFrames:   replayedFrames,
		freePages:        freePages,
	}, nil
}

// readOnlyOverlayIO wraps a read-only FileManager with an in-memory page map
// populated by WAL replay at open. Once sealed, every mutating IO method fails
// with ErrReadOnly and reads serve the overlay before falling back to disk.
type readOnlyOverlayIO struct {
	mu      sync.RWMutex
	base    *storage.FileManager
	baseCnt page.ID
	overlay map[page.ID][]byte
	maxPage page.ID
	sealed  bool
}

func newReadOnlyOverlayIO(base *storage.FileManager, baseCnt page.ID) *readOnlyOverlayIO {
	return &readOnlyOverlayIO{
		base:    base,
		baseCnt: baseCnt,
		overlay: make(map[page.ID][]byte),
		maxPage: baseCnt,
	}
}

func (o *readOnlyOverlayIO) seal() {
	o.mu.Lock()
	o.sealed = true
	o.mu.Unlock()
}

func (o *readOnlyOverlayIO) ReadPage(id page.ID, buf []byte) error {
	if len(buf) < page.PageSize {
		return page.ErrInvalidPageSize
	}
	o.mu.RLock()
	img, ok := o.overlay[id]
	if ok {
		copy(buf[:page.PageSize], img)
		o.mu.RUnlock()
		return nil
	}
	sparseGap := id >= o.baseCnt && id < o.maxPage
	o.mu.RUnlock()
	if sparseGap {
		clear(buf[:page.PageSize])
		return nil
	}
	return o.base.ReadPage(id, buf)
}

func (o *readOnlyOverlayIO) WritePage(id page.ID, buf []byte) error {
	if len(buf) < page.PageSize {
		return page.ErrInvalidPageSize
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sealed {
		return ErrReadOnly
	}
	cp := make([]byte, page.PageSize)
	copy(cp, buf[:page.PageSize])
	o.overlay[id] = cp
	if id < ^page.ID(0) && id+1 > o.maxPage {
		o.maxPage = id + 1
	}
	return nil
}

func (o *readOnlyOverlayIO) PageCount() (page.ID, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return max(o.baseCnt, o.maxPage), nil
}

func (o *readOnlyOverlayIO) Truncate(page.ID) error {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.sealed {
		return ErrReadOnly
	}
	return nil
}

func (o *readOnlyOverlayIO) Sync() error {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.sealed {
		return ErrReadOnly
	}
	return nil
}

func (o *readOnlyOverlayIO) Close() error {
	return nil
}

// recoverFileDatabaseReadOnly opens an existing database file read-only with a
// shared advisory lock and replays any committed WAL frames into an in-memory
// overlay without modifying or truncating either file on disk.
func recoverFileDatabaseReadOnly(
	targetPath string,
	metrics *telemetry.Collector,
	poolFrames int,
) (*recoveredStartup, error) {
	if poolFrames <= 0 {
		poolFrames = defaultBufferPoolFrames
	}

	fm, err := storage.OpenFileManagerReadOnly(targetPath)
	if err != nil {
		return nil, err
	}

	pageCount, err := fm.PageCount()
	if err != nil {
		_ = fm.Close()
		return nil, err
	}
	if pageCount == 0 {
		_ = fm.Close()
		return nil, fmt.Errorf("read header0: %w", storage.ErrShortRead)
	}

	overlay := newReadOnlyOverlayIO(fm, pageCount)

	buf0 := make([]byte, page.PageSize)
	if err := overlay.ReadPage(0, buf0); err != nil {
		_ = fm.Close()
		return nil, fmt.Errorf("read header0: %w", err)
	}
	var h0 storage.Header0
	if err := h0.Decode(buf0); err != nil {
		_ = fm.Close()
		return nil, fmt.Errorf("decode header0: %w", err)
	}

	walPath := targetPath + ".wal"
	rec, err := wal.AnalyzeWALFileReadOnly(walPath)
	if err != nil {
		_ = fm.Close()
		return nil, fmt.Errorf("recover wal read-only: %w", err)
	}

	replayedFrames := 0
	if rec.FrameCount() > 0 {
		var applied int
		if replayWAL != nil {
			walData, rerr := os.ReadFile(walPath)
			if rerr != nil {
				_ = fm.Close()
				return nil, fmt.Errorf("read wal: %w", rerr)
			}
			applied, err = replayWAL(walData, overlay)
		} else {
			applied, err = rec.RedoFile(walPath, overlay)
		}
		if err != nil {
			_ = fm.Close()
			return nil, fmt.Errorf("replay wal read-only: %w", err)
		}
		replayedFrames = applied
		if applied > 0 {
			if err := overlay.ReadPage(0, buf0); err != nil {
				_ = fm.Close()
				return nil, fmt.Errorf("reload header0 after wal replay: %w", err)
			}
			var replayedH0 storage.Header0
			if err := replayedH0.Decode(buf0); err != nil {
				_ = fm.Close()
				return nil, fmt.Errorf("decode header0 after wal replay: %w", err)
			}
			h0 = replayedH0
		}
	}
	cat, err := catalog.LoadCatalog(overlay)
	if err != nil {
		_ = fm.Close()
		return nil, fmt.Errorf("load catalog: %w", err)
	}
	provider := newSharedTableProvider(cat)

	pool, err := buffer.NewPool(overlay, poolFrames)
	if err != nil {
		_ = fm.Close()
		return nil, err
	}
	pool.SetObserver(metrics)

	if err := restoreUserTables(cat, provider, pool, overlay, metrics); err != nil {
		_ = fm.Close()
		return nil, err
	}
	// Flush any dirty frames produced during RestoreChain (e.g. corrupt row slot
	// cleanup) into the in-memory overlay map BEFORE sealing it so later
	// buffer-pool evictions never fail with ErrReadOnly and zero disk I/O runs.
	if err := pool.FlushAll(); err != nil {
		_ = fm.Close()
		return nil, err
	}
	overlay.seal()

	totalPages, err := overlay.PageCount()
	if err != nil {
		_ = fm.Close()
		return nil, err
	}

	live := collectLivePages(cat, provider)
	durableWatermark := deriveNextUserPageID(h0.NextUserPageID, uint32(totalPages), live)
	freePages := loadFreeList(overlay, h0.FreeListHead, uint32(totalPages), live)
	reconciledHead := page.ID(0)
	if len(freePages) > 0 {
		reconciledHead = page.ID(freePages[len(freePages)-1])
	}
	h0.FreeListHead = reconciledHead

	return &recoveredStartup{
		cat:              cat,
		provider:         provider,
		fm:               fm,
		readIO:           overlay,
		pool:             pool,
		header:           &h0,
		durableWatermark: durableWatermark,
		filePageCount:    uint32(totalPages),
		replayedFrames:   replayedFrames,
		freePages:        freePages,
	}, nil
}

// loadFreeList walks the persisted PageTypeFree chain starting at head and
// returns the reclaimed page IDs in LIFO pop order (head last so pop returns
// head first). Any corrupt link, live page collision, checksum failure, or
// cycle discards the broken chain so rederiveOrphans recovers all unused pages
// cleanly at the next checkpoint.
func loadFreeList(
	fm storage.IO,
	head page.ID,
	filePageCount uint32,
	live map[uint32]struct{},
) []uint32 {
	if fm == nil || head < storage.FirstUserPageID {
		return nil
	}
	var chain []uint32
	seen := make(map[page.ID]struct{})
	buf := page.GetBuffer()
	defer page.PutBuffer(buf)
	cur := head
	for cur != 0 {
		if cur < storage.FirstUserPageID || uint32(cur) >= filePageCount {
			return nil
		}
		if _, dup := seen[cur]; dup {
			return nil
		}
		if _, isLive := live[uint32(cur)]; isLive {
			return nil
		}
		seen[cur] = struct{}{}
		if err := fm.ReadPage(cur, buf[:]); err != nil {
			return nil
		}
		sp, err := page.WrapSlottedPageValue(buf[:])
		if err != nil || sp.PageType() != page.PageTypeFree || sp.VerifyChecksum() != nil {
			return nil
		}
		chain = append(chain, uint32(cur))
		cur = sp.NextPageID()
	}
	// Reverse so the head sits at the back of the slice for LIFO pop.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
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
	ioStore storage.IO,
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
				return ioStore.ReadPage(page.ID(pageID), buf)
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
