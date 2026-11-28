package engine

import (
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// executeAlterRenameTable renames a table: it updates the catalog (the table
// name and any foreign-key references to it) and the runtime provider's table
// map, framing the catalog pages under one txID with a single commit mark.
//
// The caller holds db.mu, the writer mutex, and the exclusive reader gate.
func (db *Database) executeAlterRenameTable(s *prql.AlterTableStmt, txID uint32) (int64, error) {
	tbl, ok := db.cat.GetTableByName(s.Table)
	if !ok {
		return 0, fmt.Errorf("%w: %q", catalog.ErrTableNotFound, s.Table)
	}
	if err := db.cat.RenameTable(tbl.TableID, s.Rename.To); err != nil {
		return 0, err
	}
	if db.walWriter != nil {
		// The rename touches sys_tables (the name) and sys_columns (any foreign
		// key that referenced the old name); both are framed before the commit
		// mark so replay never sees a half-applied rename.
		if err := db.cat.LogPagesDDLWithCommit(
			db.walWriter, db.pageIO(), txID, commitWAL,
			catalog.SysTablesPageID, catalog.SysColumnsPageID,
		); err != nil {
			// Revert the in-memory rename so it matches the durable state.
			if rerr := db.cat.RenameTable(tbl.TableID, s.Table); rerr != nil {
				return 0, errors.Join(err, rerr)
			}
			return 0, err
		}
	}
	db.provider.renameTable(s.Table, s.Rename.To)
	if db.walWriter == nil && db.fm != nil {
		_ = db.cat.Save(db.fm)
	}
	return 0, nil
}

// executeAlterRenameColumn renames a column: it updates the catalog (the column
// name, index column lists, foreign-key references, and CHECK text) and the live
// table's schema, framing the catalog pages under one txID with a single commit
// mark.
//
// The caller holds db.mu, the writer mutex, and the exclusive reader gate.
func (db *Database) executeAlterRenameColumn(s *prql.AlterTableStmt, txID uint32) (int64, error) {
	tbl, ok := db.cat.GetTableByName(s.Table)
	if !ok {
		return 0, fmt.Errorf("%w: %q", catalog.ErrTableNotFound, s.Table)
	}
	phys, err := db.provider.GetPhysical(s.Table)
	if err != nil {
		return 0, err
	}
	oldName, newName := s.Rename.Column, s.Rename.To
	rewrite := func(text string) (string, error) {
		return prql.RenameColumnInExpr(text, oldName, newName)
	}
	if err := db.cat.RenameColumn(tbl.TableID, oldName, newName, rewrite); err != nil {
		return 0, err
	}
	if db.walWriter != nil {
		// The rename touches sys_columns (the name, FK refs, and CHECK text) and
		// sys_indexes (the column lists); both are framed before the commit mark.
		if err := db.cat.LogPagesDDLWithCommit(
			db.walWriter, db.pageIO(), txID, commitWAL,
			catalog.SysColumnsPageID, catalog.SysIndexesPageID,
		); err != nil {
			// Revert the in-memory rename so it matches the durable state.
			revert := func(text string) (string, error) {
				return prql.RenameColumnInExpr(text, newName, oldName)
			}
			if rerr := db.cat.RenameColumn(tbl.TableID, newName, oldName, revert); rerr != nil {
				return 0, errors.Join(err, rerr)
			}
			return 0, err
		}
	}
	phys.RenameColumn(oldName, newName)
	if db.walWriter == nil && db.fm != nil {
		_ = db.cat.Save(db.fm)
	}
	return 0, nil
}
