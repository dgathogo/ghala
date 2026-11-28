package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/stmt"
)

// executeAlterDropColumn drops a column from a table, rewriting every live row
// to the shorter schema. The heap pages and the catalog page are framed under
// one txID and covered by a single commit mark, so a crash leaves either the
// old schema with the old rows or the new schema with the rewritten rows.
//
// The caller holds db.mu, the writer mutex, and the exclusive reader gate.
func (db *Database) executeAlterDropColumn(s *prql.AlterTableStmt, txID uint32) (int64, error) {
	tbl, ok := db.cat.GetTableByName(s.Table)
	if !ok {
		return 0, fmt.Errorf("%w: %q", catalog.ErrTableNotFound, s.Table)
	}
	phys, err := db.provider.GetPhysical(s.Table)
	if err != nil {
		return 0, err
	}

	// Validate before touching any row, and capture the column's catalog index
	// and descriptor so a failed commit can restore it in place.
	catIdx, err := db.cat.ValidateDropColumn(tbl.TableID, s.Drop)
	if err != nil {
		return 0, err
	}
	cols, _ := db.cat.GetColumnsByTableID(tbl.TableID)
	var removed catalog.ColumnSchema
	for i := range cols {
		if strings.EqualFold(db.cat.ColumnName(&cols[i]), s.Drop) {
			removed = cols[i]
			break
		}
	}

	// The live schema mirrors the catalog's declaration order.
	liveIdx := -1
	for i, name := range phys.Schema() {
		if strings.EqualFold(name, s.Drop) {
			liveIdx = i
			break
		}
	}
	if liveIdx < 0 {
		return 0, fmt.Errorf("%w: %q", catalog.ErrColumnNotFound, s.Drop)
	}

	// Reject a drop that would leave a CHECK predicate referencing the column.
	if err := stmt.ValidateChecksAfterDrop(phys.ColumnMeta(), liveIdx, db.cat); err != nil {
		return 0, err
	}

	touched, undo, err := phys.RewriteRows(liveIdx)
	if err != nil {
		return 0, err
	}
	// The dropped column cannot be indexed (ValidateDropColumn rejects it), so
	// the rewrite leaves every index key unchanged; reverting the payloads is
	// enough and no index rebuild is needed. A revert failure is joined into the
	// returned error rather than swallowed, so a wedged table is never silent.
	revert := func(cause error) error {
		if rerr := phys.UndoRows(undo); rerr != nil {
			return errors.Join(cause, rerr)
		}
		return cause
	}

	// Frame the rewritten heap pages first; the catalog frames and the commit
	// mark follow, so replay never sees the new schema without the new rows.
	if db.walWriter != nil {
		for _, id := range touched {
			img, ierr := phys.PageImage(id)
			if ierr != nil {
				return 0, revert(ierr)
			}
			lsn, werr := db.walWriter.AppendPageWrite(txID, id, img)
			if werr != nil {
				return 0, revert(werr)
			}
			if serr := phys.SetPageLSN(id, lsn); serr != nil {
				return 0, revert(serr)
			}
		}
	}

	if err := db.cat.DropColumn(tbl.TableID, s.Drop); err != nil {
		return 0, revert(err)
	}
	if db.walWriter != nil {
		if err := db.cat.LogPagesDDLWithCommit(
			db.walWriter, db.pageIO(), txID, commitWAL, catalog.SysColumnsPageID,
		); err != nil {
			if rerr := db.cat.RestoreColumn(tbl.TableID, catIdx, removed); rerr != nil {
				err = errors.Join(err, rerr)
			}
			return 0, revert(err)
		}
	}
	phys.DropColumn(s.Drop)
	if db.walWriter == nil && db.fm != nil {
		_ = db.cat.Save(db.fm)
	}
	return 0, nil
}
