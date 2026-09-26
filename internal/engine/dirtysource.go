package engine

import (
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
)

// engineDirtySource implements wal.DirtyPageSource and wal.ReaderRetentionSource.
type engineDirtySource struct {
	cat       *catalog.Catalog
	reclaimer *page.EpochReclaimer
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
			if tbl.Page != nil && tbl.RootPageID > 0 {
				pages = append(pages, page.ID(tbl.RootPageID))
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
	// User table heap pages: copy the live slotted page image.
	if s.provider != nil {
		s.provider.mu.RLock()
		defer s.provider.mu.RUnlock()
		for _, tbl := range s.provider.tables {
			if tbl.RootPageID == uint32(id) && tbl.Page != nil {
				copy(dst, tbl.Page.Data())
				return true
			}
		}
	}
	return false
}

func (s *engineDirtySource) Clear(_ []page.ID) {}
