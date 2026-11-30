package catalog

import (
	"maps"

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
	return c.LogPagesDDLWithCommit(w, io, txID, func(w *wal.Writer, txID uint32) error {
		return w.Commit(txID)
	}, pageIDs...)
}

// LogPagesDDLWithCommit is LogPagesDDL with an injectable commit step. The
// engine uses it when a statement also frames data pages: those frames are
// appended first, then this method appends the catalog frames, and the single
// commit mark covers both. The injected commit is the engine's commitWAL hook,
// so tests can exercise a failed commit.
func (c *Catalog) LogPagesDDLWithCommit(
	w *wal.Writer,
	io storage.IO,
	txID uint32,
	commit func(*wal.Writer, uint32) error,
	pageIDs ...uint32,
) error {
	pages, err := c.SerializePages()
	if err != nil {
		return err
	}

	// Expand requested root page IDs to include any chained continuation pages.
	var allIDs []uint32
	seen := make(map[uint32]struct{}, len(pageIDs))
	for _, rootID := range pageIDs {
		curID := rootID
		for curID != 0 {
			if _, dup := seen[curID]; dup {
				break
			}
			p, ok := pages[curID]
			if !ok {
				break
			}
			seen[curID] = struct{}{}
			allIDs = append(allIDs, curID)
			curID = uint32(p.NextPageID())
		}
	}

	lsns := make(map[uint32]uint64, len(allIDs))
	for _, id := range allIDs {
		p := pages[id]
		lsn, err := w.AppendPageWrite(txID, page.ID(id), p.Data())
		if err != nil {
			return err
		}
		p.SetPageLSN(lsn)
		lsns[id] = lsn
	}

	if err := commit(w, txID); err != nil {
		return err
	}

	c.mu.Lock()
	if c.pageLSNs == nil {
		c.pageLSNs = make(map[uint32]uint64, len(lsns))
	}
	maps.Copy(c.pageLSNs, lsns)
	c.mu.Unlock()

	if io != nil {
		for _, id := range allIDs {
			pages[id].StampChecksum()
			_ = io.WritePage(page.ID(id), pages[id].Data())
		}
		c.mu.RLock()
		deferSync := c.deferBaseSync
		c.mu.RUnlock()
		if !deferSync {
			_ = io.Sync()
		}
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
