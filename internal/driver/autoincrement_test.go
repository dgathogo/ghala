package driver

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// TestAutoIncrementBulk pins that a transaction of many single-row inserts
// assigns sequential identity values. It guards the O(N²) regression where the
// next value was found by rescanning the table once per row.
func TestAutoIncrementBulk(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "ai.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`create table t { id = int primary_key autoincrement, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	const n = 200
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	stmt, err := tx.Prepare(`insert t [ { name = $1 } ]`)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for i := range n {
		if _, err := stmt.Exec(fmt.Sprintf("n%d", i)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatalf("stmt close: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	rows, err := db.Query(`from t | sort {id} | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
	if len(ids) != n {
		t.Fatalf("got %d ids, want %d", len(ids), n)
	}
	for i, id := range ids {
		if id != int64(i+1) {
			t.Fatalf("ids[%d] = %d, want %d", i, id, i+1)
		}
	}
}

// TestAutoIncrementExplicitAdvances pins that an explicit identity value
// advances the counter, so a later generated value does not collide.
func TestAutoIncrementExplicitAdvances(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "ai.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`create table t { id = int primary_key autoincrement, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert t [ { id: 10, name: "a" } ]`); err != nil {
		t.Fatalf("explicit insert: %v", err)
	}
	res, err := db.Exec(`insert t [ { name: "b" } ]`)
	if err != nil {
		t.Fatalf("generated insert: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if id != 11 {
		t.Fatalf("generated id = %d, want 11", id)
	}
}

// TestAutoIncrementPersistsAcrossTransactions pins that the counter continues
// across transactions and is not lowered by a delete: identity values are never
// reused (SQLite AUTOINCREMENT semantics).
func TestAutoIncrementPersistsAcrossTransactions(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "ai.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`create table t { id = int primary_key autoincrement, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	for i := range 3 {
		if _, err := db.Exec(`insert t [ { name = $1 } ]`, fmt.Sprintf("n%d", i)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if _, err := db.Exec(`from t | delete`); err != nil {
		t.Fatalf("delete all: %v", err)
	}

	res, err := db.Exec(`insert t [ { name: "after" } ]`)
	if err != nil {
		t.Fatalf("insert after delete: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if id != 4 {
		t.Fatalf("id after delete = %d, want 4 (never reused)", id)
	}
}

// TestAutoIncrementNonFirstColumn pins that the counter works when the identity
// column is not the first column, so the column index is a real parameter.
func TestAutoIncrementNonFirstColumn(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "ai.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`create table t { name = text, id = int primary_key autoincrement }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	for i := range 3 {
		res, err := db.Exec(`insert t [ { name = $1 } ]`, fmt.Sprintf("n%d", i))
		if err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("LastInsertId: %v", err)
		}
		if id != int64(i+1) {
			t.Fatalf("insert %d id = %d, want %d", i, id, i+1)
		}
	}
}

// TestAutoIncrementRestoredOnRollback pins that a rolled-back statement does not
// leave the counter advanced: a batch that stages some rows and then fails must
// restore the identity counter, so the next generated value is not skipped.
func TestAutoIncrementRestoredOnRollback(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "ai.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`create table t { id = int primary_key autoincrement, email = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`create unique index idx_email on t { email }`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`insert t [ { email: "a@x" } ]`); err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	// The second row collides with the first, so the statement is rolled back
	// after staging the first row (which advanced the counter).
	if _, err := tx.Exec(`insert t [ { email: "b@x" }, { email: "a@x" } ]`); err == nil {
		t.Fatal("expected a unique-index violation")
	}

	res, err := tx.Exec(`insert t [ { email: "c@x" } ]`)
	if err != nil {
		t.Fatalf("insert after rollback: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if id != 2 {
		t.Fatalf("id after rollback = %d, want 2 (counter restored)", id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// TestAutoIncrementExplicitWithinTransaction pins that an explicit value staged
// earlier in the same transaction advances the counter for a later generated
// value.
func TestAutoIncrementExplicitWithinTransaction(t *testing.T) {
	db, err := sql.Open("ghala", filepath.Join(t.TempDir(), "ai.ghala"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`create table t { id = int primary_key autoincrement, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(`insert t [ { id: 50, name: "a" } ]`); err != nil {
		t.Fatalf("explicit insert: %v", err)
	}
	res, err := tx.Exec(`insert t [ { name: "b" } ]`)
	if err != nil {
		t.Fatalf("generated insert: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if id != 51 {
		t.Fatalf("generated id = %d, want 51", id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}
