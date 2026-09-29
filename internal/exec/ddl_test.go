package exec

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Tests DDL Execution Engine Integration:
// Applying create enum, create type, create table, create index, drop table, drop index to catalog and WAL.

func TestExecuteCreateEnum(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	stmt, err := prql.ParseDDL(`create enum UserRole [ 'admin', 'member', 'guest' ]`)
	if err != nil {
		t.Fatalf("parse DDL error: %v", err)
	}

	if err := exec.Execute(stmt); err != nil {
		t.Fatalf("execute DDL error: %v", err)
	}

	enum, ok := cat.GetEnumTypeByName("userrole")
	if !ok {
		t.Fatalf("expected enum 'userrole' in catalog")
	}
	if len(enum.Values) != 3 || enum.Values[0] != "admin" {
		t.Errorf("enum values mismatch: %v", enum.Values)
	}
}

func TestExecuteCreateType(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	stmt, err := prql.ParseDDL(`
create type Address [
  street: string,
  city: string,
  zip: int64
]
`)
	if err != nil {
		t.Fatalf("parse DDL error: %v", err)
	}

	if err := exec.Execute(stmt); err != nil {
		t.Fatalf("execute DDL error: %v", err)
	}

	comp, ok := cat.GetCompositeTypeByName("address")
	if !ok {
		t.Fatalf("expected composite type 'address' in catalog")
	}
	if len(comp.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(comp.Fields))
	}
	if comp.Fields[0].Name != "street" || comp.Fields[0].TypeID != encoding.TypeVarchar {
		t.Errorf("field 0 mismatch: %+v", comp.Fields[0])
	}
	if comp.Fields[2].Name != "zip" || comp.Fields[2].TypeID != encoding.TypeInt {
		t.Errorf("field 2 mismatch: %+v", comp.Fields[2])
	}
}

func TestExecuteCreateTableWithCustomTypes(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// 1. Create enum
	enumStmt, _ := prql.ParseDDL(`create enum UserRole [ 'admin', 'member' ]`)
	if err := exec.Execute(enumStmt); err != nil {
		t.Fatalf("create enum error: %v", err)
	}

	// 2. Create composite type
	typeStmt, _ := prql.ParseDDL(`create type Address [ street: string, zip: int64 ]`)
	if err := exec.Execute(typeStmt); err != nil {
		t.Fatalf("create type error: %v", err)
	}

	// 3. Create table using both
	tableStmt, _ := prql.ParseDDL(`
create table users [
  id: int64 primary_key,
  name: string not_null,
  role: UserRole,
  location: Address
]
`)
	if err := exec.Execute(tableStmt); err != nil {
		t.Fatalf("create table error: %v", err)
	}

	tbl, ok := cat.GetTableByName("users")
	if !ok {
		t.Fatalf("expected table 'users' in catalog")
	}
	cols, _ := cat.GetColumnsByTableID(tbl.TableID)
	if len(cols) != 4 {
		t.Fatalf("expected 4 columns, got %d", len(cols))
	}
	if cat.ColumnName(&cols[0]) != "id" || cols[0].TypeID != encoding.TypeInt {
		t.Errorf("col 0 mismatch: %+v", cols[0])
	}
	// The role column must reference the enum's own unified TypeID,
	// not the legacy TypeEnum physical tag.
	roleDesc, ok := cat.LookupTypeByName("userrole")
	if !ok || roleDesc.Kind != catalog.TypeKindEnum {
		t.Fatalf("expected enum 'userrole' registered in unified type namespace")
	}
	if cat.ColumnName(&cols[2]) != "role" || cols[2].TypeID != roleDesc.TypeID {
		t.Errorf("col 2 mismatch: %+v (want TypeID %d)", cols[2], roleDesc.TypeID)
	}
}

func TestExecuteCreateTableWithWAL(t *testing.T) {
	tmpDir := t.TempDir()
	walPath := filepath.Join(tmpDir, "test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("open wal writer error: %v", err)
	}
	defer func() { _ = w.Close() }()

	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, w, nil, 42)

	tableStmt, _ := prql.ParseDDL(`create table customers [ id: int64 primary_key, name: string ]`)
	if err := exec.Execute(tableStmt); err != nil {
		t.Fatalf("execute create table error: %v", err)
	}

	// Verify table exists in catalog
	if _, ok := cat.GetTableByName("customers"); !ok {
		t.Fatalf("expected table 'customers' in catalog")
	}

	// Verify WAL has frames written
	data, err := os.ReadFile(walPath)
	if err != nil || len(data) == 0 {
		t.Fatalf("expected non-empty WAL file, err: %v", err)
	}
	rec := wal.AnalyzeWAL(data)
	if !rec.IsCommitted(42) {
		t.Errorf("expected transaction 42 to be committed in WAL")
	}
}

func TestExecuteDDLErrors(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// Unknown column type
	stmt, _ := prql.ParseDDL(`create table bad_table [ id: UnknownType ]`)
	if err := exec.Execute(stmt); err == nil {
		t.Error("expected error for unknown column type")
	}

	// Duplicate table
	stmtGood, _ := prql.ParseDDL(`create table my_table [ id: int64 ]`)
	if err := exec.Execute(stmtGood); err != nil {
		t.Fatalf("unexpected error on first create: %v", err)
	}
	if err := exec.Execute(stmtGood); err == nil {
		t.Error("expected error on duplicate table create")
	}

	// Nil statement
	if err := exec.Execute(nil); err == nil {
		t.Error("expected error for nil statement")
	}

	// Nil catalog
	execNilCat := NewDDLExecutor(nil, nil, nil, 1)
	if err := execNilCat.Execute(stmtGood); err == nil {
		t.Error("expected error for nil catalog")
	}
}

func TestExecuteDDLAllPrimitives(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	stmt, err := prql.ParseDDL(`
create table all_types [
  c_int: int,
  c_double: double,
  c_string: string,
  c_bool: bool,
  c_uuid: uuid,
  c_time: timestamp,
  c_dec: decimal,
  c_blob: blob,
  c_json: json
]
`)
	if err != nil {
		t.Fatalf("parse DDL error: %v", err)
	}
	if err := exec.Execute(stmt); err != nil {
		t.Fatalf("execute all primitives error: %v", err)
	}

	tbl, ok := cat.GetTableByName("all_types")
	if !ok {
		t.Fatalf("expected all_types table in catalog")
	}
	cols, _ := cat.GetColumnsByTableID(tbl.TableID)
	if len(cols) != 9 {
		t.Errorf("expected 9 columns, got %d", len(cols))
	}
}

func TestExecuteIndexAndDrop(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// Table
	createTableStmt, _ := prql.ParseDDL(`create table users [ id: int64 ]`)
	if err := exec.Execute(createTableStmt); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// Index
	idxStmt, _ := prql.ParseDDL(`create index idx_name on users [ id ]`)
	if err := exec.Execute(idxStmt); err != nil {
		t.Errorf("create index failed: %v", err)
	}

	// Drop index (while the table still exists; dropping the table cascades
	// to its indexes)
	dropIdxStmt, _ := prql.ParseDDL(`drop index idx_name`)
	if err := exec.Execute(dropIdxStmt); err != nil {
		t.Errorf("drop index failed: %v", err)
	}

	// Drop table
	dropTableStmt, _ := prql.ParseDDL(`drop table users`)
	if err := exec.Execute(dropTableStmt); err != nil {
		t.Errorf("drop table failed: %v", err)
	}

	// Drop type & enum
	createTypeStmt, _ := prql.ParseDDL(`create type custom_point [ x: int64, y: int64 ]`)
	if err := exec.Execute(createTypeStmt); err != nil {
		t.Fatalf("create type failed: %v", err)
	}
	dropTypeStmt, _ := prql.ParseDDL(`drop type custom_point`)
	if err := exec.Execute(dropTypeStmt); err != nil {
		t.Errorf("drop type failed: %v", err)
	}

	createEnumStmt, _ := prql.ParseDDL(`create enum custom_status [ 'on', 'off' ]`)
	if err := exec.Execute(createEnumStmt); err != nil {
		t.Fatalf("create enum failed: %v", err)
	}
	dropEnumStmt, _ := prql.ParseDDL(`drop enum custom_status`)
	if err := exec.Execute(dropEnumStmt); err != nil {
		t.Errorf("drop enum failed: %v", err)
	}
}

func TestExecuteCreateEnumAndTypeWithWAL(t *testing.T) {
	tmpDir := t.TempDir()
	walPath := filepath.Join(tmpDir, "ddl_pages.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("open wal writer error: %v", err)
	}
	defer func() { _ = w.Close() }()

	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, w, nil, 100)

	// Create Enum with WAL
	enumStmt, _ := prql.ParseDDL(`create enum Color [ 'red', 'green', 'blue' ]`)
	if err := exec.Execute(enumStmt); err != nil {
		t.Fatalf("execute enum with WAL error: %v", err)
	}

	// Create Type with WAL
	typeStmt, _ := prql.ParseDDL(`create type Point [ x: double, y: double ]`)
	if err := exec.Execute(typeStmt); err != nil {
		t.Fatalf("execute type with WAL error: %v", err)
	}

	// Verify WAL records
	data, err := os.ReadFile(walPath)
	if err != nil || len(data) == 0 {
		t.Fatalf("expected non-empty WAL data")
	}
	rec := wal.AnalyzeWAL(data)
	if !rec.IsCommitted(100) {
		t.Errorf("expected tx 100 committed in WAL")
	}
}
