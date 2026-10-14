package engine

import (
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/epoch"
	"github.com/dgathogo/zenithdb/internal/page"
)

// engineDirtySource implements wal.DirtyPageSource and wal.ReaderRetentionSource.
type engineDirtySource struct {
	cat       *catalog.Catalog
	reclaimer *epoch.Reclaimer
	provider  *sharedTableProvider
}

func (s *engineDirtySource) RequiresWALRetention() bool {
	if s.reclaimer != nil {
		return s.reclaimer.MinActiveEpoch() < s.reclaimer.CurrentEpoch()
	}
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
			heapIDs := make([]uint32, len(tbl.HeapIDs))
			copy(heapIDs, tbl.HeapIDs)
			root := tbl.RootPageID
			tbl.ReadUnlock()
			if root > 0 {
				for _, id := range heapIDs {
					pages = append(pages, page.ID(id))
				}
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
	// User table heap pages: copy the live slotted page image under the
	// table's read lock so concurrent inserts cannot mutate it mid-copy.
	if s.provider != nil {
		s.provider.mu.RLock()
		defer s.provider.mu.RUnlock()
		for _, tbl := range s.provider.tables {
			tbl.ReadLock()
			var data []byte
			match := false
			for i, hid := range tbl.HeapIDs {
				if hid == uint32(id) && i < len(tbl.Heaps) && tbl.Heaps[i] != nil {
					match = true
					data = tbl.Heaps[i].Data()
					break
				}
			}
			tbl.ReadUnlock()
			if match {
				copy(dst, data)
				return true
			}
		}
	}
	return false
}

func (s *engineDirtySource) Clear(_ []page.ID) {}
