package stmt

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Tests DML Execution Engine Integration:
// Executing insert, pipelined update, and pipelined delete against table storage and WAL.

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
	exec := NewDMLExecutor(cat, nil, 1)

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
	exec := NewDMLExecutor(cat, nil, 2)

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
	exec := NewDMLExecutor(cat, nil, 3)

	// 1. Delete matching row
	stmt := compileDML(t, cat, nil, `from users | filter id == 2 | delete`)

	count, err := exec.Execute(stmt)
	if err != nil {
		t.Fatalf("execute delete error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 deleted row, got %d", count)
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

	tblOrders, _ := cat.GetPhysical("orders")
	if tblOrders.RowCount() != 0 {
		t.Errorf("expected 0 rows in orders after delete all, got %d", tblOrders.RowCount())
	}
}

func TestDMLWithWAL(t *testing.T) {
	tmpDir := t.TempDir()
	walPath := filepath.Join(tmpDir, "dml_test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("open wal writer error: %v", err)
	}
	defer func() { _ = w.Close() }()

	cat := setupDMLCatalog(t)
	exec := NewDMLExecutor(cat, w, 77)

	stmt := compileDML(t, cat, nil, `insert users [ { id = 10, name = "Jack" } ]`)
	count, err := exec.Execute(stmt)
	if err != nil || count != 1 {
		t.Fatalf("execute insert error: %v, count: %d", err, count)
	}

	// Check WAL has committed tx 77
	data, err := os.ReadFile(walPath)
	if err != nil || len(data) == 0 {
		t.Fatalf("expected non-empty WAL data")
	}
	rec := wal.AnalyzeWAL(data)
	if !rec.IsCommitted(77) {
		t.Errorf("expected tx 77 committed in WAL")
	}

	var hasPageWrite bool
	offset := 0
	for offset+wal.WALFrameHeaderSize <= len(data) {
		var frame wal.Frame
		if err := frame.Decode(data[offset:]); err != nil {
			break
		}
		if frame.IsPageWrite() && frame.TxID() == 77 {
			hasPageWrite = true
		}
		offset += frame.TotalSize()
	}
	if !hasPageWrite {
		t.Errorf("expected Page Write frame in WAL for tx 77")
	}
}
