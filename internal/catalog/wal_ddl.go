package catalog

import (
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// LogPagesDDL routes catalog page mutations through the WAL. It is the
// single implementation of the catalog DDL durability protocol:
//
//  1. Serializes the in-memory catalog descriptors into sys pages.
//  2. Appends one Page Write frame (wal.FrameTypePageWrite) per requested page.
//  3. Stamps each page's replay-barrier LSN from its frame.
//  4. Appends a Commit Mark (wal.FrameTypeCommitMark) and fsyncs the WAL for durability.
//  5. Opportunistically flushes the framed pages to main database storage if io is non-nil.
//
// All frames precede the commit mark, so recovery either applies the whole
// statement or none of it.
func (c *Catalog) LogPagesDDL(w *wal.Writer, io storage.IO, txID uint32, pageIDs ...uint32) error {
	pages, err := c.SerializePages()
	if err != nil {
		return err
	}

	for _, id := range pageIDs {
		p := pages[id]
		lsn, err := w.AppendPageWrite(txID, page.ID(id), p.Data())
		if err != nil {
			return err
		}
		p.SetPageLSN(lsn)
	}

	if err := w.Commit(txID); err != nil {
		return err
	}

	if io != nil {
		for _, id := range pageIDs {
			_ = io.WritePage(page.ID(id), pages[id].Data())
		}
		_ = io.Sync()
	}
	return nil
}

// AddTableDDL registers a user table and routes the catalog mutation through
// the WAL via LogPagesDDL.
func (c *Catalog) AddTableDDL(
	w *wal.Writer,
	io storage.IO,
	txID uint32,
	name string,
	rootPageID uint32,
	cols []ColumnDef,
) (*TableSchema, error) {
	tbl, err := c.AddTable(name, rootPageID, cols)
	if err != nil {
		return nil, err
	}
	if err := c.LogPagesDDL(w, io, txID, SysTablesPageID, SysColumnsPageID); err != nil {
		return nil, err
	}
	return tbl, nil
}
