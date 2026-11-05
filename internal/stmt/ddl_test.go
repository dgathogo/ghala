package stmt

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Applying create enum, create type, create table, create index, drop table, drop index to catalog and WAL.

func TestExecuteCreateEnum(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	stmt := compileDDL(t, cat, `create enum UserRole { admin = 0, member = 1, guest = 2 }`)
	if err := exec.Execute(stmt); err != nil {
		t.Fatalf("execute DDL error: %v", err)
	}

	enum, ok := cat.GetEnumTypeByName("userrole")
	if !ok {
		t.Fatalf("expected enum 'userrole' in catalog")
	}
	if len(enum.Values()) != 3 || enum.Values()[0] != "admin" {
		t.Errorf("enum values mismatch: %v", enum.Values())
	}
}

func TestExecuteCreateType(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	stmt := compileDDL(t, cat, `create type Address { street = text, city = text, zip = int }`)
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

func TestExecuteCreateTableRejectsUnsupportedDefault(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// A temporal literal is not a supported default value type.
	stmt := compileDDL(t, cat, `create table t { at = timestamp default @2026-01-01 }`)
	if err := exec.Execute(stmt); err == nil {
		t.Error("expected an error for an unsupported default value type")
	}
}

func TestExecuteCreateIfNotExists(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// Table: the first create is real, the second is a no-op.
	create := compileDDL(t, cat, `create table if not exists users { id = int primary_key, name = text }`)
	if err := exec.Execute(create); err != nil {
		t.Fatalf("first create table: %v", err)
	}
	if _, ok := cat.GetTableByName("users"); !ok {
		t.Fatal("expected table users after create")
	}
	again := compileDDL(t, cat, `create table if not exists users { id = int primary_key, name = text }`)
	if err := exec.Execute(again); err != nil {
		t.Fatalf("second create table (if not exists): %v", err)
	}

	// Without the clause, a duplicate create is an error.
	dup := compileDDL(t, cat, `create table users { id = int primary_key }`)
	if err := exec.Execute(dup); err == nil {
		t.Error("expected an error for a duplicate create table without if not exists")
	}

	// Index: the first create is real, the second is a no-op.
	createIdx := compileDDL(t, cat, `create index if not exists idx_users_name on users { name }`)
	if err := exec.Execute(createIdx); err != nil {
		t.Fatalf("first create index: %v", err)
	}
	if _, ok := cat.GetIndexByName("idx_users_name"); !ok {
		t.Fatal("expected index idx_users_name after create")
	}
	againIdx := compileDDL(t, cat, `create index if not exists idx_users_name on users { name }`)
	if err := exec.Execute(againIdx); err != nil {
		t.Fatalf("second create index (if not exists): %v", err)
	}

	dupIdx := compileDDL(t, cat, `create index idx_users_name on users { name }`)
	if err := exec.Execute(dupIdx); err == nil {
		t.Error("expected an error for a duplicate create index without if not exists")
	}
}

func TestExecuteCreateTableForeignKey(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	if err := exec.Execute(compileDDL(t, cat, `create table playlists { id = int primary_key }`)); err != nil {
		t.Fatalf("create playlists: %v", err)
	}
	if err := exec.Execute(compileDDL(t, cat, `create table playlist_items {
		id = int primary_key,
		playlist_id = int not_null references playlists(id) on delete cascade
	}`)); err != nil {
		t.Fatalf("create playlist_items: %v", err)
	}

	tbl, ok := cat.GetTableByName("playlist_items")
	if !ok {
		t.Fatal("playlist_items missing")
	}
	cols, _ := cat.GetColumnsByTableID(tbl.TableID)
	fk := cols[1].ForeignKey
	if fk == nil || fk.RefTable != "playlists" || fk.RefColumn != "id" || fk.OnDelete != catalog.DeleteCascade {
		t.Fatalf("playlist_id foreign key = %+v", fk)
	}

	refs := cat.ForeignKeysReferencing("playlists")
	if len(refs) != 1 || refs[0].ChildTable != "playlist_items" ||
		refs[0].ChildColumn != "playlist_id" || refs[0].OnDelete != catalog.DeleteCascade {
		t.Errorf("ForeignKeysReferencing = %+v", refs)
	}
}

func TestExecuteCreateTableForeignKeyActions(t *testing.T) {
	for _, tc := range []struct {
		clause string
		want   catalog.DeleteAction
	}{
		{"references p(id)", catalog.DeleteNoAction},
		{"references p(id) on delete cascade", catalog.DeleteCascade},
		{"references p(id) on delete restrict", catalog.DeleteRestrict},
		{"references p(id) on delete set null", catalog.DeleteSetNull},
		{"references p(id) on delete no action", catalog.DeleteNoAction},
	} {
		t.Run(tc.clause, func(t *testing.T) {
			cat := catalog.NewCatalog()
			exec := NewDDLExecutor(cat, nil, nil, 1)
			if err := exec.Execute(compileDDL(t, cat, `create table p { id = int primary_key }`)); err != nil {
				t.Fatalf("create p: %v", err)
			}
			create := `create table c { id = int primary_key, pid = int ` + tc.clause + ` }`
			if err := exec.Execute(compileDDL(t, cat, create)); err != nil {
				t.Fatalf("create c: %v", err)
			}
			tbl, _ := cat.GetTableByName("c")
			cols, _ := cat.GetColumnsByTableID(tbl.TableID)
			if got := cols[1].ForeignKey.OnDelete; got != tc.want {
				t.Errorf("on_delete = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestExecuteCreateTableForeignKeySelfReference(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	if err := exec.Execute(compileDDL(t, cat, `create table nodes {
		id = int primary_key,
		parent_id = int references nodes(id) on delete cascade
	}`)); err != nil {
		t.Fatalf("create nodes: %v", err)
	}
	refs := cat.ForeignKeysReferencing("nodes")
	if len(refs) != 1 || refs[0].ChildTable != "nodes" || refs[0].ChildColumn != "parent_id" {
		t.Errorf("ForeignKeysReferencing = %+v", refs)
	}
}

func TestExecuteCreateTableForeignKeyErrors(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// The referenced table does not exist.
	if err := exec.Execute(compileDDL(t, cat, `create table c { id = int references nope(id) }`)); err == nil {
		t.Error("expected an error for a missing referenced table")
	}

	if err := exec.Execute(compileDDL(t, cat, `create table p { id = int primary_key }`)); err != nil {
		t.Fatalf("create p: %v", err)
	}
	// The referenced column does not exist.
	if err := exec.Execute(compileDDL(t, cat, `create table c { id = int references p(nope) }`)); err == nil {
		t.Error("expected an error for a missing referenced column")
	}
}

func TestExecuteAlterTableAddColumn(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	if err := exec.Execute(compileDDL(t, cat, `create table users { id = int primary_key, name = text }`)); err != nil {
		t.Fatalf("create users: %v", err)
	}
	if err := exec.Execute(compileDDL(t, cat, `alter table users add age = int`)); err != nil {
		t.Fatalf("alter add column: %v", err)
	}

	tbl, _ := cat.GetTableByName("users")
	cols, _ := cat.GetColumnsByTableID(tbl.TableID)
	if len(cols) != 3 || cat.ColumnName(&cols[2]) != "age" {
		t.Fatalf("columns after alter = %+v", cols)
	}

	// A duplicate column name is rejected.
	if err := exec.Execute(compileDDL(t, cat, `alter table users add age = int`)); err == nil {
		t.Error("expected an error for a duplicate column")
	}
	// A missing table is rejected.
	if err := exec.Execute(compileDDL(t, cat, `alter table nope add x = int`)); err == nil {
		t.Error("expected an error for a missing table")
	}
	// Key/unique/identity columns cannot be added.
	if err := exec.Execute(compileDDL(t, cat, `alter table users add pk = int primary_key`)); err == nil {
		t.Error("expected an error for a primary_key column")
	}
}

func TestExecuteDropReferencedTable(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	if err := exec.Execute(compileDDL(t, cat, `create table playlists { id = int primary_key }`)); err != nil {
		t.Fatalf("create playlists: %v", err)
	}
	if err := exec.Execute(compileDDL(t, cat, `create table playlist_items {
		id = int primary_key,
		playlist_id = int references playlists(id)
	}`)); err != nil {
		t.Fatalf("create playlist_items: %v", err)
	}

	// Dropping the referenced parent is rejected.
	if err := exec.Execute(compileDDL(t, cat, `drop table playlists`)); !errors.Is(err, catalog.ErrTableReferenced) {
		t.Fatalf("drop playlists error = %v, want ErrTableReferenced", err)
	}
	if _, ok := cat.GetTableByName("playlists"); !ok {
		t.Error("playlists was dropped despite the rejection")
	}

	// Dropping the child first, then the parent, succeeds.
	if err := exec.Execute(compileDDL(t, cat, `drop table playlist_items`)); err != nil {
		t.Fatalf("drop playlist_items: %v", err)
	}
	if err := exec.Execute(compileDDL(t, cat, `drop table playlists`)); err != nil {
		t.Fatalf("drop playlists after child: %v", err)
	}
}

func TestExecuteCreateTableWithCustomTypes(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// 1. Create enum
	enumStmt := compileDDL(t, cat, `create enum UserRole { admin = 0, member = 1 }`)
	if err := exec.Execute(enumStmt); err != nil {
		t.Fatalf("create enum error: %v", err)
	}

	// 2. Create composite type
	typeStmt := compileDDL(t, cat, `create type Address { street = text, zip = int }`)
	if err := exec.Execute(typeStmt); err != nil {
		t.Fatalf("create type error: %v", err)
	}

	// 3. Create table using both
	tableStmt := compileDDL(
		t,
		cat,
		`create table users { id = int primary_key, name = text not_null, role = UserRole, location = Address }`,
	)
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

	tableStmt := compileDDL(t, cat, `create table customers { id = int primary_key, name = text }`)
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
	stmt := compileDDL(t, cat, `create table bad_table { id = UnknownType }`)
	if err := exec.Execute(stmt); err == nil {
		t.Error("expected error for unknown column type")
	}

	// Duplicate table
	stmtGood := compileDDL(t, cat, `create table my_table { id = int }`)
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

	stmt := compileDDL(t, cat, `
create table all_types {
  c_int = int,
  c_double = float,
  c_string = text,
  c_bool = bool,
  c_uuid = uuid,
  c_time = timestamp,
  c_json = json
}
`)
	if err := exec.Execute(stmt); err != nil {
		t.Fatalf("execute all primitives error: %v", err)
	}

	tbl, ok := cat.GetTableByName("all_types")
	if !ok {
		t.Fatalf("expected all_types table in catalog")
	}
	cols, _ := cat.GetColumnsByTableID(tbl.TableID)
	if len(cols) != 7 {
		t.Errorf("expected 7 columns, got %d", len(cols))
	}
}

func TestExecuteIndexAndDrop(t *testing.T) {
	cat := catalog.NewCatalog()
	exec := NewDDLExecutor(cat, nil, nil, 1)

	// Table
	createTableStmt := compileDDL(t, cat, `create table users { id = int }`)
	if err := exec.Execute(createTableStmt); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// Index
	idxStmt := compileDDL(t, cat, `create index idx_name on users { id }`)
	if err := exec.Execute(idxStmt); err != nil {
		t.Errorf("create index failed: %v", err)
	}

	// Drop index (while the table still exists; dropping the table cascades
	// to its indexes)
	dropIdxStmt := compileDDL(t, cat, `drop index idx_name`)
	if err := exec.Execute(dropIdxStmt); err != nil {
		t.Errorf("drop index failed: %v", err)
	}

	// Drop table
	dropTableStmt := compileDDL(t, cat, `drop table users`)
	if err := exec.Execute(dropTableStmt); err != nil {
		t.Errorf("drop table failed: %v", err)
	}
}
