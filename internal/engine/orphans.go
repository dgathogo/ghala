package engine

import (
	"slices"
	"sync"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// firstRootPageID is the lowest page ID ever handed to a user table root.
// It matches storage.FirstUserPageID: pages below it are reserved system pages
// and are never tracked here.
const firstRootPageID uint32 = uint32(storage.FirstUserPageID)

// rederiveScanLimit caps the orphan re-derivation scan so a corrupt watermark
// cannot turn reopen into an unbounded loop. One million root pages is far
// beyond any realistic database for this engine.
const rederiveScanLimit uint32 = 1 << 20

// orphanRegistry tracks physical pages that were allocated by DDL and are no
// longer referenced by the catalog: root pages of dropped tables, and pages
// allocated by transactions that rolled back.
//
// Reclamation is deferred, never immediate: a page whose stale image may still
// exist on disk or in the WAL must not be handed to a new owner until the
// checkpoint-driven sweep has zeroed it and stamped it with a replay barrier
// (PageLSN = current WAL LSN), which makes every older committed frame for
// that page skip it during recovery replay.
type orphanRegistry struct {
	mu      sync.Mutex
	orphans map[uint32]struct{}
}

func newOrphanRegistry() *orphanRegistry {
	return &orphanRegistry{orphans: make(map[uint32]struct{})}
}

// Orphan defers reclamation of the given pages.
func (r *orphanRegistry) Orphan(ids ...uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		if id >= firstRootPageID {
			r.orphans[id] = struct{}{}
		}
	}
}

// Release removes a page from the registry; used when a transaction that
// dropped (or created) the page's owner rolls back and the page becomes
// referenced again.
func (r *orphanRegistry) Release(id uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.orphans, id)
}

// Snapshot returns the orphaned page IDs in ascending order.
func (r *orphanRegistry) Snapshot() []uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]uint32, 0, len(r.orphans))
	for id := range r.orphans {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// livePages returns every physical page a live table references: its heap
// chain pages and its index-tree pages, plus the catalog's table/index roots.
// The orphan sweep must never reclaim a page in this set. Root pages alone are
// not enough: a multi-page heap or a split index tree has non-root pages that
// the catalog does not name directly.
func (db *Database) livePages() map[uint32]struct{} {
	return collectLivePages(db.cat, db.provider)
}

func collectLivePages(cat *catalog.Catalog, provider *sharedTableProvider) map[uint32]struct{} {
	var live map[uint32]struct{}
	if cat != nil {
		live = cat.ReferencedRootPages()
		for _, id := range cat.OverflowPageIDs() {
			live[id] = struct{}{}
		}
	} else {
		live = make(map[uint32]struct{})
	}
	if provider == nil {
		return live
	}
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	for _, tbl := range provider.tables {
		tbl.ReadLock()
		for _, id := range tbl.HeapPageIDs() {
			live[uint32(id)] = struct{}{}
		}
		for _, idx := range tbl.Indexes() {
			if tree := tbl.IndexTree(idx.Name); tree != nil {
				for _, id := range tree.PageIDs() {
					live[id] = struct{}{}
				}
			}
		}
		tbl.ReadUnlock()
		// Overflow chains back large rows; they are live even though they are
		// not part of the heap chain.
		for _, id := range tbl.OverflowPageIDs() {
			live[uint32(id)] = struct{}{}
		}
	}
	return live
}

// deriveNextUserPageID computes a safe monotonic user-page allocation
// watermark above the durable Header0 watermark, the physical file's page
// count, and every live page (root, heap chain, index split, and overflow).
func deriveNextUserPageID(durableWatermark, filePageCount uint32, live map[uint32]struct{}) uint32 {
	wm := max(durableWatermark, firstRootPageID, filePageCount)
	for pg := range live {
		if pg >= wm && pg < ^uint32(0) {
			wm = pg + 1
		}
	}
	return wm
}

// sweepCandidates filters out pages the catalog still references. The sweep
// must never zero a live page; this is the belt to the rollback hooks'
// suspenders.
func sweepCandidates(orphans []uint32, referenced map[uint32]struct{}) []uint32 {
	out := make([]uint32, 0, len(orphans))
	for _, id := range orphans {
		if _, live := referenced[id]; !live {
			out = append(out, id)
		}
	}
	return out
}

// rederiveOrphans recomputes the orphan set after a crash: every page below
// the allocation watermark that the catalog does not reference is an orphan.
// This makes the sweep idempotent across crashes — a page missed because the
// process died before its sweep is re-derived and re-swept at the next
// checkpoint. The scan is bounded by the file's actual page count (pages beyond
// it do not exist) and by rederiveScanLimit, so a corrupt watermark cannot
// stall reopen or trigger a huge sweep.
func rederiveOrphans(watermark, pageCount uint32, referenced map[uint32]struct{}) []uint32 {
	if watermark <= firstRootPageID {
		return nil
	}
	limit := watermark
	if pageCount > 0 && limit > pageCount {
		limit = pageCount
	}
	if limit-firstRootPageID > rederiveScanLimit {
		limit = firstRootPageID + rederiveScanLimit
	}
	out := make([]uint32, 0, 8)
	for pg := firstRootPageID; pg < limit; pg++ {
		if _, live := referenced[pg]; !live {
			out = append(out, pg)
		}
	}
	return out
}

// sweepOrphans reclaims orphaned pages after a successful checkpoint: each
// page is rewritten as an empty slotted page stamped with the current WAL LSN,
// so no committed frame written before the sweep can ever replay onto it. A
// page whose write fails stays orphaned and is retried at the next checkpoint.
func (db *Database) sweepOrphans() {
	if db.fm == nil || db.walWriter == nil {
		return
	}
	orphans := db.orphans.Snapshot()
	if len(orphans) == 0 {
		return
	}
	candidates := sweepCandidates(orphans, db.livePages())
	if len(candidates) == 0 {
		return
	}

	lsn := db.walWriter.LSN()
	swept := 0
	for _, id := range candidates {
		prevHead := db.currentFreeListHead()
		sp := page.NewSlottedPage(page.PageTypeFree)
		sp.SetNextPageID(prevHead)
		sp.SetPageLSN(lsn)
		sp.StampChecksum()
		if err := db.fm.WritePage(page.ID(id), sp.Data()); err != nil {
			// Keep the orphan registered; the next checkpoint retries.
			db.metrics.RecordError()
			continue
		}
		if db.pool != nil {
			_ = db.pool.DeletePage(page.ID(id))
		}
		db.orphans.Release(id)
		db.recycleFreePage(id)
		swept++
	}
	if swept > 0 {
		if err := db.fm.Sync(); err != nil {
			db.metrics.RecordError()
			return
		}
		if db.header != nil {
			hdrBuf := make([]byte, page.PageSize)
			db.pageMu.Lock()
			hdrCopy := *db.header
			db.pageMu.Unlock()
			if err := hdrCopy.Encode(hdrBuf); err == nil {
				if err := db.fm.WritePage(0, hdrBuf); err == nil {
					_ = db.fm.Sync()
				}
			}
		}
	}
}
