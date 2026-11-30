package stmt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/typemap"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// DDLExecutor executes declarative DDL statements against the system catalog and WAL.
type DDLExecutor struct {
	Catalog   *catalog.Catalog
	WALWriter *wal.Writer
	PageIO    storage.IO
	TxID      uint32
	Provider  table.Provider

	// NextPageID, when set, allocates root page IDs for new tables from the
	// engine's durable monotonic watermark. When nil, the ID is derived as one
	// past the highest page the catalog currently references — monotonic within
	// the call, but without a durable watermark.
	NextPageID func() uint32

	// AllocatedPages records the root pages allocated by executed DDL so the
	// caller can register rollback hooks that defer their reclamation.
	AllocatedPages []uint32

	// DroppedIndexPages records root pages of indexes removed by drop DDL so
	// the caller can defer their reclamation to the orphan sweep.
	DroppedIndexPages []uint32
}

// NewDDLExecutor creates a DDLExecutor.
func NewDDLExecutor(cat *catalog.Catalog, w *wal.Writer, pIO storage.IO, txID uint32) *DDLExecutor {
	return &DDLExecutor{
		Catalog:   cat,
		WALWriter: w,
		PageIO:    pIO,
		TxID:      txID,
	}
}

// Execute applies a DDL statement (create enum, create type, create table, create index, drop).
func (e *DDLExecutor) Execute(stmt prql.Statement) error {
	if stmt == nil {
		return errors.New("cannot execute nil DDL statement")
	}
	if e.Catalog == nil {
		return errors.New("cannot execute DDL without catalog")
	}

	var prevPages map[uint32]*page.SlottedPage
	if e.WALWriter != nil {
		prevPages, _ = e.Catalog.SerializePages()
	}

	var err error
	switch s := stmt.(type) {
	case *prql.CreateEnumStmt:
		err = e.executeCreateEnum(s)
	case *prql.CreateTypeStmt:
		err = e.executeCreateType(s)
	case *prql.CreateTableStmt:
		err = e.executeCreateTable(s)
	case *prql.CreateIndexStmt:
		err = e.executeCreateIndex(s)
	case *prql.AlterTableStmt:
		err = e.executeAlterTable(s)
	case *prql.DropStmt:
		switch s.Kind {
		case "table":
			err = e.executeDropTable(s.Name)
		case "index":
			err = e.executeDropIndex(s.Name)
		case "type":
			err = e.executeDropType(s.Name)
		case "enum":
			err = e.executeDropEnum(s.Name)
		default:
			return fmt.Errorf("unsupported drop kind %q", s.Kind)
		}
	default:
		return fmt.Errorf("unsupported DDL statement type %T", stmt)
	}
	if err != nil && prevPages != nil {
		_ = e.Catalog.RestoreFromPages(prevPages)
	}
	return err
}

func (e *DDLExecutor) executeCreateEnum(stmt *prql.CreateEnumStmt) error {
	members := make([]catalog.EnumMember, len(stmt.Members))
	for i, m := range stmt.Members {
		if m.Value < int64(math.MinInt16) || m.Value > int64(math.MaxInt16) {
			// The front-end gates this at compile time; refuse loudly here too
			// rather than truncate an out-of-range declared value.
			return fmt.Errorf(
				"enum member %q value %d is outside the 16-bit member range",
				m.Name,
				m.Value,
			)
		}
		members[i] = catalog.EnumMember{Name: m.Name, Value: int16(m.Value)}
	}
	_, err := e.Catalog.AddEnumTypeWithMembers(stmt.Name, members)
	if err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(e.WALWriter, e.PageIO, e.TxID, catalog.SysEnumsPageID)
	}
	return nil
}

func (e *DDLExecutor) executeCreateType(stmt *prql.CreateTypeStmt) error {
	cols := make([]catalog.ColumnDef, len(stmt.Fields))
	for i, f := range stmt.Fields {
		typeID, err := typemap.ToStorage(e.Catalog, f.Type, f.TypeName)
		if err != nil {
			return err
		}
		cols[i] = catalog.ColumnDef{
			Name:       f.Name,
			TypeID:     typeID,
			IsNullable: true,
		}
	}

	_, err := e.Catalog.AddCompositeType(stmt.Name, cols)
	if err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(e.WALWriter, e.PageIO, e.TxID, catalog.SysTypesPageID)
	}
	return nil
}

// ColumnDefaultFromExpr converts a resolved column default expression into a
// catalog default. `date.now` is stored as DefaultNow so it is evaluated per
// insert; any other expression must be a constant, evaluated once here.
func ColumnDefaultFromExpr(expr prql.Expr) (catalog.ColumnDefault, error) {
	if expr == nil {
		return catalog.ColumnDefault{}, nil
	}
	if call, ok := expr.(*prql.Call); ok && call.Func == "std.date.now" {
		return catalog.ColumnDefault{Kind: catalog.DefaultNow}, nil
	}
	v, err := exec.Eval(expr, &exec.EvalContext{})
	if err != nil {
		return catalog.ColumnDefault{}, fmt.Errorf(
			"%w: column default must be a constant or date.now: %w",
			exec.ErrInvalidOperation,
			err,
		)
	}
	switch v.(type) {
	case nil, int64, float64, bool, string:
		return catalog.ColumnDefault{Kind: catalog.DefaultLiteral, Value: v}, nil
	default:
		return catalog.ColumnDefault{}, fmt.Errorf(
			"%w: unsupported column default value type %T",
			exec.ErrInvalidOperation,
			v,
		)
	}
}

// PrimaryKeyIndexName returns the reserved name of the implicit index that
// backs a table's primary key. create table builds it so `filter pk == $1` is an
// index lookup rather than a full scan. The name is derived from the table, so
// recovery and DDL recognize the index without a catalog flag.
func PrimaryKeyIndexName(table string) string {
	return "pk_" + strings.ToLower(table)
}

// executeCreateTable creates a table from a `create table` statement.
func (e *DDLExecutor) executeCreateTable(stmt *prql.CreateTableStmt) error {
	if stmt.IfNotExists {
		if _, ok := e.Catalog.GetTableByName(stmt.Name); ok {
			return nil
		}
	}

	cols := make([]catalog.ColumnDef, len(stmt.Columns))
	for i, col := range stmt.Columns {
		typeID, err := typemap.ToStorage(e.Catalog, col.Type, col.TypeName)
		if err != nil {
			return err
		}
		def, err := ColumnDefaultFromExpr(col.Default)
		if err != nil {
			return err
		}
		fk, err := e.resolveForeignKey(col.References, stmt.Name, stmt.Columns)
		if err != nil {
			return err
		}
		cols[i] = catalog.ColumnDef{
			Name:          col.Name,
			TypeID:        typeID,
			IsNullable:    !col.NotNull,
			IsPrimary:     col.PrimaryKey,
			AutoIncrement: col.AutoIncrement,
			Default:       def,
			ForeignKey:    fk,
			Check:         col.CheckText,
		}
	}

	// Allocate the root page beyond any page the catalog references. The
	// engine's watermark keeps IDs monotonic across drops so a page with a
	// possible stale image is never handed to a new owner before its sweep.
	var rootPageID uint32
	if e.NextPageID != nil {
		rootPageID = e.NextPageID()
	} else {
		rootPageID = 10
		for pg := range e.Catalog.ReferencedRootPages() {
			if pg >= rootPageID {
				rootPageID = pg + 1
			}
		}
	}
	e.AllocatedPages = append(e.AllocatedPages, rootPageID)

	// Materialize the empty root heap page so the catalog never references a
	// page absent from the file: restore walks the chain from the root and
	// must find it even before the first insert. The frame precedes the
	// catalog frames so replay never applies a table entry whose root page is
	// missing. Writing the empty image in place is safe even inside a deferred
	// transaction: the page is freshly allocated and owned by no earlier
	// schema, and a rollback hands it to the orphan sweep.
	if e.PageIO != nil {
		root := page.NewSlottedPage(page.PageTypeHeap)
		if e.WALWriter != nil {
			lsn, err := e.WALWriter.AppendPageWrite(e.TxID, page.ID(rootPageID), root.Data())
			if err != nil {
				return err
			}
			root.SetPageLSN(lsn)
		}
		if err := e.PageIO.WritePage(page.ID(rootPageID), root.Data()); err != nil {
			return err
		}
	}

	if e.WALWriter != nil {
		_, err := e.Catalog.AddTableDDL(
			e.WALWriter,
			e.PageIO,
			e.TxID,
			stmt.Name,
			rootPageID,
			cols,
		)
		return err
	}

	_, err := e.Catalog.AddTable(stmt.Name, rootPageID, cols)
	return err
}

// resolveForeignKey validates a column's `references` clause and converts it to
// a catalog foreign key. The referenced table and column must already exist, or
// the reference must be to the table being created (a self-reference).
func (e *DDLExecutor) resolveForeignKey(
	ref *prql.ForeignKey,
	selfTable string,
	selfCols []prql.ColumnDef,
) (*catalog.ForeignKey, error) {
	if ref == nil {
		return nil, nil
	}
	if err := e.checkForeignKeyRef(ref, selfTable, selfCols); err != nil {
		return nil, err
	}
	return &catalog.ForeignKey{
		RefTable:  ref.Table,
		RefColumn: ref.Column,
		OnDelete:  deleteAction(ref.OnDelete),
	}, nil
}

// checkForeignKeyRef validates that ref names an existing column: a column of
// the table being created (a self-reference) or of an existing catalog table.
func (e *DDLExecutor) checkForeignKeyRef(
	ref *prql.ForeignKey,
	selfTable string,
	selfCols []prql.ColumnDef,
) error {
	if strings.EqualFold(ref.Table, selfTable) {
		for i := range selfCols {
			if strings.EqualFold(selfCols[i].Name, ref.Column) {
				return nil
			}
		}
		return fmt.Errorf(
			"%w: referenced column %q in table %q",
			exec.ErrColumnNotFound,
			ref.Column,
			ref.Table,
		)
	}
	refTable, ok := e.Catalog.GetTableByName(ref.Table)
	if !ok {
		return fmt.Errorf("%w: referenced table %q", catalog.ErrTableNotFound, ref.Table)
	}
	cols, _ := e.Catalog.GetColumnsByTableID(refTable.TableID)
	for i := range cols {
		if strings.EqualFold(e.Catalog.ColumnName(&cols[i]), ref.Column) {
			return nil
		}
	}
	return fmt.Errorf(
		"%w: referenced column %q in table %q",
		exec.ErrColumnNotFound,
		ref.Column,
		ref.Table,
	)
}

// deleteAction maps a parsed ON DELETE action to its catalog value.
func deleteAction(s string) catalog.DeleteAction {
	switch s {
	case "cascade":
		return catalog.DeleteCascade
	case "restrict":
		return catalog.DeleteRestrict
	case "set null":
		return catalog.DeleteSetNull
	default:
		return catalog.DeleteNoAction
	}
}

// executeAlterTable applies `alter table <name> add <col> = <type> [attrs]`.
// Only a plain (non-key, non-unique, non-identity) column can be added: existing
// rows read NULL for it, so a not_null column requires an empty table.
func (e *DDLExecutor) executeAlterTable(stmt *prql.AlterTableStmt) error {
	tbl, ok := e.Catalog.GetTableByName(stmt.Table)
	if !ok {
		return fmt.Errorf("%w: %q", catalog.ErrTableNotFound, stmt.Table)
	}
	if stmt.Drop != "" {
		return e.executeDropColumn(stmt.Table, tbl.TableID, stmt.Drop)
	}
	col := stmt.Add
	if col == nil {
		return fmt.Errorf("%w: alter table requires an action", exec.ErrInvalidOperation)
	}
	if col.PrimaryKey || col.Unique || col.AutoIncrement {
		return fmt.Errorf(
			"%w: cannot add a primary_key, unique, or autoincrement column",
			exec.ErrInvalidOperation,
		)
	}
	typeID, err := typemap.ToStorage(e.Catalog, col.Type, col.TypeName)
	if err != nil {
		return err
	}
	def, err := ColumnDefaultFromExpr(col.Default)
	if err != nil {
		return err
	}
	// The table exists, so a self-reference resolves through the catalog.
	fk, err := e.resolveForeignKey(col.References, "", nil)
	if err != nil {
		return err
	}
	if col.NotNull && e.tableHasRows(stmt.Table) {
		return fmt.Errorf(
			"%w: cannot add a not_null column to a non-empty table",
			exec.ErrInvalidOperation,
		)
	}
	if err := e.validateCheck(tbl.TableID, col); err != nil {
		return err
	}
	if err := e.Catalog.AddColumn(tbl.TableID, catalog.ColumnDef{
		Name:       col.Name,
		TypeID:     typeID,
		IsNullable: !col.NotNull,
		Default:    def,
		ForeignKey: fk,
		Check:      col.CheckText,
	}); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(e.WALWriter, e.PageIO, e.TxID, catalog.SysColumnsPageID)
	}
	return nil
}

// validateCheck parses and resolves a new column's CHECK predicate against the
// table's existing columns plus the new column, so a bad predicate fails at DDL
// time rather than on the first write. A column with no check is a no-op.
func (e *DDLExecutor) validateCheck(tableID uint32, col *prql.ColumnDef) error {
	if col.CheckText == "" {
		return nil
	}
	cols, _ := e.Catalog.GetColumnsByTableID(tableID)
	irCols := make([]prql.Column, 0, len(cols)+1)
	for i := range cols {
		irCols = append(irCols, prql.Column{
			Name: e.Catalog.ColumnName(&cols[i]),
			Type: typemap.ToIR(cols[i].TypeID, e.Catalog),
		})
	}
	irCols = append(irCols, prql.Column{Name: col.Name, Type: col.Type})
	if _, err := prql.CompileExpr(col.CheckText, irCols); err != nil {
		return fmt.Errorf("check constraint on column %q: %w", col.Name, err)
	}
	return nil
}

// executeDropColumn removes a column from an empty table. The engine routes
// ALTER TABLE DROP COLUMN through its own executor, which rewrites a populated
// table's rows; this path stays as a guard for direct DDLExecutor use, where a
// non-empty table's rows would still carry the column's bytes.
func (e *DDLExecutor) executeDropColumn(table string, tableID uint32, name string) error {
	if e.tableHasRows(table) {
		return fmt.Errorf(
			"%w: cannot drop a column from a non-empty table (row rewrite not yet supported)",
			exec.ErrInvalidOperation,
		)
	}
	if err := e.Catalog.DropColumn(tableID, name); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(e.WALWriter, e.PageIO, e.TxID, catalog.SysColumnsPageID)
	}
	return nil
}

// tableHasRows reports whether the named table has at least one committed row.
// A nil provider (unit tests without storage) reports false.
func (e *DDLExecutor) tableHasRows(name string) bool {
	if e.Provider == nil {
		return false
	}
	view, err := e.Provider.GetTable(name)
	if err != nil {
		return false
	}
	return view.RowCount() > 0
}

func (e *DDLExecutor) executeCreateIndex(stmt *prql.CreateIndexStmt) error {
	if stmt.IfNotExists {
		if _, exists := e.Catalog.GetIndexByName(stmt.Name); exists {
			return nil
		}
	}

	tbl, ok := e.Catalog.GetTableByName(stmt.Table)
	if !ok {
		return catalog.ErrTableNotFound
	}
	if _, exists := e.Catalog.GetIndexByName(stmt.Name); exists {
		return fmt.Errorf("%w: index %q", catalog.ErrDuplicateIndexName, stmt.Name)
	}
	if len(stmt.Columns) == 0 {
		return fmt.Errorf("%w: index %q names no columns", exec.ErrInvalidOperation, stmt.Name)
	}
	if stmt.Text {
		if stmt.Unique {
			return fmt.Errorf(
				"%w: text index %q cannot be unique",
				exec.ErrInvalidOperation,
				stmt.Name,
			)
		}
		// The key layout tags each trigram with its column's ordinal in a single
		// byte, so the column list must fit.
		if len(stmt.Columns) > maxTextIndexColumns {
			return fmt.Errorf(
				"%w: text index %q names %d columns, the maximum is %d",
				exec.ErrInvalidOperation,
				stmt.Name,
				len(stmt.Columns),
				maxTextIndexColumns,
			)
		}
		for _, col := range stmt.Columns {
			if !e.textIndexColumnIsText(tbl.TableID, col) {
				return fmt.Errorf(
					"%w: text index %q column %q is not a text column",
					exec.ErrInvalidOperation,
					stmt.Name,
					col,
				)
			}
		}
	}

	// Reject indexing a whole composite column; index a leaf path instead.
	cols, _ := e.Catalog.GetColumnsByTableID(tbl.TableID)
	for _, colPath := range stmt.Columns {
		if strings.Contains(colPath, ".") {
			continue
		}
		for _, col := range cols {
			colCopy := col
			if strings.EqualFold(e.Catalog.ColumnName(&colCopy), colPath) {
				if _, isComp := e.Catalog.GetCompositeTypeByID(col.TypeID); isComp {
					return fmt.Errorf(
						"%w: indexes on whole composite column %q are not supported; index a leaf path instead",
						exec.ErrInvalidOperation,
						colPath,
					)
				}
			}
		}
	}

	// Build the index over existing rows into a fresh tree: any build failure
	// (unencodable value, duplicate under unique) leaves no catalog entry, no
	// runtime registration, and no allocated pages behind. Splits allocate
	// additional pages through the engine's watermark.
	rootPageID := uint32(0)
	if e.NextPageID != nil {
		rootPageID = e.NextPageID()
	} else {
		rootPageID = 10
		for pg := range e.Catalog.ReferencedRootPages() {
			if pg >= rootPageID {
				rootPageID = pg + 1
			}
		}
	}
	allocFn := func() (uint32, error) {
		if e.NextPageID == nil {
			return 0, errors.New("no page allocator configured for index splits")
		}
		return e.NextPageID(), nil
	}
	var tree *index.Tree
	if e.Provider != nil {
		view, err := e.Provider.GetTable(stmt.Table)
		if err != nil || view == nil {
			return fmt.Errorf("table %q not available for index build", stmt.Table)
		}
		idxMeta := table.IndexMeta{
			Name: stmt.Name, Columns: stmt.Columns, IsUnique: stmt.Unique, IsText: stmt.Text,
		}
		iter, ierr := openIndexBuildScan(view, stmt.Columns)
		if ierr != nil {
			return ierr
		}
		type bulkRec struct {
			off         int
			length      int
			rowID       page.RowID
			checkUnique bool
		}
		estRows := max(view.RowCount(), 0)
		recs := make([]bulkRec, 0, estRows)
		keyArena := make([]byte, 0, estRows*16)
		var keyScratch []byte

		for {
			row, rerr := iter.Next()
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				_ = iter.Close()
				return rerr
			}
			if stmt.Text {
				kerr := table.VisitTextIndexKeysForRow(view, idxMeta, row.Values, row.RowID, func(k []byte) error {
					off := len(keyArena)
					keyArena = append(keyArena, k...)
					recs = append(recs, bulkRec{off: off, length: len(k), rowID: row.RowID})
					return nil
				})
				if kerr != nil {
					_ = iter.Close()
					return fmt.Errorf("row %s: %w", row.RowID, kerr)
				}
				continue
			}
			key, ok, kerr := table.IndexKeyForRowInto(keyScratch[:0], view, e.Catalog, idxMeta, row.Values)
			if kerr != nil {
				_ = iter.Close()
				return fmt.Errorf("row %s: %w", row.RowID, kerr)
			}
			keyScratch = key
			if len(idxMeta.Columns) == 1 && !ok {
				continue // a single-column NULL key is not indexed
			}
			off := len(keyArena)
			keyArena = append(keyArena, key...)
			recs = append(recs, bulkRec{
				off:         off,
				length:      len(key),
				rowID:       row.RowID,
				checkUnique: stmt.Unique && ok,
			})
		}
		_ = iter.Close()

		slices.SortFunc(recs, func(a, b bulkRec) int {
			if c := bytes.Compare(keyArena[a.off:a.off+a.length], keyArena[b.off:b.off+b.length]); c != 0 {
				return c
			}
			if a.rowID < b.rowID {
				return -1
			}
			if a.rowID > b.rowID {
				return 1
			}
			return 0
		})
		if stmt.Unique && !stmt.Text {
			for i := 1; i < len(recs); i++ {
				if recs[i-1].checkUnique && recs[i].checkUnique &&
					bytes.Equal(
						keyArena[recs[i-1].off:recs[i-1].off+recs[i-1].length],
						keyArena[recs[i].off:recs[i].off+recs[i].length],
					) {
					return fmt.Errorf(
						"%w: duplicate value for unique index %q on %q",
						exec.ErrConstraintViolation,
						stmt.Name,
						strings.Join(stmt.Columns, ", "),
					)
				}
			}
		}
		bulkEntries := make([]index.BulkEntry, len(recs))
		for i, r := range recs {
			bulkEntries[i] = index.BulkEntry{
				Key:   keyArena[r.off : r.off+r.length],
				RowID: r.rowID,
			}
		}
		var berr error
		tree, berr = index.BuildTreeSorted(rootPageID, allocFn, bulkEntries)
		if berr != nil {
			return berr
		}
	} else {
		tree = index.NewTree(rootPageID, allocFn)
	}
	e.AllocatedPages = append(e.AllocatedPages, tree.PageIDs()...)

	// Frame the freshly built tree so a crash replays it into the base file.
	// The frames precede the catalog frames and the commit mark appended by
	// LogPagesDDL below, so recovery applies the tree and the catalog entry
	// together or not at all.
	if err := e.frameTreePages(tree); err != nil {
		return err
	}

	if _, err := e.Catalog.AddIndex(
		stmt.Name,
		tbl.TableID,
		tree.HeadID(),
		stmt.Unique,
		stmt.Text,
		stmt.Columns,
	); err != nil {
		return err
	}

	// Register the built tree on the runtime table. Structure mutation is the
	// sanctioned DDL escape hatch: it operates on committed state via the
	// concrete table, never on row data.
	if e.Provider != nil {
		if tData, err := e.Provider.GetPhysical(stmt.Table); err == nil && tData != nil {
			tData.RegisterIndex(table.IndexMeta{
				Name:     stmt.Name,
				Columns:  stmt.Columns,
				IsUnique: stmt.Unique,
				IsText:   stmt.Text,
			}, tree)
		}
	}

	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(e.WALWriter, e.PageIO, e.TxID, catalog.SysIndexesPageID)
	}
	return nil
}

func openIndexBuildScan(view table.View, cols []string) (table.RowIterator, error) {
	schema := view.Schema()
	if len(schema) == 0 || len(cols) == 0 {
		return view.Scan()
	}
	proj := make([]bool, len(schema))
	matched := 0
	for _, colPath := range cols {
		baseName, _, _ := strings.Cut(colPath, ".")
		found := false
		for i, name := range schema {
			if strings.EqualFold(name, baseName) {
				proj[i] = true
				found = true
				break
			}
		}
		if !found {
			return view.Scan()
		}
		matched++
	}
	if matched == len(schema) {
		return view.Scan()
	}
	return view.ScanProjected(proj)
}

// frameTreePages appends a WAL page-write frame for every page of a freshly
// built index tree and stamps the frame LSN into the page header. Index pages
// live only in memory, so without these frames a crash before the next
// checkpoint would lose the tree even though the catalog entry survived.
func (e *DDLExecutor) frameTreePages(tree *index.Tree) error {
	if e.WALWriter == nil {
		return nil
	}
	for _, id := range tree.PageIDs() {
		buf := make([]byte, page.PageSize)
		if !tree.PageImage(id, buf) {
			continue
		}
		lsn, err := e.WALWriter.AppendPageWrite(e.TxID, page.ID(id), buf)
		if err != nil {
			return err
		}
		tree.SetPageLSN(id, lsn)
	}
	tree.ClearDirty()
	return nil
}

// maxTextIndexColumns bounds a full-text index's column list: the trigram key
// tags each entry with its column's ordinal in a single byte.
const maxTextIndexColumns = 255

// textIndexColumnIsText reports whether the named column of the table is a text
// (varchar) column, the only kind a full-text index can serve.
func (e *DDLExecutor) textIndexColumnIsText(tableID uint32, colName string) bool {
	cols, _ := e.Catalog.GetColumnsByTableID(tableID)
	for i := range cols {
		col := cols[i]
		if strings.EqualFold(e.Catalog.ColumnName(&col), colName) {
			return col.TypeID == encoding.TypeVarchar
		}
	}
	return false
}

func (e *DDLExecutor) executeDropTable(name string) error {
	tbl, ok := e.Catalog.GetTableByName(name)
	if !ok {
		return catalog.ErrTableNotFound
	}
	if err := e.Catalog.DropTable(tbl.TableID); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(
			e.WALWriter,
			e.PageIO,
			e.TxID,
			catalog.SysTablesPageID,
			catalog.SysColumnsPageID,
			catalog.SysIndexesPageID,
		)
	}
	return nil
}

// isPrimaryKeyIndex reports whether idx is the implicit primary-key index of
// tableName: the reserved name and exactly the table's primary-key columns. A
// user index that merely shares the reserved name is not rejected.
func (e *DDLExecutor) isPrimaryKeyIndex(idx *catalog.IndexSchema, tableName string) bool {
	if !strings.EqualFold(e.Catalog.IndexName(idx), PrimaryKeyIndexName(tableName)) {
		return false
	}
	cols, _ := e.Catalog.GetColumnsByTableID(idx.TableID)
	var pk []string
	for i := range cols {
		if cols[i].IsPrimary {
			pk = append(pk, e.Catalog.ColumnName(&cols[i]))
		}
	}
	idxCols := e.Catalog.IndexColumns(idx)
	if len(pk) == 0 || len(pk) != len(idxCols) {
		return false
	}
	for i := range pk {
		if !strings.EqualFold(pk[i], idxCols[i]) {
			return false
		}
	}
	return true
}

func (e *DDLExecutor) executeDropIndex(name string) error {
	idx, ok := e.Catalog.GetIndexByName(name)
	if !ok {
		return catalog.ErrIndexNotFound
	}
	tableName := ""
	if tbl, ok := e.Catalog.GetTableByID(idx.TableID); ok {
		tableName = e.Catalog.TableName(tbl)
	}
	if tableName != "" && e.isPrimaryKeyIndex(idx, tableName) {
		return fmt.Errorf(
			"%w: cannot drop the primary-key index %q",
			exec.ErrInvalidOperation,
			name,
		)
	}
	root := idx.RootPageID

	var droppedPages []uint32

	if _, err := e.Catalog.DropIndexByName(name); err != nil {
		return err
	}

	// Deregister the runtime tree and collect its page chain atomically under
	// the table write lock (DropIndex owns both steps).
	if e.Provider != nil && tableName != "" {
		if tData, terr := e.Provider.GetPhysical(tableName); terr == nil && tData != nil {
			droppedPages, _ = tData.DropIndex(name)
		}
	}

	if len(droppedPages) > 0 {
		e.DroppedIndexPages = append(e.DroppedIndexPages, droppedPages...)
	} else {
		e.DroppedIndexPages = append(e.DroppedIndexPages, root)
	}

	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(e.WALWriter, e.PageIO, e.TxID, catalog.SysIndexesPageID)
	}
	return nil
}

func (e *DDLExecutor) executeDropType(name string) error {
	if err := e.Catalog.DropType(name); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(e.WALWriter, e.PageIO, e.TxID, catalog.SysTypesPageID)
	}
	return nil
}

func (e *DDLExecutor) executeDropEnum(name string) error {
	if err := e.Catalog.DropType(name); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.Catalog.LogPagesDDL(
			e.WALWriter,
			e.PageIO,
			e.TxID,
			catalog.SysEnumsPageID,
			catalog.SysTypesPageID,
		)
	}
	return nil
}
