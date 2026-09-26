package exec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Tests DML Execution Engine Integration:
// Executing insert, pipelined update, and pipelined delete against table storage and WAL.

func setupDMLCatalog() *MockTableProvider {
	return &MockTableProvider{
		tables: map[string]*TableData{
			"users": {
				Schema: []string{"id", "name", "age", "status", "location.zip"},
				Rows: [][]any{
					{int64(1), "Alice", int64(30), "active", int64(94105)},
					{int64(2), "Bob", int64(17), "inactive", int64(94106)},
					{int64(3), "Charlie", int64(25), "active", int64(94105)},
					{int64(4), "Diana", int64(40), "active", int64(75001)},
				},
			},
			"orders": {
				Schema: []string{"id", "user_id", "price"},
				Rows: [][]any{
					{int64(101), int64(1), 25.5},
					{int64(102), int64(2), 10.0},
					{int64(103), int64(3), 50.0},
				},
			},
		},
	}
}

func TestDMLInsert(t *testing.T) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 1)

	// Insert single row with positional parameters
	stmt, err := prql.ParseDML(`insert users [ { id: $1, name: $2, age: 22, status: "active", location.zip: 94105 } ]`)
	if err != nil {
		t.Fatalf("parse DML error: %v", err)
	}

	count, err := exec.Execute(stmt, int64(5), "Eve")
	if err != nil {
		t.Fatalf("execute insert error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 inserted row, got %d", count)
	}

	tbl, _ := cat.GetTable("users")
	if len(tbl.Rows) != 5 {
		t.Fatalf("expected 5 rows in users, got %d", len(tbl.Rows))
	}
	lastRow := tbl.Rows[4]
	if lastRow[0] != int64(5) || lastRow[1] != "Eve" || lastRow[3] != "active" {
		t.Errorf("unexpected inserted row data: %v", lastRow)
	}
}

func TestDMLUpdate(t *testing.T) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 2)

	// Pipelined update with filter
	stmt, err := prql.ParseDML(`from users | filter id == $1 | update { status: "inactive", age: 31 }`)
	if err != nil {
		t.Fatalf("parse update error: %v", err)
	}

	count, err := exec.Execute(stmt, int64(1))
	if err != nil {
		t.Fatalf("execute update error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 updated row, got %d", count)
	}

	tbl, _ := cat.GetTable("users")
	alice := tbl.Rows[0]
	if alice[3] != "inactive" || alice[2] != int64(31) {
		t.Errorf("unexpected updated values: %v", alice)
	}
}

func TestDMLDelete(t *testing.T) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 3)

	// 1. Delete matching row
	stmt, err := prql.ParseDML(`from users | filter id == 2 | delete`)
	if err != nil {
		t.Fatalf("parse delete error: %v", err)
	}

	count, err := exec.Execute(stmt)
	if err != nil {
		t.Fatalf("execute delete error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 deleted row, got %d", count)
	}

	tbl, _ := cat.GetTable("users")
	if len(tbl.Rows) != 3 {
		t.Fatalf("expected 3 rows after delete, got %d", len(tbl.Rows))
	}
	for _, row := range tbl.Rows {
		if row[0] == int64(2) {
			t.Errorf("expected user 2 to be deleted, but still found: %v", row)
		}
	}

	// 2. Unconditional delete of entire table
	stmtAll, _ := prql.ParseDML(`from orders | delete`)
	countAll, err := exec.Execute(stmtAll)
	if err != nil {
		t.Fatalf("execute delete all error: %v", err)
	}
	if countAll != 3 {
		t.Errorf("expected 3 deleted rows, got %d", countAll)
	}

	tblOrders, _ := cat.GetTable("orders")
	if len(tblOrders.Rows) != 0 {
		t.Errorf("expected 0 rows in orders after delete all, got %d", len(tblOrders.Rows))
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

	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, w, 77)

	stmt, _ := prql.ParseDML(`insert users [ { id: 10, name: "Jack" } ]`)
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

func TestDMLErrors(t *testing.T) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 1)

	// Unknown table
	stmt, _ := prql.ParseDML(`insert unknown_table [ { id: 1 } ]`)
	_, err := exec.Execute(stmt)
	if err == nil {
		t.Error("expected error inserting into unknown table")
	}

	// Nil statement
	_, err = exec.Execute(nil)
	if err == nil {
		t.Error("expected error on nil statement")
	}

	// Update unknown column
	stmtBadUpd, _ := prql.ParseDML(`from users | filter id == 1 | update { non_existent_col: 100 }`)
	_, err = exec.Execute(stmtBadUpd)
	if err == nil {
		t.Error("expected error updating non-existent column")
	}
}

func TestDML_Constraints(t *testing.T) {
	provider := &MockTableProvider{
		tables: map[string]*TableData{
			"constrained_users": {
				Schema: []string{"id", "email", "bio"},
				ColumnMeta: []ColumnMeta{
					{Name: "id", IsNullable: false, IsPrimary: true},
					{Name: "email", IsNullable: false, IsPrimary: false},
					{Name: "bio", IsNullable: true, IsPrimary: false},
				},
				Rows: [][]any{
					{int64(1), "alice@example.com", "Alice bio"},
				},
			},
		},
	}

	exec := NewDMLExecutor(provider, nil, 1)

	t.Run("DuplicatePrimaryKeyRejected", func(t *testing.T) {
		stmt, err := prql.ParseDML(`insert constrained_users [ { id: 1, email: "bob@example.com", bio: "Bob bio" } ]`)
		if err != nil {
			t.Fatalf("parse error: %v", err)
		}
		_, err = exec.Execute(stmt)
		if !errors.Is(err, ErrConstraintViolation) {
			t.Fatalf("expected ErrConstraintViolation on duplicate PK, got: %v", err)
		}
	})

	t.Run("BatchDuplicatePrimaryKeyRejected", func(t *testing.T) {
		stmt, err := prql.ParseDML(`insert constrained_users [
		{ id: 2, email: "bob@example.com", bio: "Bob" },
		{ id: 2, email: "charlie@example.com", bio: "Charlie" }
	]`)
		if err != nil {
			t.Fatalf("parse error: %v", err)
		}
		_, err = exec.Execute(stmt)
		if !errors.Is(err, ErrConstraintViolation) {
			t.Fatalf("expected ErrConstraintViolation on duplicate PK in batch, got: %v", err)
		}
	})

	t.Run("NotNullViolationRejected", func(t *testing.T) {
		// id is not null, email is not null. Here email is omitted/nil
		stmt, err := prql.ParseDML(`insert constrained_users [ { id: 3, bio: "No email" } ]`)
		if err != nil {
			t.Fatalf("parse error: %v", err)
		}
		_, err = exec.Execute(stmt)
		if !errors.Is(err, ErrConstraintViolation) {
			t.Fatalf("expected ErrConstraintViolation when not-null column is omitted, got: %v", err)
		}
	})

	t.Run("ValidInsertAllowed", func(t *testing.T) {
		stmt, err := prql.ParseDML(`insert constrained_users [ { id: 10, email: "valid@example.com", bio: null } ]`)
		if err != nil {
			t.Fatalf("parse error: %v", err)
		}
		count, err := exec.Execute(stmt)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if count != 1 {
			t.Fatalf("expected 1 row inserted, got %d", count)
		}
	})

	t.Run("UnknownColumnRejected", func(t *testing.T) {
		stmt, err := prql.ParseDML(`insert constrained_users [ { id: 11, unknown_col: "val" } ]`)
		if err != nil {
			t.Fatalf("parse error: %v", err)
		}
		_, err = exec.Execute(stmt)
		if err == nil {
			t.Fatal("expected error on unknown column, got nil")
		}
	})
}
