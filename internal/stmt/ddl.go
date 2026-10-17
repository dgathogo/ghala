package stmt

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/table"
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

	switch s := stmt.(type) {
	case *prql.CreateEnumStmt:
		return e.executeCreateEnum(s)
	case *prql.CreateTypeStmt:
		return e.executeCreateType(s)
	case *prql.CreateTableStmt:
		return e.executeCreateTable(s)
	case *prql.CreateIndexStmt:
		return e.executeCreateIndex(s)
	case *prql.DropStmt:
		switch s.Kind {
		case "table":
			return e.executeDropTable(s.Name)
		case "index":
			return e.executeDropIndex(s.Name)
		case "type":
			return e.executeDropType(s.Name)
		case "enum":
			return e.executeDropEnum(s.Name)
		default:
			return fmt.Errorf("unsupported drop kind %q", s.Kind)
		}
	default:
		return fmt.Errorf("unsupported DDL statement type %T", stmt)
	}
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
		return e.logCatalogPage(catalog.SysEnumsPageID)
	}
	return nil
}

func (e *DDLExecutor) executeCreateType(stmt *prql.CreateTypeStmt) error {
	cols := make([]catalog.ColumnDef, len(stmt.Fields))
	for i, f := range stmt.Fields {
		typeID, err := ResolveTypeID(e.Catalog, f.Type, f.TypeName)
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
		return e.logCatalogPage(catalog.SysTypesPageID)
	}
	return nil
}

func (e *DDLExecutor) executeCreateTable(stmt *prql.CreateTableStmt) error {
	cols := make([]catalog.ColumnDef, len(stmt.Columns))
	for i, col := range stmt.Columns {
		typeID, err := ResolveTypeID(e.Catalog, col.Type, col.TypeName)
		if err != nil {
			return err
		}
		cols[i] = catalog.ColumnDef{
			Name:       col.Name,
			TypeID:     typeID,
			IsNullable: !col.NotNull,
			IsPrimary:  col.PrimaryKey,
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
			frame := wal.NewFrame(
				0,
				e.TxID,
				page.ID(rootPageID),
				wal.FrameTypePageWrite,
				page.PageSize,
			)
			lsn, err := e.WALWriter.AppendFrame(frame, root.Data())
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

func (e *DDLExecutor) executeCreateIndex(stmt *prql.CreateIndexStmt) error {
	tbl, ok := e.Catalog.GetTableByName(stmt.Table)
	if !ok {
		return catalog.ErrTableNotFound
	}
	if _, exists := e.Catalog.GetIndexByName(stmt.Name); exists {
		return fmt.Errorf("%w: index %q", catalog.ErrDuplicateIndexName, stmt.Name)
	}
	if len(stmt.Columns) != 1 {
		return fmt.Errorf("%w: multi-column indexes are not supported", exec.ErrInvalidOperation)
	}
	colPath := stmt.Columns[0]

	// If indexing whole composite column, reject with exec.ErrInvalidOperation
	if !strings.Contains(colPath, ".") {
		cols, _ := e.Catalog.GetColumnsByTableID(tbl.TableID)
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
	tree := index.NewTree(rootPageID, func() (uint32, error) {
		if e.NextPageID == nil {
			return 0, errors.New("no page allocator configured for index splits")
		}
		return e.NextPageID(), nil
	})
	if e.Provider != nil {
		view, err := e.Provider.GetTable(stmt.Table)
		if err != nil || view == nil {
			return fmt.Errorf("table %q not available for index build", stmt.Table)
		}
		iter, ierr := view.Scan()
		if ierr != nil {
			return ierr
		}
		for {
			row, rerr := iter.Next()
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				_ = iter.Close()
				return rerr
			}
			val, leafMeta, rerr := view.ResolveIndexedValue(row.Values, colPath, e.Catalog)
			if rerr != nil {
				_ = iter.Close()
				return rerr
			}
			key, ok, kerr := index.EncodeIndexKey(leafMeta.KeyMeta(), val)
			if kerr != nil {
				_ = iter.Close()
				return fmt.Errorf("row %s: %w", row.RowID, kerr)
			}
			if !ok {
				continue // NULL keys are excluded by index semantics
			}
			if stmt.Unique {
				ids, lerr := tree.LookupAll(key)
				if lerr != nil {
					_ = iter.Close()
					return lerr
				}
				if len(ids) > 0 {
					_ = iter.Close()
					return fmt.Errorf(
						"%w: duplicate value for unique index %q on %q",
						exec.ErrConstraintViolation,
						stmt.Name,
						colPath,
					)
				}
			}
			if ierr := tree.Insert(key, row.RowID); ierr != nil {
				_ = iter.Close()
				return fmt.Errorf("index build row %s: %w", row.RowID, ierr)
			}
		}
		_ = iter.Close()
	}
	e.AllocatedPages = append(e.AllocatedPages, tree.PageIDs()...)

	if _, err := e.Catalog.AddIndex(
		stmt.Name,
		tbl.TableID,
		tree.HeadID(),
		stmt.Unique,
		colPath,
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
				Column:   colPath,
				IsUnique: stmt.Unique,
			}, tree)
		}
	}

	if e.WALWriter != nil {
		return e.logCatalogPage(catalog.SysIndexesPageID)
	}
	return nil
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
		return e.logCatalogPage(catalog.SysTablesPageID)
	}
	return nil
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
		return e.logCatalogPage(catalog.SysIndexesPageID)
	}
	return nil
}

func (e *DDLExecutor) executeDropType(name string) error {
	if err := e.Catalog.DropType(name); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.logCatalogPage(catalog.SysTypesPageID)
	}
	return nil
}

func (e *DDLExecutor) executeDropEnum(name string) error {
	if err := e.Catalog.DropType(name); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.logCatalogPage(catalog.SysEnumsPageID)
	}
	return nil
}

func (e *DDLExecutor) logCatalogPage(pageID uint32) error {
	pages, err := e.Catalog.SerializePages()
	if err != nil {
		return err
	}

	p := pages[pageID]
	frame := wal.NewFrame(0, e.TxID, page.ID(pageID), wal.FrameTypePageWrite, page.PageSize)
	lsn, err := e.WALWriter.AppendFrame(frame, p.Data())
	if err != nil {
		return err
	}
	p.SetPageLSN(lsn)

	if err := e.WALWriter.Commit(e.TxID); err != nil {
		return err
	}

	if e.PageIO != nil {
		_ = e.PageIO.WritePage(page.ID(pageID), p.Data())
		_ = e.PageIO.Sync()
	}
	return nil
}

// ResolveTypeID maps an abstract IR type to a concrete storage TypeID. For a
// user-defined type (prql.TypeUnknown with a declared name) it resolves the name
// against the catalog. The mapping is total or explicit: every abstract type
// either maps to a storage type or is rejected with a structured error.
func ResolveTypeID(cat *catalog.Catalog, t prql.Type, typeName string) (encoding.TypeID, error) {
	switch t {
	case prql.TypeInt:
		return encoding.TypeInt, nil
	case prql.TypeFloat:
		return encoding.TypeDouble, nil
	case prql.TypeText:
		return encoding.TypeVarchar, nil
	case prql.TypeBool:
		return encoding.TypeBoolean, nil
	case prql.TypeUUID:
		return encoding.TypeUUID, nil
	case prql.TypeTimestamp:
		return encoding.TypeTimestampTZ, nil
	case prql.TypeDate:
		return encoding.TypeDate, nil
	case prql.TypeTime:
		return encoding.TypeTime, nil
	case prql.TypeJSON:
		return encoding.TypeJSONB, nil
	case prql.TypeUnknown:
		// A user-defined type: resolve the declared name by identity.
		if cat != nil && typeName != "" {
			norm := strings.ToLower(typeName)
			if ct, ok := cat.GetCompositeTypeByName(norm); ok {
				return ct.TypeID, nil
			}
			if et, ok := cat.GetEnumTypeByName(norm); ok {
				return et.TypeID, nil
			}
		}
		return 0, fmt.Errorf("%w: unknown type %q", catalog.ErrUnknownType, typeName)
	default:
		// array, tuple, range, and null have no concrete storage encoding yet;
		// reject them explicitly rather than coercing silently.
		return 0, fmt.Errorf("%w: type %s", exec.ErrUnimplemented, t)
	}
}
