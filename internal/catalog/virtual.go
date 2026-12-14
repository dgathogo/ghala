package catalog

import (
	"slices"
	"strings"

	"ghala.dev/internal/prql/ir"
)

// VirtualTableDef describes the fixed schema of an information_schema.* virtual table.
type VirtualTableDef struct {
	Name    string
	Columns []ir.Column
}

func makeVirtualCols(specs ...struct {
	name string
	typ  ir.Type
},
) []ir.Column {
	cols := make([]ir.Column, len(specs))
	for i, s := range specs {
		cols[i] = ir.Column{
			Name:     s.name,
			Segments: []string{s.name},
			Type:     s.typ,
		}
	}
	return cols
}

type vColSpec = struct {
	name string
	typ  ir.Type
}

var virtualTables = []VirtualTableDef{
	{
		Name: "information_schema.tables",
		Columns: makeVirtualCols(
			vColSpec{"table_name", ir.TypeText},
			vColSpec{"table_type", ir.TypeText},
			vColSpec{"row_format", ir.TypeText},
			vColSpec{"root_page_id", ir.TypeInt},
			vColSpec{"column_count", ir.TypeInt},
			vColSpec{"sequence_val", ir.TypeInt},
		),
	},
	{
		Name: "information_schema.columns",
		Columns: makeVirtualCols(
			vColSpec{"table_name", ir.TypeText},
			vColSpec{"column_name", ir.TypeText},
			vColSpec{"ordinal_position", ir.TypeInt},
			vColSpec{"data_type", ir.TypeText},
			vColSpec{"is_nullable", ir.TypeBool},
			vColSpec{"is_primary_key", ir.TypeBool},
			vColSpec{"is_autoincrement", ir.TypeBool},
			vColSpec{"is_unique", ir.TypeBool},
			vColSpec{"default_expr", ir.TypeText},
		),
	},
	{
		Name: "information_schema.indexes",
		Columns: makeVirtualCols(
			vColSpec{"index_name", ir.TypeText},
			vColSpec{"table_name", ir.TypeText},
			vColSpec{"index_type", ir.TypeText},
			vColSpec{"is_unique", ir.TypeBool},
			vColSpec{"tokenizer", ir.TypeText},
			vColSpec{"columns", ir.TypeText},
			vColSpec{"include_columns", ir.TypeText},
			vColSpec{"root_page_id", ir.TypeInt},
		),
	},
	{
		Name: "information_schema.views",
		Columns: makeVirtualCols(
			vColSpec{"view_name", ir.TypeText},
			vColSpec{"definition", ir.TypeText},
			vColSpec{"column_count", ir.TypeInt},
		),
	},
	{
		Name: "information_schema.types",
		Columns: makeVirtualCols(
			vColSpec{"type_name", ir.TypeText},
			vColSpec{"kind", ir.TypeText},
			vColSpec{"definition", ir.TypeText},
			vColSpec{"field_count", ir.TypeInt},
		),
	},
	{
		Name: "information_schema.enum_values",
		Columns: makeVirtualCols(
			vColSpec{"enum_name", ir.TypeText},
			vColSpec{"enum_id", ir.TypeInt},
			vColSpec{"member_name", ir.TypeText},
			vColSpec{"ordinal", ir.TypeInt},
		),
	},
	{
		Name: "information_schema.foreign_keys",
		Columns: makeVirtualCols(
			vColSpec{"table_name", ir.TypeText},
			vColSpec{"column_name", ir.TypeText},
			vColSpec{"referenced_table", ir.TypeText},
			vColSpec{"referenced_column", ir.TypeText},
			vColSpec{"on_delete", ir.TypeText},
		),
	},
	{
		Name: "information_schema.constraints",
		Columns: makeVirtualCols(
			vColSpec{"table_name", ir.TypeText},
			vColSpec{"constraint_name", ir.TypeText},
			vColSpec{"constraint_type", ir.TypeText},
			vColSpec{"definition", ir.TypeText},
		),
	},
	{
		Name: "information_schema.telemetry",
		Columns: makeVirtualCols(
			vColSpec{"metric", ir.TypeText},
			vColSpec{"value", ir.TypeInt},
		),
	},
	{
		Name: "information_schema.storage",
		Columns: makeVirtualCols(
			vColSpec{"object_name", ir.TypeText},
			vColSpec{"table_name", ir.TypeText},
			vColSpec{"kind", ir.TypeText},
			vColSpec{"root_page_id", ir.TypeInt},
			vColSpec{"page_count", ir.TypeInt},
			vColSpec{"leaf_pages", ir.TypeInt},
			vColSpec{"interior_pages", ir.TypeInt},
			vColSpec{"tree_height", ir.TypeInt},
			vColSpec{"approx_fill_pct", ir.TypeFloat},
			vColSpec{"bytes", ir.TypeInt},
		),
	},
	{
		Name: "information_schema.active_readers",
		Columns: makeVirtualCols(
			vColSpec{"reader_id", ir.TypeInt},
			vColSpec{"snapshot_lsn", ir.TypeInt},
			vColSpec{"age_ms", ir.TypeInt},
			vColSpec{"blocking_checkpoint_stage1", ir.TypeBool},
			vColSpec{"blocking_wal_reset", ir.TypeBool},
			vColSpec{"is_self", ir.TypeBool},
			vColSpec{"stack", ir.TypeText},
		),
	},
	{
		Name: "information_schema.slow_queries",
		Columns: makeVirtualCols(
			vColSpec{"timestamp_utc", ir.TypeText},
			vColSpec{"active_duration_ms", ir.TypeInt},
			vColSpec{"total_lifetime_ms", ir.TypeInt},
			vColSpec{"stmt_kind", ir.TypeText},
			vColSpec{"plan_cache_hit", ir.TypeBool},
			vColSpec{"rows", ir.TypeInt},
			vColSpec{"pages_read", ir.TypeInt},
			vColSpec{"peak_work_mem_bytes", ir.TypeInt},
			vColSpec{"error_code", ir.TypeText},
			vColSpec{"query", ir.TypeText},
		),
	},
}

var virtualTableByName = func() map[string]int {
	m := make(map[string]int, len(virtualTables))
	for i := range virtualTables {
		m[virtualTables[i].Name] = i
	}
	return m
}()

func cloneVirtualTable(vt *VirtualTableDef) *VirtualTableDef {
	cols := make([]ir.Column, len(vt.Columns))
	for i, c := range vt.Columns {
		c.Segments = slices.Clone(c.Segments)
		cols[i] = c
	}
	return &VirtualTableDef{
		Name:    vt.Name,
		Columns: cols,
	}
}

// LookupVirtualTable returns the authoritative schema descriptor for an
// information_schema.* virtual relation, or false if name is not a virtual table.
func LookupVirtualTable(name string) (*VirtualTableDef, bool) {
	idx, ok := virtualTableByName[strings.ToLower(name)]
	if !ok {
		return nil, false
	}
	return cloneVirtualTable(&virtualTables[idx]), true
}
