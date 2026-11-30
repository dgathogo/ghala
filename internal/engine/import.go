package engine

import (
	"fmt"
	"os"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/csvread"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// executeImport creates a table from a CSV source and bulk-loads its rows. The
// bootstrap page, the data pages, and the table's catalog pages are all framed
// under the statement's txID and covered by a single commit mark, so a crash
// leaves either the whole import or nothing.
//
// The caller holds the writer mutex and the exclusive reader gate (an import is
// DDL-like: it mutates committed structure). A failure before the commit rolls
// back the in-memory catalog registration and reverts any applied data pages.
func (db *Database) executeImport(s *prql.ImportTableStmt, txID uint32) (int64, error) {
	tab, err := readCSVTable(s)
	if err != nil {
		return 0, err
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	if _, ok := db.cat.GetTableByName(s.Name); ok {
		if s.IfNotExists {
			return 0, nil
		}
		return 0, fmt.Errorf("%w: %q", catalog.ErrTableAlreadyExists, s.Name)
	}

	// Register the table in the in-memory catalog and install its runtime form.
	// The catalog pages are not framed until after the data pages, so a failure
	// here or later leaves the on-disk catalog unchanged.
	rootPageID := db.allocateUserPage()
	tbl, err := db.cat.AddTable(s.Name, rootPageID, importColumns(tab))
	if err != nil {
		return 0, err
	}
	db.installImportedTable(s.Name, rootPageID, tab)
	undo := func() {
		_ = db.cat.DropTable(tbl.TableID)
		db.provider.mu.Lock()
		delete(db.provider.tables, s.Name)
		db.provider.mu.Unlock()
	}

	if err := db.writeBootstrapPage(rootPageID, txID); err != nil {
		undo()
		return 0, err
	}

	phys, err := db.provider.GetPhysical(s.Name)
	if err != nil {
		undo()
		return 0, err
	}

	var applied []table.AppliedTable
	if len(tab.Rows) > 0 {
		const chunkSize = 1024
		nCols := len(tab.Columns)
		batchCap := min(chunkSize, len(tab.Rows))
		chunk := make([][]any, batchCap)
		flatVals := make([]any, batchCap*nCols)
		var (
			allTouched []page.ID
			seenPage   = make(map[page.ID]struct{})
			allUndo    []table.RowUndo
		)
		for start := 0; start < len(tab.Rows); start += chunkSize {
			end := min(start+chunkSize, len(tab.Rows))
			cnt := end - start
			clear(flatVals[:cnt*nCols])
			for ri := range cnt {
				rowSlice := flatVals[ri*nCols : (ri+1)*nCols]
				copy(rowSlice, tab.Rows[start+ri])
				chunk[ri] = rowSlice
			}
			_, touchedBatch, undoBatch, ierr := phys.InsertRows(chunk[:cnt], db.cat)
			for _, pid := range touchedBatch {
				if _, seen := seenPage[pid]; !seen {
					seenPage[pid] = struct{}{}
					allTouched = append(allTouched, pid)
				}
			}
			allUndo = append(allUndo, undoBatch...)
			if ierr != nil {
				applied = []table.AppliedTable{{Name: s.Name, View: phys, Touched: allTouched, Undo: allUndo}}
				_ = revertApplied(db, applied)
				undo()
				return 0, ierr
			}
		}
		applied = []table.AppliedTable{{Name: s.Name, View: phys, Touched: allTouched, Undo: allUndo}}
	}

	if db.walWriter != nil && len(applied) > 0 {
		if _, err := frameApplied(db.walWriter, txID, applied); err != nil {
			_ = revertApplied(db, applied)
			undo()
			return 0, err
		}
	}

	// Frame the catalog pages last and commit: the commit mark covers every
	// frame appended above, making the create and the load one atomic unit.
	if db.walWriter != nil {
		if err := db.cat.LogPagesDDL(
			db.walWriter, db.pageIO(), txID,
			catalog.SysTablesPageID, catalog.SysColumnsPageID,
		); err != nil {
			_ = revertApplied(db, applied)
			undo()
			return 0, err
		}
	}
	if db.walWriter == nil && db.fm != nil {
		_ = db.cat.Save(db.fm)
	}
	return int64(len(tab.Rows)), nil
}

// writeBootstrapPage writes and frames the freshly allocated root heap page so
// the heap can be loaded before the first row lands. The workspace apply
// overwrites it with the row-bearing image; both frames precede the catalog
// frames, so replay never applies a table entry whose root page is missing.
func (db *Database) writeBootstrapPage(rootPageID, txID uint32) error {
	root := page.NewSlottedPage(page.PageTypeHeap)
	if db.walWriter != nil {
		lsn, err := db.walWriter.AppendPageWrite(txID, page.ID(rootPageID), root.Data())
		if err != nil {
			return err
		}
		root.SetPageLSN(lsn)
	}
	if io := db.pageIO(); io != nil {
		if err := io.WritePage(page.ID(rootPageID), root.Data()); err != nil {
			return err
		}
	}
	return nil
}

// installImportedTable builds the runtime table for a freshly registered import
// and registers it in the provider, so the DML executor can stage into it.
func (db *Database) installImportedTable(name string, rootPageID uint32, tab *csvread.Table) {
	names := make([]string, len(tab.Columns))
	metas := make([]table.ColumnMeta, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
		metas[i] = table.MetaFromCatalog(
			db.cat, c.Name, csvStorageType(c.Kind), true, false, false, catalog.ColumnDefault{}, "",
		)
	}
	newTable := table.NewTableWithMeta(names, metas)
	newTable.SetRootPageID(rootPageID)
	newTable.SetPool(db.pool)
	newTable.SetHeapAllocator(func() (uint32, error) { return db.allocateUserPage(), nil })
	db.provider.addTable(name, newTable)
}

// importColumns maps an inferred CSV schema to nullable catalog columns.
func importColumns(tab *csvread.Table) []catalog.ColumnDef {
	cols := make([]catalog.ColumnDef, len(tab.Columns))
	for i, c := range tab.Columns {
		cols[i] = catalog.ColumnDef{Name: c.Name, TypeID: csvStorageType(c.Kind), IsNullable: true}
	}
	return cols
}

// readCSVTable reads and parses the import's CSV source. The engine owns the
// file I/O; csvread is a pure, I/O-free parser.
func readCSVTable(s *prql.ImportTableStmt) (*csvread.Table, error) {
	opts := csvread.Options{Separator: s.Source.Separator, NoHeader: s.Source.NoHeader}
	tab, err := readCSVSource(s.Source, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: import %q: %w", ErrImportSource, s.Name, err)
	}
	return tab, nil
}

// readCSVSource parses a file-backed or inline CSV source.
func readCSVSource(src prql.CSVSource, opts csvread.Options) (*csvread.Table, error) {
	if !src.FromFile {
		return csvread.Read(strings.NewReader(src.Text), opts)
	}
	f, err := os.Open(src.Text)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return csvread.Read(f, opts)
}

// csvStorageType maps an inferred CSV kind to its storage type.
func csvStorageType(k csvread.Kind) encoding.TypeID {
	switch k {
	case csvread.KindInt:
		return encoding.TypeInt
	case csvread.KindFloat:
		return encoding.TypeDouble
	case csvread.KindBool:
		return encoding.TypeBoolean
	default:
		return encoding.TypeVarchar
	}
}
