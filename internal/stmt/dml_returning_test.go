package stmt

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// usersTable builds a two-column users table for the returning tests.
func usersTable(t *testing.T, rows [][]any) *table.Table {
	t.Helper()
	schema := []string{"id", "name"}
	meta := []table.ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
	}
	if rows == nil {
		return newTestTable(t, schema, meta)
	}
	return newSeededTable(t, schema, meta, rows)
}

// TestDMLExecute_InsertReturning confirms that `insert … returning { … }`
// projects the inserted rows into ReturningColumns/ReturningRows.
func TestDMLExecute_InsertReturning(t *testing.T) {
	tableData := usersTable(t, nil)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
	dml, ws := stagedDML(provider)

	stmt := compileDML(t, provider, nil,
		`insert users [ { id = 1, name = "a" }, { id = 2, name = "b" } ] returning { id, name }`)
	if _, err := dml.Execute(stmt); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if len(dml.ReturningColumns) != 2 || dml.ReturningColumns[0] != "id" ||
		dml.ReturningColumns[1] != "name" {
		t.Fatalf("returning columns = %v, want [id name]", dml.ReturningColumns)
	}
	if len(dml.ReturningRows) != 2 {
		t.Fatalf("returning rows = %d, want 2", len(dml.ReturningRows))
	}
	if dml.ReturningRows[0][0] != int64(1) || dml.ReturningRows[0][1] != "a" {
		t.Errorf("row 0 = %v, want [1 a]", dml.ReturningRows[0])
	}
	if dml.ReturningRows[1][0] != int64(2) || dml.ReturningRows[1][1] != "b" {
		t.Errorf("row 1 = %v, want [2 b]", dml.ReturningRows[1])
	}
}

// TestDMLExecute_UpdateReturning confirms that `update … returning { … }`
// projects the post-update rows.
func TestDMLExecute_UpdateReturning(t *testing.T) {
	tableData := usersTable(t, [][]any{{int64(1), "old"}})
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
	dml, ws := stagedDML(provider)

	stmt := compileDML(t, provider, nil,
		`from users | filter id == 1 | update { name = "new" } returning { id, name }`)
	if _, err := dml.Execute(stmt); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if len(dml.ReturningRows) != 1 {
		t.Fatalf("returning rows = %d, want 1", len(dml.ReturningRows))
	}
	if dml.ReturningRows[0][0] != int64(1) || dml.ReturningRows[0][1] != "new" {
		t.Errorf("row 0 = %v, want [1 new]", dml.ReturningRows[0])
	}
}

// TestDMLExecute_DeleteReturning confirms that `delete returning { … }`
// projects the pre-delete rows.
func TestDMLExecute_DeleteReturning(t *testing.T) {
	tableData := usersTable(t, [][]any{{int64(1), "gone"}})
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
	dml, ws := stagedDML(provider)

	stmt := compileDML(t, provider, nil,
		`from users | filter id == 1 | delete returning { id, name }`)
	if _, err := dml.Execute(stmt); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if len(dml.ReturningRows) != 1 {
		t.Fatalf("returning rows = %d, want 1", len(dml.ReturningRows))
	}
	if dml.ReturningRows[0][0] != int64(1) || dml.ReturningRows[0][1] != "gone" {
		t.Errorf("row 0 = %v, want [1 gone]", dml.ReturningRows[0])
	}
}
