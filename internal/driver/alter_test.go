package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// End-to-end ALTER TABLE ADD COLUMN: existing rows read NULL for the new
// column, new inserts see it, and the change survives a reopen.

func TestAlterTableAddColumnEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "alter.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	if _, err := db.Exec(`create table users { id = int primary_key, name = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	if _, err := db.Exec(`alter table users add age = int`); err != nil {
		t.Fatalf("alter add column: %v", err)
	}

	// Existing rows read NULL for the new column.
	rows, err := db.Query(`from users | sort { id } | select { id, age }`)
	if err != nil {
		t.Fatalf("query after alter: %v", err)
	}
	var ages []any
	for rows.Next() {
		var id int64
		var age any
		if err := rows.Scan(&id, &age); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ages = append(ages, age)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	_ = rows.Close()
	if len(ages) != 2 || ages[0] != nil || ages[1] != nil {
		t.Fatalf("existing ages = %v, want [nil nil]", ages)
	}

	// A new insert sees the column.
	if _, err := db.Exec(`insert users [ { id: 3, name: "Carol", age: 30 } ]`); err != nil {
		t.Fatalf("insert with new column: %v", err)
	}

	// Reopen: the column persists and existing rows still read NULL.
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db, err = sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()

	var carolAge int64
	if err := db.QueryRow(`from users | filter id == 3 | select { age }`).Scan(&carolAge); err != nil {
		t.Fatalf("query carol age: %v", err)
	}
	if carolAge != 30 {
		t.Errorf("carol age = %d, want 30", carolAge)
	}

	var aliceAge any
	if err := db.QueryRow(`from users | filter id == 1 | select { age }`).Scan(&aliceAge); err != nil {
		t.Fatalf("query alice age: %v", err)
	}
	if aliceAge != nil {
		t.Errorf("alice age = %v, want nil", aliceAge)
	}
}

func TestAlterTableAddColumnDefaultAndNotNull(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "alter_default.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert t [ { id: 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// A not_null column cannot be added to a non-empty table.
	if _, err := db.Exec(`alter table t add status = text not_null`); err == nil {
		t.Fatal("expected adding a not_null column to a non-empty table to fail")
	}

	// A default applies to future inserts.
	if _, err := db.Exec(`alter table t add status = text default 'active'`); err != nil {
		t.Fatalf("alter add column with default: %v", err)
	}
	if _, err := db.Exec(`insert t [ { id: 2 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var status string
	if err := db.QueryRow(`from t | filter id == 2 | select { status }`).Scan(&status); err != nil {
		t.Fatalf("query status: %v", err)
	}
	if status != "active" {
		t.Errorf("status = %q, want active", status)
	}
}
