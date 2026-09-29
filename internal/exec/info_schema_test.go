package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Tests ANSI information_schema Virtual Tables:
// 1. information_schema.schemata (schema_name)
// 2. information_schema.tables (table_schema, table_name, table_type)
// 3. information_schema.columns (table_schema, table_name, column_name, ordinal_position, data_type, is_nullable)

func setupTestCatalogWithTables(t *testing.T) *catalog.Catalog {
	cat := catalog.NewCatalog()

	// Add enum type 'UserRole' (stored case-folded per A2)
	roleEnum, err := cat.AddEnumType("UserRole", []string{"admin", "member", "guest"})
	if err != nil {
		t.Fatalf("failed to add enum: %v", err)
	}

	// Add composite type 'Address'
	compType, err := cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("failed to add composite type: %v", err)
	}

	// Add user table 'users' with primitive, enum, and composite columns
	_, err = cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "role", TypeID: roleEnum.TypeID, IsNullable: false}, // columns reference the enum's own TypeID
		{Name: "location", TypeID: compType.TypeID, IsNullable: true},
	})
	if err != nil {
		t.Fatalf("failed to add users table: %v", err)
	}

	// Add user table 'orders'
	_, err = cat.AddTable("orders", 11, []catalog.ColumnDef{
		{Name: "order_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "total", TypeID: encoding.TypeDouble, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("failed to add orders table: %v", err)
	}

	return cat
}

func TestInformationSchemaSchemata(t *testing.T) {
	cat := setupTestCatalogWithTables(t)
	provider := NewCatalogTableProvider(cat)

	input := `from information_schema.schemata | select { schema_name } | sort { schema_name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, provider, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var schemas []string
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		schemas = append(schemas, tuple.Values[0].(string))
	}

	if len(schemas) != 2 {
		t.Fatalf("expected 2 schemas, got %d (%v)", len(schemas), schemas)
	}
	if schemas[0] != "information_schema" || schemas[1] != "public" {
		t.Errorf("schemas mismatch: %v", schemas)
	}
}

func TestInformationSchemaTables(t *testing.T) {
	cat := setupTestCatalogWithTables(t)
	provider := NewCatalogTableProvider(cat)

	input := `
from information_schema.tables
filter table_type == "BASE TABLE"
select { table_name }
sort { table_name }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, provider, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var tableNames []string
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		tableNames = append(tableNames, tuple.Values[0].(string))
	}

	// Base tables added: orders, users
	if len(tableNames) != 2 {
		t.Fatalf("expected 2 base tables, got %d (%v)", len(tableNames), tableNames)
	}
	if tableNames[0] != "orders" || tableNames[1] != "users" {
		t.Errorf("table names mismatch: %v", tableNames)
	}
}

func TestInformationSchemaColumns(t *testing.T) {
	cat := setupTestCatalogWithTables(t)
	provider := NewCatalogTableProvider(cat)

	input := `
from information_schema.columns
filter table_name == "users"
select { column_name, ordinal_position, data_type, type_category, is_nullable }
sort { ordinal_position }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, provider, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var colNames []string
	var colTypes []string
	var categories []string
	var nullables []string

	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		colNames = append(colNames, tuple.Values[0].(string))
		colTypes = append(colTypes, tuple.Values[2].(string))
		categories = append(categories, tuple.Values[3].(string))
		nullables = append(nullables, tuple.Values[4].(string))
	}

	// 4 logical columns: id, name, role, location (composite is not decomposed!)
	if len(colNames) != 4 {
		t.Fatalf("expected 4 logical columns for users, got %d (%v)", len(colNames), colNames)
	}

	expectedCols := []string{"id", "name", "role", "location"}
	expectedTypes := []string{"INT", "VARCHAR", "userrole", "address"}
	expectedCategories := []string{"PRIMITIVE", "PRIMITIVE", "ENUM", "COMPOSITE"}
	expectedNull := []string{"NO", "NO", "NO", "YES"}

	for i := range expectedCols {
		if colNames[i] != expectedCols[i] {
			t.Errorf("[%d] colName got %q, want %q", i, colNames[i], expectedCols[i])
		}
		if colTypes[i] != expectedTypes[i] {
			t.Errorf("[%d] colType got %q, want %q", i, colTypes[i], expectedTypes[i])
		}
		if categories[i] != expectedCategories[i] {
			t.Errorf("[%d] category got %q, want %q", i, categories[i], expectedCategories[i])
		}
		if nullables[i] != expectedNull[i] {
			t.Errorf("[%d] nullable got %q, want %q", i, nullables[i], expectedNull[i])
		}
	}
}

func TestInformationSchemaAttributes(t *testing.T) {
	cat := setupTestCatalogWithTables(t)
	provider := NewCatalogTableProvider(cat)

	input := `
from information_schema.attributes
	filter udt_name == "address"
select { attribute_name, data_type, ordinal_position, is_nullable }
sort { ordinal_position }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, provider, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var attrNames []string
	var attrTypes []string
	var ordinals []int64
	var nullables []string
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		attrNames = append(attrNames, tuple.Values[0].(string))
		attrTypes = append(attrTypes, tuple.Values[1].(string))
		ordinals = append(ordinals, tuple.Values[2].(int64))
		nullables = append(nullables, tuple.Values[3].(string))
	}

	if len(attrNames) != 2 {
		t.Fatalf("expected 2 composite attributes, got %d (%v)", len(attrNames), attrNames)
	}
	if attrNames[0] != "street" || attrTypes[0] != "VARCHAR" || ordinals[0] != 1 || nullables[0] != "NO" {
		t.Errorf("attr 0 mismatch: %v, %v, %v, %v", attrNames[0], attrTypes[0], ordinals[0], nullables[0])
	}
	if attrNames[1] != "zip" || attrTypes[1] != "INT" || ordinals[1] != 2 || nullables[1] != "NO" {
		t.Errorf("attr 1 mismatch: %v, %v, %v, %v", attrNames[1], attrTypes[1], ordinals[1], nullables[1])
	}
}

func TestInformationSchemaEnums(t *testing.T) {
	cat := setupTestCatalogWithTables(t)
	provider := NewCatalogTableProvider(cat)

	input := `
from information_schema.enums
	filter enum_name == "userrole"
select { value_index, value_string }
sort { value_index }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, provider, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var indices []int64
	var values []string
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		indices = append(indices, tuple.Values[0].(int64))
		values = append(values, tuple.Values[1].(string))
	}

	if len(values) != 3 {
		t.Fatalf("expected 3 enum values, got %d (%v)", len(values), values)
	}
	expectedVals := []string{"admin", "member", "guest"}
	for i := range expectedVals {
		if indices[i] != int64(i) {
			t.Errorf("[%d] index got %d, want %d", i, indices[i], i)
		}
		if values[i] != expectedVals[i] {
			t.Errorf("[%d] value got %q, want %q", i, values[i], expectedVals[i])
		}
	}
}

func TestInformationSchemaTelemetry(t *testing.T) {
	cat := setupTestCatalogWithTables(t)
	provider := NewCatalogTableProvider(cat)

	input := `
from information_schema.telemetry
filter metric_name == "pages_read_total" or metric_name == "goroutines_active"
select { metric_name, metric_type }
sort { metric_name }
`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	plan, err := BuildPlan(stmt, provider, nil)
	if err != nil {
		t.Fatalf("build plan error: %v", err)
	}

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var metricNames []string
	var metricTypes []string
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		metricNames = append(metricNames, tuple.Values[0].(string))
		metricTypes = append(metricTypes, tuple.Values[1].(string))
	}

	if len(metricNames) != 2 {
		t.Fatalf("expected 2 metrics, got %d (%v)", len(metricNames), metricNames)
	}
	if metricNames[0] != "goroutines_active" || metricTypes[0] != "gauge" {
		t.Errorf("metric 0 mismatch: %s, %s", metricNames[0], metricTypes[0])
	}
	if metricNames[1] != "pages_read_total" || metricTypes[1] != "counter" {
		t.Errorf("metric 1 mismatch: %s, %s", metricNames[1], metricTypes[1])
	}
}

func TestInformationSchemaUnknownTable(t *testing.T) {
	cat := setupTestCatalogWithTables(t)
	provider := NewCatalogTableProvider(cat)

	_, err := provider.GetTable("information_schema.unknown_table")
	if err == nil {
		t.Error("expected error for unknown information_schema table")
	}
}
