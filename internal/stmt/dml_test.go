package stmt

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Tests DML statement execution: insert, pipelined update, and pipelined
// delete stage into a workspace and apply to table storage.

func setupDMLCatalog(tb testing.TB) *MockTableProvider {
	tb.Helper()
	users := newSeededTable(
		tb,
		[]string{"id", "name", "age", "status", "location.zip"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "age", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "status", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "location.zip", TypeID: encoding.TypeInt, IsNullable: true},
		},
		[][]any{
			{int64(1), "Alice", int64(30), "active", int64(94105)},
			{int64(2), "Bob", int64(17), "inactive", int64(94106)},
			{int64(3), "Charlie", int64(25), "active", int64(94105)},
			{int64(4), "Diana", int64(40), "active", int64(75001)},
		},
	)
	orders := newSeededTable(
		tb,
		[]string{"id", "user_id", "price"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "user_id", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "price", TypeID: encoding.TypeDouble, IsNullable: true},
		},
		[][]any{
			{int64(101), int64(1), 25.5},
			{int64(102), int64(2), 10.0},
			{int64(103), int64(3), 50.0},
		},
	)
	return &MockTableProvider{
		tables: map[string]*table.Table{
			"users":  users,
			"orders": orders,
		},
	}
}

func TestDMLInsert(t *testing.T) {
	cat := setupDMLCatalog(t)
	exec, ws := stagedDML(cat)

	// Insert single row with positional parameters
	stmt := compileDML(
		t,
		cat,
		nil,
		`insert users [ { id = $1, name = $2, age = 22, status = "active", location.zip = 94105 } ]`,
	)

	count, err := exec.Execute(stmt, int64(5), "Eve")
	if err != nil {
		t.Fatalf("execute insert error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 inserted row, got %d", count)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	tbl, _ := cat.GetPhysical("users")
	if tbl.RowCount() != 5 {
		t.Fatalf("expected 5 rows in users, got %d", tbl.RowCount())
	}
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan users: %v", err)
	}
	lastRow := rows[len(rows)-1].Values
	if lastRow[0] != int64(5) || lastRow[1] != "Eve" || lastRow[3] != "active" {
		t.Errorf("unexpected inserted row data: %v", lastRow)
	}
}

func TestDMLUpdate(t *testing.T) {
	cat := setupDMLCatalog(t)
	exec, ws := stagedDML(cat)

	// Pipelined update with filter
	stmt := compileDML(
		t,
		cat,
		nil,
		`from users | filter id == $1 | update { status = "inactive", age = 31 }`,
	)

	count, err := exec.Execute(stmt, int64(1))
	if err != nil {
		t.Fatalf("execute update error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 updated row, got %d", count)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	tbl, _ := cat.GetPhysical("users")
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan users: %v", err)
	}
	alice := rows[0].Values
	if alice[3] != "inactive" || alice[2] != int64(31) {
		t.Errorf("unexpected updated values: %v", alice)
	}
}

func TestDMLDelete(t *testing.T) {
	cat := setupDMLCatalog(t)
	exec, ws := stagedDML(cat)

	// 1. Delete matching row
	stmt := compileDML(t, cat, nil, `from users | filter id == 2 | delete`)

	count, err := exec.Execute(stmt)
	if err != nil {
		t.Fatalf("execute delete error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 deleted row, got %d", count)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	tbl, _ := cat.GetPhysical("users")
	if tbl.RowCount() != 3 {
		t.Fatalf("expected 3 rows after delete, got %d", tbl.RowCount())
	}
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan users: %v", err)
	}
	for _, row := range rows {
		if row.Values[0] == int64(2) {
			t.Errorf("expected user 2 to be deleted, but still found: %v", row.Values)
		}
	}

	// 2. Unconditional delete of entire table
	stmtAll := compileDML(t, cat, nil, `from orders | delete`)
	countAll, err := exec.Execute(stmtAll)
	if err != nil {
		t.Fatalf("execute delete all error: %v", err)
	}
	if countAll != 3 {
		t.Errorf("expected 3 deleted rows, got %d", countAll)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}

	tblOrders, _ := cat.GetPhysical("orders")
	if tblOrders.RowCount() != 0 {
		t.Errorf("expected 0 rows in orders after delete all, got %d", tblOrders.RowCount())
	}
}

// primaryKeyTable builds a table with an int primary key and a nullable name.
func primaryKeyTable(tb testing.TB, rows [][]any) *MockTableProvider {
	tb.Helper()
	tbl := newSeededTable(
		tb,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
		rows,
	)
	return &MockTableProvider{tables: map[string]*table.Table{"t": tbl}}
}

func TestDMLInsertBatchDuplicatePrimaryKey(t *testing.T) {
	provider := primaryKeyTable(t, nil)
	exec, ws := stagedDML(provider)

	stmt := compileDML(t, provider, nil, `insert t [ { id = 1, name = "A" }, { id = 1, name = "B" } ]`)
	if _, err := exec.Execute(stmt); err == nil {
		t.Fatal("expected a duplicate primary-key error")
	}
	if !ws.Empty() {
		t.Error("a rejected insert staged state")
	}
}

func TestDMLInsertBatchConflictAgainstCommitted(t *testing.T) {
	provider := primaryKeyTable(t, [][]any{{int64(1), "existing"}})
	exec, ws := stagedDML(provider)

	stmt := compileDML(t, provider, nil, `insert t [ { id = 2, name = "B" }, { id = 1, name = "A" } ]`)
	if _, err := exec.Execute(stmt); err == nil {
		t.Fatal("expected a primary-key conflict against the committed row")
	}
	if !ws.Empty() {
		t.Error("a rejected insert staged state")
	}
}

func TestDMLInsertLargeBatch(t *testing.T) {
	provider := primaryKeyTable(t, nil)
	exec, ws := stagedDML(provider)

	const n = 500
	var sb strings.Builder
	sb.WriteString("insert t [")
	for i := range n {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{ id = %d, name = "n%d" }`, i, i)
	}
	sb.WriteString("]")

	stmt := compileDML(t, provider, nil, sb.String())
	count, err := exec.Execute(stmt)
	if err != nil {
		t.Fatalf("bulk insert: %v", err)
	}
	if count != n {
		t.Errorf("inserted %d rows, want %d", count, n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	tbl, _ := provider.GetPhysical("t")
	if tbl.RowCount() != n {
		t.Errorf("table has %d rows, want %d", tbl.RowCount(), n)
	}
}

// TestDMLWithWAL was deleted with the per-statement WAL framing: the
// executor stages changes and the caller frames the touched pages at commit
// time, so the WAL contract is pinned at the engine level.
