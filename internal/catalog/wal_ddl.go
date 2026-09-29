package catalog

import (
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// AddTableDDL registers a user table and routes all catalog mutations through the WAL.
//
// Protocol:
//  1. Mutates in-memory catalog descriptors.
//  2. Serializes modified catalog heap pages (Page 2 sys_tables, Page 3 sys_columns).
//  3. Appends Page Write frames (Type 1) to the WAL.
//  4. Appends a Commit Mark (Type 3) and fsyncs the WAL for durability — unless
//     deferCommit is set, in which case the enclosing transaction's own Commit/Rollback
//     writes the terminal mark and in-place page flushes are deferred with it.
//  5. Opportunistically flushes modified pages to main database storage if io is non-nil.
func (c *Catalog) AddTableDDL(
	w *wal.Writer,
	io storage.IO,
	txID uint32,
	name string,
	rootPageID uint32,
	cols []ColumnDef,
	deferCommit bool,
) (*TableSchema, error) {
	tbl, err := c.AddTable(name, rootPageID, cols)
	if err != nil {
		return nil, err
	}

	pages, err := c.SerializePages()
	if err != nil {
		return nil, err
	}

	// Write Page 2 (sys_tables) frame to WAL
	p2 := pages[SysTablesPageID]
	frame2 := wal.NewFrame(0, txID, page.ID(SysTablesPageID), wal.FrameTypePageWrite, page.PageSize)
	lsn2, err := w.AppendFrame(frame2, p2.Data())
	if err != nil {
		return nil, err
	}
	p2.SetPageLSN(lsn2)

	// Write Page 3 (sys_columns) frame to WAL
	p3 := pages[SysColumnsPageID]
	frame3 := wal.NewFrame(0, txID, page.ID(SysColumnsPageID), wal.FrameTypePageWrite, page.PageSize)
	lsn3, err := w.AppendFrame(frame3, p3.Data())
	if err != nil {
		return nil, err
	}
	p3.SetPageLSN(lsn3)

	// Inside an explicit transaction the terminal commit mark and in-place
	// flushes belong to the transaction's own Commit/Rollback.
	if deferCommit {
		return tbl, nil
	}

	// Commit transaction with fsync in WAL
	if err := w.Commit(txID); err != nil {
		return nil, err
	}

	// If main database storage is provided, flush pages to disk
	if io != nil {
		_ = io.WritePage(page.ID(SysTablesPageID), p2.Data())
		_ = io.WritePage(page.ID(SysColumnsPageID), p3.Data())
		_ = io.Sync()
	}

	return tbl, nil
}

// ReplayCatalogWAL delegates to wal.Replay; retained as an alias for tests
// and benchmarks that invoke replay through the catalog package.
var ReplayCatalogWAL = wal.Replay
