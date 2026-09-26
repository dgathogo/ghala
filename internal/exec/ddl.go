package exec

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// DDLExecutor executes declarative DDL statements against the system catalog and WAL.
type DDLExecutor struct {
	Catalog   *catalog.Catalog
	WALWriter *wal.Writer
	PageIO    storage.IO
	TxID      uint32
	Provider  TableProvider

	// NextPageID, when set, allocates root page IDs for new tables from the
	// engine's durable monotonic watermark. When nil, the ID is derived as one
	// past the highest page the catalog currently references — monotonic within
	// the call, but without a durable watermark.
	NextPageID func() uint32

	// DeferCommit, when set, keeps the executor from writing the WAL terminal
	// commit mark and from flushing pages in place: the enclosing transaction's
	// own Commit/Rollback writes the terminal mark, so a rollback discards the
	// frames at recovery and leaves the main file untouched.
	DeferCommit bool

	// AllocatedPages records the root pages allocated by executed DDL so the
	// caller can register rollback hooks that defer their reclamation.
	AllocatedPages []uint32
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
	case *prql.DropTableStmt:
		return e.executeDropTable(s)
	case *prql.DropIndexStmt:
		return e.executeDropIndex(s)
	case *prql.DropTypeStmt:
		return e.executeDropType(s)
	case *prql.DropEnumStmt:
		return e.executeDropEnum(s)
	default:
		return fmt.Errorf("unsupported DDL statement type %T", stmt)
	}
}

func (e *DDLExecutor) executeCreateEnum(stmt *prql.CreateEnumStmt) error {
	_, err := e.Catalog.AddEnumType(stmt.Name, stmt.Values)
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
		typeID, err := ResolveTypeID(e.Catalog, f.Type)
		if err != nil {
			return err
		}
		cols[i] = catalog.ColumnDef{
			Name:       f.Name,
			TypeID:     typeID,
			IsNullable: !f.NotNull,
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
		typeID, err := ResolveTypeID(e.Catalog, col.Type)
		if err != nil {
			return err
		}
		cols[i] = catalog.ColumnDef{
			Name:       col.Name,
			TypeID:     typeID,
			IsNullable: !col.NotNull,
			IsPrimary:  col.PrimaryKey,
			IsUnique:   col.Unique,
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

	if e.WALWriter != nil {
		_, err := e.Catalog.AddTableDDL(
			e.WALWriter,
			e.PageIO,
			e.TxID,
			stmt.Name,
			rootPageID,
			cols,
			e.DeferCommit,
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

	for _, colPath := range stmt.Columns {
		// If indexing whole composite column, reject with ErrInvalidOperation
		if !strings.Contains(colPath, ".") {
			cols, _ := e.Catalog.GetColumnsByTableID(tbl.TableID)
			for _, col := range cols {
				colCopy := col
				if strings.EqualFold(e.Catalog.ColumnName(&colCopy), colPath) {
					if _, isComp := e.Catalog.GetCompositeTypeByID(col.TypeID); isComp {
						return fmt.Errorf(
							"%w: indexes on whole composite column %q are not supported; index a leaf path instead",
							ErrInvalidOperation,
							colPath,
						)
					}
				}
			}
		}

		// Register on runtime TableData if provider available
		if e.Provider != nil {
			if tData, err := e.Provider.GetTable(stmt.Table); err == nil && tData != nil {
				tData.Indexes = append(tData.Indexes, IndexMeta{
					Name:     stmt.Name,
					Column:   colPath,
					IsUnique: false,
				})
			}
		}
	}

	if e.WALWriter != nil {
		return e.logCatalogPage(catalog.SysIndexesPageID)
	}
	return nil
}

func (e *DDLExecutor) executeDropTable(stmt *prql.DropTableStmt) error {
	tbl, ok := e.Catalog.GetTableByName(stmt.Name)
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

func (e *DDLExecutor) executeDropIndex(_ *prql.DropIndexStmt) error {
	// Drop index in catalog
	return nil
}

func (e *DDLExecutor) executeDropType(stmt *prql.DropTypeStmt) error {
	if err := e.Catalog.DropType(stmt.Name); err != nil {
		return err
	}
	if e.WALWriter != nil {
		return e.logCatalogPage(catalog.SysTypesPageID)
	}
	return nil
}

func (e *DDLExecutor) executeDropEnum(stmt *prql.DropEnumStmt) error {
	if err := e.Catalog.DropType(stmt.Name); err != nil {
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

	// Inside an explicit transaction the terminal commit mark belongs to the
	// transaction itself, and in-place page writes are deferred with it: a
	// rollback must leave neither committed frames nor a mutated main file.
	if e.DeferCommit {
		return nil
	}

	if err := e.WALWriter.Commit(e.TxID); err != nil {
		return err
	}

	if e.PageIO != nil {
		_ = e.PageIO.WritePage(page.ID(pageID), p.Data())
		_ = e.PageIO.Sync()
	}
	return nil
}

// ResolveTypeID resolves a type name string into a catalog TypeID.
func ResolveTypeID(cat *catalog.Catalog, typeName string) (catalog.TypeID, error) {
	norm := strings.ToLower(typeName)
	switch norm {
	case "int", "int64", "int32", "bigint":
		return catalog.TypeInt, nil
	case "float", "double", "float64":
		return catalog.TypeDouble, nil
	case "string", "varchar", "text":
		return catalog.TypeVarchar, nil
	case "bool", "boolean":
		return catalog.TypeBoolean, nil
	case "uuid":
		return catalog.TypeUUID, nil
	case "timestamp", "timestamptz", "timestamp with timezone":
		return catalog.TypeTimestampTZ, nil
	case "decimal":
		return catalog.TypeDecimal, nil
	case "blob":
		return catalog.TypeBlob, nil
	case "json", "jsonb":
		return catalog.TypeJSONB, nil
	default:
		if cat != nil {
			if ct, ok := cat.GetCompositeTypeByName(norm); ok {
				return ct.TypeID, nil
			}
			if et, ok := cat.GetEnumTypeByName(norm); ok {
				// Columns reference the enum's own unified registry TypeID;
				// returning the TypeEnum tag here was the legacy identity-loss bug.
				return et.TypeID, nil
			}
		}
		return 0, fmt.Errorf("unknown type %q", typeName)
	}
}
