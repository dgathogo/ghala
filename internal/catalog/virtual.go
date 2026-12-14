package catalog

import (
	"slices"
	"strings"

	"ghala.dev/internal/prql"
)

// VirtualTableDef describes the fixed schema of an information_schema.* virtual table.
type VirtualTableDef struct {
	Name    string
	Columns []prql.Column
}

func makeVirtualCols(specs ...struct {
	name string
	typ  prql.Type
},
) []prql.Column {
	cols := make([]prql.Column, len(specs))
	for i, s := range specs {
		cols[i] = prql.Column{
			Name:     s.name,
			Segments: []string{s.name},
			Type:     s.typ,
		}
	}
	return cols
}

type vColSpec = struct {
	name string
	typ  prql.Type
}

var virtualTables = []VirtualTableDef{
	{
		Name: "information_schema.tables",
		Columns: makeVirtualCols(
			vColSpec{"table_name", prql.TypeText},
			vColSpec{"table_type", prql.TypeText},
			vColSpec{"row_format", prql.TypeText},
			vColSpec{"root_page_id", prql.TypeInt},
			vColSpec{"column_count", prql.TypeInt},
			vColSpec{"sequence_val", prql.TypeInt},
		),
	},
	{
		Name: "information_schema.columns",
		Columns: makeVirtualCols(
			vColSpec{"table_name", prql.TypeText},
			vColSpec{"column_name", prql.TypeText},
			vColSpec{"ordinal_position", prql.TypeInt},
			vColSpec{"data_type", prql.TypeText},
			vColSpec{"is_nullable", prql.TypeBool},
			vColSpec{"is_primary_key", prql.TypeBool},
			vColSpec{"is_autoincrement", prql.TypeBool},
			vColSpec{"is_unique", prql.TypeBool},
			vColSpec{"default_expr", prql.TypeText},
		),
	},
	{
		Name: "information_schema.indexes",
		Columns: makeVirtualCols(
			vColSpec{"index_name", prql.TypeText},
			vColSpec{"table_name", prql.TypeText},
			vColSpec{"index_type", prql.TypeText},
			vColSpec{"is_unique", prql.TypeBool},
			vColSpec{"tokenizer", prql.TypeText},
			vColSpec{"columns", prql.TypeText},
			vColSpec{"include_columns", prql.TypeText},
			vColSpec{"root_page_id", prql.TypeInt},
		),
	},
	{
		Name: "information_schema.views",
		Columns: makeVirtualCols(
			vColSpec{"view_name", prql.TypeText},
			vColSpec{"definition", prql.TypeText},
			vColSpec{"column_count", prql.TypeInt},
		),
	},
	{
		Name: "information_schema.types",
		Columns: makeVirtualCols(
			vColSpec{"type_name", prql.TypeText},
			vColSpec{"kind", prql.TypeText},
			vColSpec{"definition", prql.TypeText},
			vColSpec{"field_count", prql.TypeInt},
		),
	},
	{
		Name: "information_schema.enum_values",
		Columns: makeVirtualCols(
			vColSpec{"enum_name", prql.TypeText},
			vColSpec{"enum_id", prql.TypeInt},
			vColSpec{"member_name", prql.TypeText},
			vColSpec{"ordinal", prql.TypeInt},
		),
	},
	{
		Name: "information_schema.foreign_keys",
		Columns: makeVirtualCols(
			vColSpec{"table_name", prql.TypeText},
			vColSpec{"column_name", prql.TypeText},
			vColSpec{"referenced_table", prql.TypeText},
			vColSpec{"referenced_column", prql.TypeText},
			vColSpec{"on_delete", prql.TypeText},
		),
	},
	{
		Name: "information_schema.constraints",
		Columns: makeVirtualCols(
			vColSpec{"table_name", prql.TypeText},
			vColSpec{"constraint_name", prql.TypeText},
			vColSpec{"constraint_type", prql.TypeText},
			vColSpec{"definition", prql.TypeText},
		),
	},
	{
		Name: "information_schema.telemetry",
		Columns: makeVirtualCols(
			vColSpec{"metric", prql.TypeText},
			vColSpec{"value", prql.TypeInt},
		),
	},
	{
		Name: "information_schema.storage",
		Columns: makeVirtualCols(
			vColSpec{"object_name", prql.TypeText},
			vColSpec{"table_name", prql.TypeText},
			vColSpec{"kind", prql.TypeText},
			vColSpec{"root_page_id", prql.TypeInt},
			vColSpec{"page_count", prql.TypeInt},
			vColSpec{"leaf_pages", prql.TypeInt},
			vColSpec{"interior_pages", prql.TypeInt},
			vColSpec{"tree_height", prql.TypeInt},
			vColSpec{"approx_fill_pct", prql.TypeFloat},
			vColSpec{"bytes", prql.TypeInt},
		),
	},
	{
		Name: "information_schema.active_readers",
		Columns: makeVirtualCols(
			vColSpec{"reader_id", prql.TypeInt},
			vColSpec{"snapshot_lsn", prql.TypeInt},
			vColSpec{"age_ms", prql.TypeInt},
			vColSpec{"blocking_checkpoint_stage1", prql.TypeBool},
			vColSpec{"blocking_wal_reset", prql.TypeBool},
			vColSpec{"is_self", prql.TypeBool},
			vColSpec{"stack", prql.TypeText},
		),
	},
	{
		Name: "information_schema.slow_queries",
		Columns: makeVirtualCols(
			vColSpec{"timestamp_utc", prql.TypeText},
			vColSpec{"active_duration_ms", prql.TypeInt},
			vColSpec{"total_lifetime_ms", prql.TypeInt},
			vColSpec{"stmt_kind", prql.TypeText},
			vColSpec{"plan_cache_hit", prql.TypeBool},
			vColSpec{"rows", prql.TypeInt},
			vColSpec{"pages_read", prql.TypeInt},
			vColSpec{"peak_work_mem_bytes", prql.TypeInt},
			vColSpec{"error_code", prql.TypeText},
			vColSpec{"query", prql.TypeText},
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
	cols := make([]prql.Column, len(vt.Columns))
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

// VirtualTables returns all authoritative information_schema.* virtual table descriptors.
func VirtualTables() []*VirtualTableDef {
	out := make([]*VirtualTableDef, len(virtualTables))
	for i := range virtualTables {
		out[i] = cloneVirtualTable(&virtualTables[i])
	}
	return out
}
