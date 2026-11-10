// Package informationschema renders the ANSI information_schema virtual
// views (schemata, tables, columns, attributes, enums, telemetry) directly
// from the catalog on every query, without allocating slotted pages or buffer
// frames. Its Scanner adapts a catalog.Catalog into a table.Provider so the
// query engine reads metadata views through the same single data path as
// physical tables.
package informationschema

import (
	"fmt"
	"strings"
	"sync"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
)

// Scanner adapts catalog.Catalog into a table.Provider,
// implementing ANSI information_schema virtual views.
type Scanner struct {
	cat *catalog.Catalog

	// metrics feeds the information_schema.telemetry view. Nil means no
	// collector is attached and the view renders no rows.
	metrics *telemetry.Collector

	// Cache for information schema views to reduce allocations
	mu              sync.RWMutex
	tablesCache     *table.Table
	columnsCache    *table.Table
	attributesCache *table.Table
	enumsCache      *table.Table
}

// NewScanner creates a table.Provider backed by a catalog.Catalog.
func NewScanner(cat *catalog.Catalog) *Scanner {
	return &Scanner{
		cat: cat,
	}
}

// SetMetrics attaches the collector the information_schema.telemetry view
// renders. It must be called before the view is queried; passing nil empties
// the view.
func (p *Scanner) SetMetrics(c *telemetry.Collector) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.metrics = c
}

// GetTable returns a table for user tables or virtual information_schema tables.
func (p *Scanner) GetTable(name string) (table.View, error) {
	tbl, err := p.getVirtual(name)
	if err != nil {
		return nil, err
	}
	return tbl, nil
}

// GetPhysical returns the concrete virtual table for the sanctioned DDL escape
// hatch and physical machinery — never for row access.
func (p *Scanner) GetPhysical(name string) (*table.Table, error) {
	return p.getVirtual(name)
}

func (p *Scanner) getVirtual(name string) (*table.Table, error) {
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

	return table.NewVirtualTable(schema, nil), nil
}

func (p *Scanner) buildSchemataTable() *table.Table {
	return table.NewVirtualTable([]string{"schema_name"}, [][]any{
		{"information_schema"},
		{"public"},
	})
}

func (p *Scanner) buildTablesTable() *table.Table {
	schema := []string{"table_schema", "table_name", "table_type"}
	if p.cat == nil {
		return table.NewVirtualTable(schema, nil)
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

	return table.NewVirtualTable(schema, rows)
}

func (p *Scanner) buildColumnsTable() *table.Table {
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
		return table.NewVirtualTable(schema, nil)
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

	return table.NewVirtualTable(schema, rows)
}

func (p *Scanner) buildAttributesTable() *table.Table {
	schema := []string{
		"udt_name",
		"attribute_name",
		"data_type",
		"ordinal_position",
		"is_nullable",
	}
	if p.cat == nil {
		return table.NewVirtualTable(schema, nil)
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

	return table.NewVirtualTable(schema, rows)
}

func (p *Scanner) buildEnumsTable() *table.Table {
	schema := []string{"enum_name", "value_index", "value_string"}
	if p.cat == nil {
		return table.NewVirtualTable(schema, nil)
	}

	enums := p.cat.EnumTypes()
	var rows [][]any

	for _, et := range enums {
		for idx, val := range et.Values() {
			rows = append(rows, []any{et.Name, int64(idx), val})
		}
	}

	return table.NewVirtualTable(schema, rows)
}

func (p *Scanner) buildTelemetryTable() *table.Table {
	schema := []string{"metric_name", "value", "metric_type"}

	// Rendered from the collector's registry on every query: metric values
	// change between reads, so this view is never cached.
	var rows [][]any
	if p.metrics != nil {
		for _, m := range p.metrics.Snapshot() {
			rows = append(rows, []any{m.Name, m.Value, string(m.Kind)})
		}
	}

	return table.NewVirtualTable(schema, rows)
}

func (p *Scanner) getTablesView() *table.Table {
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

func (p *Scanner) getColumnsView() *table.Table {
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

func (p *Scanner) getAttributesView() *table.Table {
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

func (p *Scanner) getEnumsView() *table.Table {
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

func (p *Scanner) getTelemetryView() *table.Table {
	p.mu.RLock()
	defer p.mu.RUnlock()

	// Built fresh on every query: metric values change between reads.
	return p.buildTelemetryTable()
}

func typeIDToString(typeID encoding.TypeID) string {
	switch typeID {
	case encoding.TypeInt:
		return "INT"
	case encoding.TypeDouble:
		return "DOUBLE"
	case encoding.TypeVarchar:
		return "VARCHAR"
	case encoding.TypeBlob:
		return "BLOB"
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
