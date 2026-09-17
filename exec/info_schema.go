package exec

import (
	"fmt"
	"strings"

	"zenithdb/catalog"
)

// CatalogTableProvider adapts catalog.Catalog into an exec.TableProvider,
// implementing ANSI information_schema virtual views.
type CatalogTableProvider struct {
	cat *catalog.Catalog
}

// NewCatalogTableProvider creates a TableProvider backed by a catalog.Catalog.
func NewCatalogTableProvider(cat *catalog.Catalog) *CatalogTableProvider {
	return &CatalogTableProvider{cat: cat}
}

// GetTable returns TableData for user tables or virtual information_schema tables.
func (p *CatalogTableProvider) GetTable(name string) (*TableData, error) {
	lowerName := strings.ToLower(name)

	switch lowerName {
	case "information_schema.schemata", "schemata":
		return p.buildSchemataTable(), nil
	case "information_schema.tables", "tables":
		return p.buildTablesTable(), nil
	case "information_schema.columns", "columns":
		return p.buildColumnsTable(), nil
	case "information_schema.enums", "enums":
		return p.buildEnumsTable(), nil
	case "information_schema.types", "types":
		return p.buildTypesTable(), nil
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

	return &TableData{
		Schema: schema,
		Rows:   nil,
	}, nil
}

func (p *CatalogTableProvider) buildSchemataTable() *TableData {
	return &TableData{
		Schema: []string{"schema_name"},
		Rows: [][]any{
			{"information_schema"},
			{"public"},
		},
	}
}

func (p *CatalogTableProvider) buildTablesTable() *TableData {
	schema := []string{"table_schema", "table_name", "table_type"}
	if p.cat == nil {
		return &TableData{Schema: schema}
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

	return &TableData{
		Schema: schema,
		Rows:   rows,
	}
}

func (p *CatalogTableProvider) buildColumnsTable() *TableData {
	schema := []string{
		"table_schema",
		"table_name",
		"column_name",
		"ordinal_position",
		"data_type",
		"is_nullable",
	}
	if p.cat == nil {
		return &TableData{Schema: schema}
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
			colType := typeIDToString(col.TypeID)
			isNullable := "NO"
			if col.IsNullable {
				isNullable = "YES"
			}

			rows = append(rows, []any{
				tblSchema,
				tblName,
				colName,
				int64(colIdx + 1),
				colType,
				isNullable,
			})
		}
	}

	return &TableData{
		Schema: schema,
		Rows:   rows,
	}
}

func (p *CatalogTableProvider) buildEnumsTable() *TableData {
	schema := []string{"enum_name", "value_index", "value_string"}
	if p.cat == nil {
		return &TableData{Schema: schema}
	}

	enums := p.cat.EnumTypes()
	var rows [][]any

	for _, et := range enums {
		for idx, val := range et.Values {
			rows = append(rows, []any{et.Name, int64(idx), val})
		}
	}

	return &TableData{
		Schema: schema,
		Rows:   rows,
	}
}

func (p *CatalogTableProvider) buildTypesTable() *TableData {
	schema := []string{"type_name", "field_name", "field_type", "ordinal_position"}
	if p.cat == nil {
		return &TableData{Schema: schema}
	}

	compTypes := p.cat.CompositeTypes()
	var rows [][]any

	for _, ct := range compTypes {
		for idx, f := range ct.Fields {
			rows = append(rows, []any{
				ct.Name,
				f.Name,
				typeIDToString(f.TypeID),
				int64(idx + 1),
			})
		}
	}

	return &TableData{
		Schema: schema,
		Rows:   rows,
	}
}

func typeIDToString(typeID catalog.TypeID) string {
	switch typeID {
	case catalog.TypeInt:
		return "INT"
	case catalog.TypeDouble:
		return "DOUBLE"
	case catalog.TypeVarchar:
		return "VARCHAR"
	case catalog.TypeBoolean:
		return "BOOLEAN"
	case catalog.TypeUUID:
		return "UUID"
	case catalog.TypeTimestampTZ:
		return "TIMESTAMP"
	case catalog.TypeDecimal:
		return "DECIMAL"
	case catalog.TypeBlob:
		return "BLOB"
	case catalog.TypeEnum:
		return "ENUM"
	case catalog.TypeJSONB:
		return "JSONB"
	case catalog.TypeComposite:
		return "COMPOSITE"
	default:
		return "UNKNOWN"
	}
}
