package engine

import (
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// engineDirtySource implements wal.DirtyPageSource and wal.ReaderRetentionSource.
type engineDirtySource struct {
	cat      *catalog.Catalog
	provider *sharedTableProvider
}

func (s *engineDirtySource) RequiresWALRetention() bool {
	return false
}

func (s *engineDirtySource) DirtyPages() []page.ID {
	if s.cat == nil {
		return nil
	}
	pages := []page.ID{
		page.ID(catalog.SysTablesPageID),
		page.ID(catalog.SysColumnsPageID),
		page.ID(catalog.SysIndexesPageID),
		page.ID(catalog.SysTypesPageID),
		page.ID(catalog.SysEnumsPageID),
	}
	if s.provider != nil {
		s.provider.mu.RLock()
		for _, tbl := range s.provider.tables {
			tbl.ReadLock()
			ids := append([]page.ID(nil), tbl.HeapPageIDs()...)
			root := tbl.RootPageID()
			// Index-tree pages live only in memory until a clean Close; a
			// checkpoint must persist them too, or a crash loses the tree.
			var indexIDs []page.ID
			for _, idx := range tbl.Indexes() {
				if tree := tbl.IndexTree(idx.Name); tree != nil {
					for _, pid := range tree.PageIDs() {
						indexIDs = append(indexIDs, page.ID(pid))
					}
				}
			}
			tbl.ReadUnlock()
			if root > 0 {
				pages = append(pages, ids...)
				pages = append(pages, tbl.OverflowPageIDs()...)
				pages = append(pages, indexIDs...)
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
			match := false
			for _, hid := range tbl.HeapPageIDs() {
				if hid == id {
					match = true
					break
				}
			}
			tbl.ReadUnlock()
			if !match {
				for _, oid := range tbl.OverflowPageIDs() {
					if oid == id {
						match = true
						break
					}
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

func (s *engineDirtySource) Clear(_ []page.ID) {}
