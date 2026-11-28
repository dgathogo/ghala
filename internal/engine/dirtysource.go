package engine

import (
	"slices"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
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
	cat      *catalog.Catalog
	provider *sharedTableProvider
	pool     *buffer.Pool
}

func (s *engineDirtySource) RequiresWALRetention() bool {
	return false
}

func (s *engineDirtySource) DirtyPages() []page.ID {
	if s.cat == nil {
		return nil
	}
	// The catalog is five pages and changes only on DDL; writing it every
	// checkpoint is cheaper than tracking its dirtiness.
	pages := []page.ID{
		page.ID(catalog.SysTablesPageID),
		page.ID(catalog.SysColumnsPageID),
		page.ID(catalog.SysIndexesPageID),
		page.ID(catalog.SysTypesPageID),
		page.ID(catalog.SysEnumsPageID),
	}
	if s.pool != nil {
		pages = append(pages, s.pool.DirtyPageIDs()...)
	}
	if s.provider != nil {
		s.provider.mu.RLock()
		for _, tbl := range s.provider.tables {
			tbl.ReadLock()
			for _, idx := range tbl.Indexes() {
				if tree := tbl.IndexTree(idx.Name); tree != nil {
					for _, pid := range tree.CheckpointDirtyPageIDs() {
						pages = append(pages, page.ID(pid))
					}
				}
			}
			tbl.ReadUnlock()
		}
		s.provider.mu.RUnlock()
	}
	return pages
}

func (s *engineDirtySource) PageImage(id page.ID, dst []byte) bool {
	if s.cat == nil {
		return false
	}
	// Catalog pages: serialize from the in-memory catalog.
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
	// User table heap pages: copy the live page image from the buffer pool.
	if s.provider != nil {
		s.provider.mu.RLock()
		defer s.provider.mu.RUnlock()
		for _, tbl := range s.provider.tables {
			tbl.ReadLock()
			match := slices.Contains(tbl.HeapPageIDs(), id)
			tbl.ReadUnlock()
			if !match {
				if slices.Contains(tbl.OverflowPageIDs(), id) {
					match = true
				}
			}
			if match {
				img, err := tbl.PageImage(id)
				if err != nil {
					return false
				}
				copy(dst, img)
				return true
			}
			// Index-tree pages: encode from the in-memory tree.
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
func (s *engineDirtySource) ClearUpTo(ids []page.ID, maxLSN uint32) {
	if s.pool != nil {
		s.pool.MarkCleanUpTo(ids, maxLSN)
	}
	s.clearIndexDirty()
}

func (s *engineDirtySource) clearIndexDirty() {
	if s.provider != nil {
		s.provider.mu.RLock()
		defer s.provider.mu.RUnlock()
		for _, tbl := range s.provider.tables {
			tbl.WriteLock()
			for _, idx := range tbl.Indexes() {
				if tree := tbl.IndexTree(idx.Name); tree != nil {
					tree.ClearCheckpointDirty()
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
