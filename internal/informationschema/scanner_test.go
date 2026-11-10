package informationschema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
)

func scannerTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat := catalog.NewCatalog()
	role, err := cat.AddEnumType("UserRole", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("add enum: %v", err)
	}
	addr, err := cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("add composite: %v", err)
	}
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "role", TypeID: role.TypeID},
		{Name: "location", TypeID: addr.TypeID, IsNullable: true},
	}); err != nil {
		t.Fatalf("add table: %v", err)
	}
	return cat
}

func TestScanner_Schemata(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	tbl, err := s.GetTable("information_schema.schemata")
	if err != nil {
		t.Fatalf("get schemata: %v", err)
	}
	if len(tbl.Schema()) != 1 || tbl.Schema()[0] != "schema_name" {
		t.Fatalf("schema = %v, want [schema_name]", tbl.Schema())
	}
	if tbl.RowCount() != 2 {
		t.Fatalf("rows = %d, want 2", tbl.RowCount())
	}
}

func TestScanner_Tables(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	tbl, err := s.GetTable("information_schema.tables")
	if err != nil {
		t.Fatalf("get tables: %v", err)
	}
	if len(tbl.Schema()) != 3 {
		t.Fatalf("schema = %v, want 3 columns", tbl.Schema())
	}
	// The users table must appear as a base table.
	found := false
	rows, err := table.ScanAll(tbl.(*table.Table))
	if err != nil {
		t.Fatalf("scan tables: %v", err)
	}
	for _, row := range rows {
		if row.Values[1] == "users" && row.Values[2] == "BASE TABLE" {
			found = true
		}
	}
	if !found {
		t.Fatalf("users base table not found in %v", rows)
	}
}

func TestScanner_Columns(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	tbl, err := s.GetTable("information_schema.columns")
	if err != nil {
		t.Fatalf("get columns: %v", err)
	}
	// The composite column is reported as one logical column with category COMPOSITE.
	var sawComposite bool
	rows, err := table.ScanAll(tbl.(*table.Table))
	if err != nil {
		t.Fatalf("scan columns: %v", err)
	}
	for _, row := range rows {
		if row.Values[1] == "users" && row.Values[2] == "location" {
			if row.Values[5] != "COMPOSITE" {
				t.Fatalf("location category = %v, want COMPOSITE", row.Values[5])
			}
			sawComposite = true
		}
	}
	if !sawComposite {
		t.Fatal("composite column not reported")
	}
}

func TestScanner_Attributes(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	tbl, err := s.GetTable("information_schema.attributes")
	if err != nil {
		t.Fatalf("get attributes: %v", err)
	}
	if tbl.RowCount() != 2 {
		t.Fatalf("attributes rows = %d, want 2 (street, zip)", tbl.RowCount())
	}
}

func TestScanner_Enums(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	tbl, err := s.GetTable("information_schema.enums")
	if err != nil {
		t.Fatalf("get enums: %v", err)
	}
	if tbl.RowCount() != 2 {
		t.Fatalf("enum rows = %d, want 2", tbl.RowCount())
	}
}

func TestScanner_Telemetry(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	metrics := telemetry.NewCollector()
	metrics.OnPoolHit()
	metrics.RecordError()
	s.SetMetrics(metrics)

	tbl, err := s.GetTable("information_schema.telemetry")
	if err != nil {
		t.Fatalf("get telemetry: %v", err)
	}
	if len(tbl.Schema()) != 3 || tbl.Schema()[0] != "metric_name" {
		t.Fatalf("telemetry schema = %v", tbl.Schema())
	}
	if tbl.RowCount() == 0 {
		t.Fatal("telemetry view has no rows")
	}

	// The view renders the collector's registry live: a second read after new
	// recordings must observe the updated values.
	before := tbl.RowCount()
	metrics.RecordError()
	tbl2, err := s.GetTable("information_schema.telemetry")
	if err != nil {
		t.Fatalf("get telemetry again: %v", err)
	}
	if tbl2.RowCount() != before {
		t.Fatalf("telemetry row count changed: %d -> %d, want stable registry size", before, tbl2.RowCount())
	}
	rows, err := table.ScanAll(tbl2.(*table.Table))
	if err != nil {
		t.Fatalf("scan telemetry: %v", err)
	}
	found := 0
	for _, row := range rows {
		name, _ := row.Values[0].(string)
		if name == "errors_total" {
			found++
			if v, _ := row.Values[1].(int64); v != 2 {
				t.Errorf("errors_total = %d, want 2 (view must not be cached)", v)
			}
		}
	}
	if found != 1 {
		t.Fatalf("errors_total appears %d times in telemetry view", found)
	}
}

func TestScanner_UnknownTable(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	if _, err := s.GetTable("information_schema.unknown"); err == nil {
		t.Fatal("expected error for unknown information_schema table")
	}
}

func TestScanner_UserTableSchema(t *testing.T) {
	s := NewScanner(scannerTestCatalog(t))
	tbl, err := s.GetTable("users")
	if err != nil {
		t.Fatalf("get users: %v", err)
	}
	if len(tbl.Schema()) != 3 || tbl.Schema()[0] != "id" {
		t.Fatalf("users schema = %v, want [id role location]", tbl.Schema())
	}
}

func TestVirtualScanner_NilCatalog(t *testing.T) {
	s := NewScanner(nil)
	if _, err := s.GetTable("users"); err == nil {
		t.Fatal("expected error with nil catalog")
	}
	// Virtual views still resolve with a nil catalog, yielding empty rows.
	tbl, err := s.GetTable("information_schema.tables")
	if err != nil {
		t.Fatalf("get tables with nil catalog: %v", err)
	}
	if tbl.RowCount() != 0 {
		t.Fatalf("nil-catalog tables view rows = %d, want 0", tbl.RowCount())
	}
}

// TestTypeIDToString pins the data_type rendering contract: every storage
// base type renders a SQL-style name, and an unregistered TypeID renders as
// UNKNOWN rather than panicking.
func TestTypeIDToString(t *testing.T) {
	cases := []struct {
		id   encoding.TypeID
		want string
	}{
		{encoding.TypeInt, "INT"},
		{encoding.TypeDouble, "DOUBLE"},
		{encoding.TypeVarchar, "VARCHAR"},
		{encoding.TypeBlob, "BLOB"},
		{encoding.TypeBoolean, "BOOLEAN"},
		{encoding.TypeUUID, "UUID"},
		{encoding.TypeTimestampTZ, "TIMESTAMP"},
		{encoding.TypeDate, "DATE"},
		{encoding.TypeTime, "TIME"},
		{encoding.TypeEnum, "ENUM"},
		{encoding.TypeJSONB, "JSONB"},
		{encoding.TypeComposite, "COMPOSITE"},
		{encoding.TypeID(9999), "UNKNOWN"},
	}
	for _, tc := range cases {
		if got := typeIDToString(tc.id); got != tc.want {
			t.Errorf("typeIDToString(%d) = %q, want %q", tc.id, got, tc.want)
		}
	}
}
