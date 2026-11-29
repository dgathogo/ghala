package engine

import (
	"slices"
	"sync/atomic"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// engineDirtySource implements wal.DirtyPageSource and wal.ReaderRetentionSource.
//
// It reports only the pages changed since the last checkpoint: the buffer
// pool's dirty frames (heap and overflow pages), each index tree's
// checkpoint-dirty pages, and the catalog pages. Reporting every live page
// instead made each checkpoint rewrite the whole database, so a small write
// that happened to land near a checkpoint paid for the entire file.
type engineDirtySource struct {
	cat           *catalog.Catalog
	provider      *sharedTableProvider
	pool          *buffer.Pool
	activeBackups *atomic.Int32
	activeTxs     *atomic.Int64

	// Per-checkpoint caches built in DirtyPages and cleared in Clear/ClearUpTo
	// so PageImage serves each dirty page in O(1) instead of rescanning all
	// tables and re-serializing all 5 catalog pages per dirty page.
	catSnap   map[uint32]*page.SlottedPage
	heapOwner map[page.ID]*table.Table
	idxOwner  map[page.ID]*table.Table
	treeGens  map[*index.Tree]uint64
}

func (s *engineDirtySource) RequiresWALRetention() bool {
	if s.activeBackups != nil && s.activeBackups.Load() > 0 {
		return true
	}
	if s.activeTxs != nil && s.activeTxs.Load() > 0 {
		return true
	}
	return false
}

func (s *engineDirtySource) DirtyPages() []page.ID {
	if s.cat == nil {
		return nil
	}
	s.catSnap, _ = s.cat.SerializePages()
	s.heapOwner = make(map[page.ID]*table.Table)
	s.idxOwner = make(map[page.ID]*table.Table)
	s.treeGens = make(map[*index.Tree]uint64)

	// The catalog is five root pages plus any chained continuation pages.
	pages := make([]page.ID, 0, len(s.catSnap))
	for pid := range s.catSnap {
		pages = append(pages, page.ID(pid))
	}
	slices.Sort(pages)
	if s.pool != nil {
		pages = append(pages, s.pool.DirtyPageIDs()...)
	}
	if s.provider != nil {
		s.provider.mu.RLock()
		for _, tbl := range s.provider.tables {
			tbl.ReadLock()
			for _, pid := range tbl.HeapPageIDs() {
				s.heapOwner[pid] = tbl
			}
			for _, idx := range tbl.Indexes() {
				if tree := tbl.IndexTree(idx.Name); tree != nil {
					s.treeGens[tree] = tree.CheckpointDirtyGen()
					for _, pid := range tree.CheckpointDirtyPageIDs() {
						id := page.ID(pid)
						pages = append(pages, id)
						s.idxOwner[id] = tbl
					}
				}
			}
			tbl.ReadUnlock()
			for _, pid := range tbl.OverflowPageIDs() {
				s.heapOwner[pid] = tbl
			}
		}
		s.provider.mu.RUnlock()
	}
	return pages
}

func (s *engineDirtySource) PageImage(id page.ID, dst []byte) bool {
	if s.cat == nil {
		return false
	}
	// Catalog pages (root or chained continuation): serve from the checkpoint's
	// serialized snapshot.
	if s.catSnap != nil {
		if sp, ok := s.catSnap[uint32(id)]; ok {
			copy(dst, sp.Data())
			return true
		}
	}
	if id >= page.ID(catalog.SysTablesPageID) && id <= page.ID(catalog.SysEnumsPageID) {
		serialized, err := s.cat.SerializePages()
		if err != nil {
			return false
		}
		sp, ok := serialized[uint32(id)]
		if !ok {
			return false
		}
		copy(dst, sp.Data())
		return true
	}
	if tbl, ok := s.heapOwner[id]; ok {
		img, err := tbl.PageImage(id)
		if err != nil {
			return false
		}
		copy(dst, img)
		return true
	}
	if tbl, ok := s.idxOwner[id]; ok {
		return indexPageImage(tbl, id, dst)
	}
	// Fallback for direct PageImage callers that did not invoke DirtyPages first.
	if s.provider != nil {
		s.provider.mu.RLock()
		defer s.provider.mu.RUnlock()
		for _, tbl := range s.provider.tables {
			tbl.ReadLock()
			match := slices.Contains(tbl.HeapPageIDs(), id)
			tbl.ReadUnlock()
			if !match && slices.Contains(tbl.OverflowPageIDs(), id) {
				match = true
			}
			if match {
				img, err := tbl.PageImage(id)
				if err != nil {
					return false
				}
				copy(dst, img)
				return true
			}
			if indexPageImage(tbl, id, dst) {
				return true
			}
		}
	}
	return false
}

// Clear drops the flushed pages from the dirty sets: the pool's dirty flags and
// each index tree's checkpoint-dirty set. It runs after the checkpoint has
// written the images and synced the base file, so the pages no longer need a
// write-back. The checkpoint holds the writer lock (or db.mu), so no writer can
// re-dirty a page between DirtyPages and Clear.
func (s *engineDirtySource) Clear(ids []page.ID) {
	if s.pool != nil {
		s.pool.MarkClean(ids)
	}
	s.clearIndexDirty()
}

// ClearUpTo marks only pool frames whose LSN is at most maxLSN as clean,
// preserving any frame re-dirtied after the checkpoint snapshot.
func (s *engineDirtySource) ClearUpTo(ids []page.ID, maxLSN uint64) {
	if s.pool != nil {
		s.pool.MarkCleanUpTo(ids, maxLSN)
	}
	s.clearIndexDirty()
}

func (s *engineDirtySource) clearIndexDirty() {
	s.catSnap = nil
	s.heapOwner = nil
	s.idxOwner = nil
	gens := s.treeGens
	s.treeGens = nil
	if s.provider != nil {
		s.provider.mu.RLock()
		defer s.provider.mu.RUnlock()
		for _, tbl := range s.provider.tables {
			tbl.WriteLock()
			for _, idx := range tbl.Indexes() {
				if tree := tbl.IndexTree(idx.Name); tree != nil {
					if gens == nil {
						tree.ClearCheckpointDirty()
					} else if gen, ok := gens[tree]; ok {
						tree.ClearCheckpointDirtyIfGen(gen)
					}
				}
			}
			tbl.WriteUnlock()
		}
	}
}

// indexPageImage encodes the index-tree page id owned by tbl into dst. It
// reports false when no tree on tbl owns id. The tree is read under the table's
// read lock, matching how livePages and DirtyPages walk it.
func indexPageImage(tbl *table.Table, id page.ID, dst []byte) bool {
	tbl.ReadLock()
	defer tbl.ReadUnlock()
	for _, idx := range tbl.Indexes() {
		tree := tbl.IndexTree(idx.Name)
		if tree == nil {
			continue
		}
		if tree.PageImage(uint32(id), dst) {
			return true
		}
	}
	return false
}
