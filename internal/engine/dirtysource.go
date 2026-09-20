package engine

import (
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
)

// engineDirtySource implements wal.DirtyPageSource and wal.ReaderRetentionSource.
type engineDirtySource struct {
	cat       *catalog.Catalog
	reclaimer *page.EpochReclaimer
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
	return []page.ID{
		page.ID(catalog.SysTablesPageID),
		page.ID(catalog.SysColumnsPageID),
		page.ID(catalog.SysIndexesPageID),
		page.ID(catalog.SysTypesPageID),
		page.ID(catalog.SysEnumsPageID),
	}
}

func (s *engineDirtySource) PageImage(id page.ID, dst []byte) bool {
	if s.cat == nil || id < page.ID(catalog.SysTablesPageID) || id > page.ID(catalog.SysEnumsPageID) {
		return false
	}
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

func (s *engineDirtySource) Clear(_ []page.ID) {}
