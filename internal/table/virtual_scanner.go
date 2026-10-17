package table

import (
	"fmt"
	"strings"
	"sync"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/telemetry"
)

// VirtualScanner adapts catalog.Catalog into a table.Provider,
// implementing ANSI information_schema virtual views.
type VirtualScanner struct {
	cat *catalog.Catalog

	// Cache for information schema views to reduce allocations
	mu              sync.RWMutex
	tablesCache     *Table
	columnsCache    *Table
	attributesCache *Table
	enumsCache      *Table
	telemetryCache  *Table
}

// NewVirtualScanner creates a table.Provider backed by a catalog.Catalog.
func NewVirtualScanner(cat *catalog.Catalog) *VirtualScanner {
	return &VirtualScanner{
		cat: cat,
	}
}

// GetTable returns a table for user tables or virtual information_schema tables.
func (p *VirtualScanner) GetTable(name string) (View, error) {
	tbl, err := p.getVirtual(name)
	if err != nil {
		return nil, err
	}
	return tbl, nil
}

// GetPhysical returns the concrete virtual table for the sanctioned DDL escape
// hatch and physical machinery — never for row access.
func (p *VirtualScanner) GetPhysical(name string) (*Table, error) {
	return p.getVirtual(name)
}

func (p *VirtualScanner) getVirtual(name string) (*Table, error) {
	lowerName := strings.ToLower(name)

	switch lowerName {
	case "information_schema.schemata", "schemata":
		return p.buildSchemataTable(), nil
	case "information_schema.tables", "tables":
		return p.getTablesView(), nil
	case "information_schema.columns", "columns":
		return p.getColumnsView(), nil
	case "information_schema.attributes", "attributes", "information_schema.types", "types":
		return p.getAttributesView(), nil
	case "information_schema.enums", "enums":
		return p.getEnumsView(), nil
	case "information_schema.telemetry", "telemetry":
		return p.getTelemetryView(), nil
	}

	if strings.HasPrefix(lowerName, "information_schema.") {
		return nil, fmt.Errorf("table not found: %s", name)
	}

	if p.cat == nil {
		return nil, fmt.Errorf("table not found: %s (nil catalog)", name)
	}

	tbl, ok := p.cat.GetTableByName(name)
	if !ok {
		return nil, fmt.Errorf("table not found: %s", name)
	}

	cols, _ := p.cat.GetColumnsByTableID(tbl.TableID)
	schema := make([]string, len(cols))
	for i := range cols {
		schema[i] = p.cat.ColumnName(&cols[i])
	}

	return NewVirtualTable(schema, nil), nil
}

func (p *VirtualScanner) buildSchemataTable() *Table {
	return NewVirtualTable([]string{"schema_name"}, [][]any{
		{"information_schema"},
		{"public"},
	})
}

func (p *VirtualScanner) buildTablesTable() *Table {
	schema := []string{"table_schema", "table_name", "table_type"}
	if p.cat == nil {
		return NewVirtualTable(schema, nil)
	}

	allTables := p.cat.Tables()
	var rows [][]any

	for i := range allTables {
		tbl := &allTables[i]
		tblName := p.cat.TableName(tbl)
		tblSchema := "public"
		tblType := "BASE TABLE"

		if p.cat.IsSystemTable(tbl.TableID) {
			tblSchema = "information_schema"
			tblType = "SYSTEM TABLE"
		}

		rows = append(rows, []any{tblSchema, tblName, tblType})
	}

	return NewVirtualTable(schema, rows)
}

func (p *VirtualScanner) buildColumnsTable() *Table {
	schema := []string{
		"table_schema",
		"table_name",
		"column_name",
		"ordinal_position",
		"data_type",
		"type_category",
		"is_nullable",
	}
	if p.cat == nil {
		return NewVirtualTable(schema, nil)
	}

	allTables := p.cat.Tables()
	var rows [][]any

	for i := range allTables {
		tbl := &allTables[i]
		tblName := p.cat.TableName(tbl)
		tblSchema := "public"
		if p.cat.IsSystemTable(tbl.TableID) {
			tblSchema = "information_schema"
		}

		cols, ok := p.cat.GetColumnsByTableID(tbl.TableID)
		if !ok {
			continue
		}

		for colIdx := range cols {
			col := &cols[colIdx]
			colName := p.cat.ColumnName(col)

			var dataType string
			var typeCategory string

			if comp, ok := p.cat.GetCompositeTypeByID(col.TypeID); ok {
				dataType = comp.Name
				typeCategory = "COMPOSITE"
			} else if et, ok := p.cat.GetEnumTypeByID(col.TypeID); ok {
				dataType = et.Name
				typeCategory = "ENUM"
			} else if kind, kindOK := p.cat.TypeKindOf(col.TypeID); kindOK && kind == catalog.TypeKindEnum {
				dataType = "ENUM"
				typeCategory = "ENUM"
			} else {
				dataType = typeIDToString(col.TypeID)
				typeCategory = "PRIMITIVE"
			}

			isNullable := "NO"
			if col.IsNullable {
				isNullable = "YES"
			}

			rows = append(rows, []any{
				tblSchema,
				tblName,
				colName,
				int64(colIdx + 1),
				dataType,
				typeCategory,
				isNullable,
			})
		}
	}

	return NewVirtualTable(schema, rows)
}

func (p *VirtualScanner) buildAttributesTable() *Table {
	schema := []string{
		"udt_name",
		"attribute_name",
		"data_type",
		"ordinal_position",
		"is_nullable",
	}
	if p.cat == nil {
		return NewVirtualTable(schema, nil)
	}

	compTypes := p.cat.CompositeTypes()
	var rows [][]any

	for _, ct := range compTypes {
		for idx, f := range ct.Fields {
			fType := typeIDToString(f.TypeID)
			if nestedComp, ok := p.cat.GetCompositeTypeByID(f.TypeID); ok {
				fType = nestedComp.Name
			}

			isNull := "NO"
			if !f.NotNull {
				isNull = "YES"
			}

			rows = append(rows, []any{
				ct.Name,
				f.Name,
				fType,
				int64(idx + 1),
				isNull,
			})
		}
	}

	return NewVirtualTable(schema, rows)
}

func (p *VirtualScanner) buildEnumsTable() *Table {
	schema := []string{"enum_name", "value_index", "value_string"}
	if p.cat == nil {
		return NewVirtualTable(schema, nil)
	}

	enums := p.cat.EnumTypes()
	var rows [][]any

	for _, et := range enums {
		for idx, val := range et.Values() {
			rows = append(rows, []any{et.Name, int64(idx), val})
		}
	}

	return NewVirtualTable(schema, rows)
}

func (p *VirtualScanner) buildTelemetryTable() *Table {
	schema := []string{"metric_name", "value", "metric_type"}
	snap := telemetry.Default.Snapshot()

	rows := [][]any{
		{"pages_read_total", safeInt64(snap.PagesReadTotal), "counter"},
		{"pages_written_total", safeInt64(snap.PagesWrittenTotal), "counter"},
		{"pages_evicted_total", safeInt64(snap.PagesEvictedTotal), "counter"},
		{"wal_frames_written_total", safeInt64(snap.WALFramesWrittenTotal), "counter"},
		{"wal_frames_replayed_total", safeInt64(snap.WALFramesReplayedTotal), "counter"},
		{"transactions_committed_total", safeInt64(snap.TransactionsCommittedTotal), "counter"},
		{"transactions_aborted_total", safeInt64(snap.TransactionsAbortedTotal), "counter"},
		{"transactions_active", int64(snap.TransactionsActive), "gauge"},
		{"lock_conflicts_total", safeInt64(snap.LockConflictsTotal), "counter"},
		{"btree_node_splits_total", safeInt64(snap.BTreeNodeSplitsTotal), "counter"},
		{"errors_total", safeInt64(snap.ErrorsTotal), "counter"},
		{"gc_allocations_bytes", safeInt64(snap.GCAllocationsBytes), "gauge"},
		{"goroutines_active", int64(snap.GoroutinesActive), "gauge"},
	}

	return NewVirtualTable(schema, rows)
}

func (p *VirtualScanner) getTablesView() *Table {
	p.mu.RLock()
	cached := p.tablesCache
	p.mu.RUnlock()

	if cached != nil {
		return cached
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// Double-check after acquiring write lock
	if p.tablesCache != nil {
		return p.tablesCache
	}
	p.tablesCache = p.buildTablesTable()
	return p.tablesCache
}

func (p *VirtualScanner) getColumnsView() *Table {
	p.mu.RLock()
	cached := p.columnsCache
	p.mu.RUnlock()

	if cached != nil {
		return cached
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// Double-check after acquiring write lock
	if p.columnsCache != nil {
		return p.columnsCache
	}
	p.columnsCache = p.buildColumnsTable()
	return p.columnsCache
}

func (p *VirtualScanner) getAttributesView() *Table {
	p.mu.RLock()
	cached := p.attributesCache
	p.mu.RUnlock()

	if cached != nil {
		return cached
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// Double-check after acquiring write lock
	if p.attributesCache != nil {
		return p.attributesCache
	}
	p.attributesCache = p.buildAttributesTable()
	return p.attributesCache
}

func (p *VirtualScanner) getEnumsView() *Table {
	p.mu.RLock()
	cached := p.enumsCache
	p.mu.RUnlock()

	if cached != nil {
		return cached
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// Double-check after acquiring write lock
	if p.enumsCache != nil {
		return p.enumsCache
	}
	p.enumsCache = p.buildEnumsTable()
	return p.enumsCache
}

func (p *VirtualScanner) getTelemetryView() *Table {
	p.mu.RLock()
	cached := p.telemetryCache
	p.mu.RUnlock()

	if cached != nil {
		return cached
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// Double-check after acquiring write lock
	if p.telemetryCache != nil {
		return p.telemetryCache
	}
	p.telemetryCache = p.buildTelemetryTable()
	return p.telemetryCache
}

func safeInt64(u uint64) int64 {
	if u > 9_223_372_036_854_775_807 {
		return 9_223_372_036_854_775_807
	}
	return int64(u)
}

func typeIDToString(typeID encoding.TypeID) string {
	switch typeID {
	case encoding.TypeInt:
		return "INT"
	case encoding.TypeDouble:
		return "DOUBLE"
	case encoding.TypeVarchar:
		return "VARCHAR"
	case encoding.TypeBoolean:
		return "BOOLEAN"
	case encoding.TypeUUID:
		return "UUID"
	case encoding.TypeTimestampTZ:
		return "TIMESTAMP"
	case encoding.TypeDate:
		return "DATE"
	case encoding.TypeTime:
		return "TIME"
	case encoding.TypeDecimal:
		return "DECIMAL"
	case encoding.TypeBlob:
		return "BLOB"
	case encoding.TypeEnum:
		return "ENUM"
	case encoding.TypeJSONB:
		return "JSONB"
	case encoding.TypeComposite:
		return "COMPOSITE"
	default:
		return "UNKNOWN"
	}
}
