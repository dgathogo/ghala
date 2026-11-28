package driver

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/engine"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Tests driver integration & programmatic Go API:
// driver.Driver implementation, DSN parsing, sql.Open adapter, connection lifecycle

func TestDriverRegistrationAndOpen(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := db.Ping(); err != nil {
		t.Fatalf("db.Ping failed: %v", err)
	}

	// Directly test driver connection methods
	d := &Driver{}
	c, err := d.Open(dbPath)
	if err != nil {
		t.Fatalf("Driver.Open failed: %v", err)
	}
	tx, err := c.(*Conn).Begin()
	if err != nil {
		t.Fatalf("Conn.Begin failed: %v", err)
	}
	_ = tx.Rollback()
	_ = c.Close()
}

func TestDriverExecutePRQL(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "prql.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 1. DDL: Create enum, type, table
	_, err = db.Exec(`
create enum UserRole { admin = 0, member = 1 }
create type Address { street = text, zip = int }
create table users { id = int primary_key, name = text not_null, role = UserRole, location = Address }
`)
	if err != nil {
		t.Fatalf("exec DDL error: %v", err)
	}

	// 2. DML: Insert records
	res, err := db.Exec(`insert users [ { id: $1, name: "Alice", role: "admin" } ]`, 1)
	if err != nil {
		t.Fatalf("exec insert error: %v", err)
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil || rowsAffected != 1 {
		t.Errorf("expected 1 row affected, got %d, err: %v", rowsAffected, err)
	}

	_, err = db.Exec(`insert users [ { id: 2, name: "Bob", role: "member" } ]`)
	if err != nil {
		t.Fatalf("exec insert 2 error: %v", err)
	}

	// 3. Query: PRQL pipeline
	rows, err := db.Query(`from users | filter id == $1 | select { id, name }`, 1)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil || len(cols) != 2 {
		t.Fatalf("columns error: %v, cols: %v", err, cols)
	}

	count := 0
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			t.Fatalf("scan error: %v", err)
		}
		if id != 1 || name != "Alice" {
			t.Errorf("unexpected scanned row: %d, %s", id, name)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows iteration error: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 result row, got %d", count)
	}

	// 4. DML: Update
	_, err = db.Exec(`from users | filter id == 1 | update { name: "Alice Smith" }`)
	if err != nil {
		t.Fatalf("exec update error: %v", err)
	}

	// 5. DML: Delete
	resDel, err := db.Exec(`from users | filter id == 2 | delete`)
	if err != nil {
		t.Fatalf("exec delete error: %v", err)
	}
	delAffected, _ := resDel.RowsAffected()
	if delAffected != 1 {
		t.Errorf("expected 1 deleted row, got %d", delAffected)
	}
}

func TestDriverAggregateGroupCount(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "agg.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table events { id = int primary_key, tag = text }`)
	if err != nil {
		t.Fatalf("exec DDL error: %v", err)
	}
	_, err = db.Exec(`insert events [
		{ id: 1, tag: "a" },
		{ id: 2, tag: "a" },
		{ id: 3, tag: "b" },
		{ id: 4, tag: "a" },
	]`)
	if err != nil {
		t.Fatalf("exec insert error: %v", err)
	}

	rows, err := db.Query(`from events | group {tag} (aggregate {n = count this})`)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	got := map[string]int64{}
	for rows.Next() {
		var tag string
		var n int64
		if err := rows.Scan(&tag, &n); err != nil {
			t.Fatalf("scan error: %v", err)
		}
		got[tag] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows iteration error: %v", err)
	}
	want := map[string]int64{"a": 3, "b": 1}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("group %q count = %d, want %d", k, got[k], v)
		}
	}
}

func TestDriverTransactions(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "tx.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table items { id = int, val = text }`)
	if err != nil {
		t.Fatalf("create table error: %v", err)
	}

	// 1. Commit transaction
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx error: %v", err)
	}
	_, err = tx.Exec(`insert items [ { id: 1, val: "one" } ]`)
	if err != nil {
		t.Fatalf("tx exec error: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("tx commit error: %v", err)
	}

	// 2. Rollback transaction
	txRollback, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx rollback error: %v", err)
	}
	_, err = txRollback.Exec(`insert items [ { id: 2, val: "two" } ]`)
	if err != nil {
		t.Fatalf("tx exec error: %v", err)
	}
	if err := txRollback.Rollback(); err != nil {
		t.Fatalf("tx rollback error: %v", err)
	}

	// Verify only item 1 committed
	rows, err := db.Query(`from items | select { id } | sort { id }`)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows iteration error: %v", err)
	}
	if len(ids) != 1 || ids[0] != 1 {
		t.Errorf("expected only id 1 committed, got %v", ids)
	}
}

func TestDriverPreparedStatements(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "stmt.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, _ = db.Exec(`create table users { id = int, name = text }`)

	// 1. Prepared Exec
	stmt, err := db.Prepare(`insert users [ { id = $1, name = $2 } ]`)
	if err != nil {
		t.Fatalf("prepare exec error: %v", err)
	}
	res, err := stmt.Exec(10, "Zoe")
	if err != nil {
		t.Fatalf("stmt.Exec error: %v", err)
	}
	_, _ = res.LastInsertId()
	_ = stmt.Close()

	// 2. Prepared Query
	qStmt, err := db.Prepare(`from users | filter id == $1 | select { id, name }`)
	if err != nil {
		t.Fatalf("prepare query error: %v", err)
	}
	rows, err := qStmt.Query(10)
	if err != nil {
		t.Fatalf("stmt.Query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if rows.Next() {
		var id int64
		var name string
		_ = rows.Scan(&id, &name)
		if id != 10 || name != "Zoe" {
			t.Errorf("unexpected scanned: %d, %s", id, name)
		}
	}
	_ = rows.Err()
	_ = qStmt.Close()
}

func TestDriverTransactionRollbackUpdateDelete(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "tx_revert.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, _ = db.Exec(`create table users { id = int, name = text }`)
	_, _ = db.Exec(`insert users [ { id = 1, name = "Alice" }, { id = 2, name = "Bob" } ]`)

	// Transaction updating Alice and deleting Bob, then rolling back
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin error: %v", err)
	}

	_, err = tx.Exec(`from users | filter id == 1 | update { name = "Alice Modified" }`)
	if err != nil {
		t.Fatalf("tx update error: %v", err)
	}

	_, err = tx.Exec(`from users | filter id == 2 | delete`)
	if err != nil {
		t.Fatalf("tx delete error: %v", err)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback error: %v", err)
	}

	// Verify both Alice and Bob are in their original state
	rows, err := db.Query(`from users | select { id, name } | sort { id }`)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var id int64
		var name string
		_ = rows.Scan(&id, &name)
		names = append(names, name)
	}
	_ = rows.Err()

	if len(names) != 2 || names[0] != "Alice" || names[1] != "Bob" {
		t.Errorf("rollback failed to revert state: %v", names)
	}
}

func removeDatabaseForTest(path string) {
	engine.RemoveForTest(path)
}

func TestDriverCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "cleanup.zdb")

	db, _ := sql.Open("zenith", dbPath)
	_ = db.Ping()
	_ = db.Close()

	removeDatabaseForTest(dbPath)
}

func TestDriverErrors(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "err.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}

	// 1. Table not found error
	var dummy int
	err = db.QueryRow(`from non_existent | select { id }`).Scan(&dummy)
	if err == nil {
		t.Error("expected error for non-existent table")
	}
	if !errors.Is(err, engine.ErrTableNotFound) {
		t.Logf("returned error: %v", err)
	}

	// 2. Operation on closed database
	_ = db.Close()
	_, err = db.Exec(`create table t { id = int }`)
	if err == nil {
		t.Error("expected error operating on closed database")
	}
}

func TestDriverDirectEdgeCases(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "direct.zdb")

	d := &Driver{}
	// 1. Invalid DSN
	if _, err := d.Open(""); err == nil {
		t.Error("expected error opening empty DSN")
	}

	// 2. Open valid connection
	connIface, err := d.Open(dbPath)
	if err != nil {
		t.Fatalf("d.Open failed: %v", err)
	}
	c := connIface.(*Conn)

	// Context cancellation on Conn methods directly
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.Ping(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled on Conn.Ping, got: %v", err)
	}
	if _, err := c.BeginTx(ctx, driver.TxOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled on Conn.BeginTx, got: %v", err)
	}
	if _, err := c.ExecContext(ctx, "insert t [ { id: 1 } ]", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled on Conn.ExecContext, got: %v", err)
	}
	if _, err := c.QueryContext(ctx, "from t | select { id }", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled on Conn.QueryContext, got: %v", err)
	}

	// Prepare statement on open connection
	stmtIface, err := c.Prepare("from t | select { id }")
	if err != nil {
		t.Fatalf("c.Prepare failed: %v", err)
	}
	s := stmtIface.(*Stmt)

	// Close statement and verify Exec and Query fail with ErrDatabaseClosed
	if err := s.Close(); err != nil {
		t.Fatalf("stmt.Close failed: %v", err)
	}
	if _, err := s.Exec(nil); !errors.Is(err, engine.ErrDatabaseClosed) {
		t.Errorf("expected ErrDatabaseClosed on closed Stmt.Exec, got: %v", err)
	}
	if _, err := s.Query(nil); !errors.Is(err, engine.ErrDatabaseClosed) {
		t.Errorf("expected ErrDatabaseClosed on closed Stmt.Query, got: %v", err)
	}

	// Close connection and verify Prepare fails with ErrDatabaseClosed
	if err := c.Close(); err != nil {
		t.Fatalf("c.Close failed: %v", err)
	}
	if _, err := c.Prepare("from t | select { id }"); !errors.Is(err, engine.ErrDatabaseClosed) {
		t.Errorf("expected ErrDatabaseClosed on closed Conn.Prepare, got: %v", err)
	}

	// Nil Tx Commit and Rollback
	nilTx := &Tx{engineTx: nil}
	if err := nilTx.Commit(); !errors.Is(err, engine.ErrTxClosed) {
		t.Errorf("expected ErrTxClosed on nil Tx.Commit, got: %v", err)
	}
	if err := nilTx.Rollback(); !errors.Is(err, engine.ErrTxClosed) {
		t.Errorf("expected ErrTxClosed on nil Tx.Rollback, got: %v", err)
	}
}

func TestDriverConcurrentReadWrite(t *testing.T) {
	// Tests thread safety under concurrent reader and writer operations.
	// Must pass clean execution with the Go race detector enabled.
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "concurrent.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table logs { id = int, msg = text }`)
	if err != nil {
		t.Fatalf("create table error: %v", err)
	}

	var wg sync.WaitGroup
	// Concurrently insert records
	for g := range 4 {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := range 40 {
				_, _ = db.Exec(`insert logs [ { id: $1, msg: "log-event" } ]`, gid*1000+i)
			}
		}(g)
	}

	// Concurrently query records
	for range 4 {
		wg.Go(func() {
			for range 40 {
				rows, err := db.Query(`from logs | select { id, msg }`)
				if err == nil {
					for rows.Next() {
						var id int64
						var msg string
						_ = rows.Scan(&id, &msg)
					}
					_ = rows.Err()
					_ = rows.Close()
				}
			}
		})
	}

	wg.Wait()
}

func TestDriver_ConstraintViolation(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "constraints.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table accounts { id = int primary_key, email = text not_null }`)
	if err != nil {
		t.Fatalf("create table error: %v", err)
	}

	// First valid insert
	_, err = db.Exec(`insert accounts [ { id: 1, email: "first@example.com" } ]`)
	if err != nil {
		t.Fatalf("valid insert error: %v", err)
	}

	// Duplicate PK should fail with ErrConstraintViolation
	_, err = db.Exec(`insert accounts [ { id: 1, email: "duplicate@example.com" } ]`)
	if !errors.Is(err, engine.ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation on duplicate PK, got: %v", err)
	}

	// Null in not_null column should fail with ErrConstraintViolation
	_, err = db.Exec(`insert accounts [ { id: 2, email: null } ]`)
	if !errors.Is(err, engine.ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation on null value in not_null column, got: %v", err)
	}
}

// TestDriver_InsertOnConflictDoNothing exercises `on conflict … do nothing`
// end-to-end: a colliding row is skipped, a fresh row is inserted, and
// RowsAffected counts only the inserted row.
func TestDriver_InsertOnConflictDoNothing(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "upsert.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table stations { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}
	if _, err := db.Exec(`insert stations [ { id: 1, name: "first" } ]`); err != nil {
		t.Fatalf("seed insert error: %v", err)
	}

	res, err := db.Exec(
		`insert stations [ { id: 1, name: "dup" }, { id: 2, name: "second" } ] on conflict do nothing`,
	)
	if err != nil {
		t.Fatalf("on conflict insert error: %v", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("RowsAffected: %v", err)
	}
	if n != 1 {
		t.Fatalf("RowsAffected = %d, want 1", n)
	}

	rows, err := db.Query(`from stations | sort {id}`)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	type station struct {
		id   int64
		name string
	}
	var got []station
	for rows.Next() {
		var s station
		if err := rows.Scan(&s.id, &s.name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}

	want := []station{{1, "first"}, {2, "second"}}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row %d = %v, want %v", i, got[i], want[i])
		}
	}
}

// TestDriver_InsertOnConflictDoUpdate exercises `on conflict … do update`
// end-to-end: the colliding row is overwritten with the proposed value via the
// `excluded` qualifier.
func TestDriver_InsertOnConflictDoUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "upsert-update.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table settings { key = text primary_key, value = text }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}
	if _, err := db.Exec(`insert settings [ { key: "theme", value: "light" } ]`); err != nil {
		t.Fatalf("seed insert error: %v", err)
	}

	res, err := db.Exec(
		`insert settings [ { key: "theme", value: "dark" } ] on conflict key do update { value = excluded.value }`,
	)
	if err != nil {
		t.Fatalf("upsert error: %v", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("RowsAffected: %v", err)
	}
	if n != 1 {
		t.Fatalf("RowsAffected = %d, want 1", n)
	}

	var value string
	if err := db.QueryRow(`from settings | filter key == "theme" | select { value }`).Scan(&value); err != nil {
		t.Fatalf("query error: %v", err)
	}
	if value != "dark" {
		t.Fatalf("value = %q, want dark", value)
	}
}

// TestDriver_InsertOnConflictDoUpdateWhere exercises the `where` guard on a
// `do update` clause end-to-end: a true guard applies the update, a false one
// leaves the row untouched and reports zero affected rows.
func TestDriver_InsertOnConflictDoUpdateWhere(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "upsert-where.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table settings { key = text primary_key, value = text }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}
	if _, err := db.Exec(`insert settings [ { key: "theme", value: "light" } ]`); err != nil {
		t.Fatalf("seed insert error: %v", err)
	}

	// The guard is false, so the update is skipped and nothing is affected.
	res, err := db.Exec(
		`insert settings [ { key: "theme", value: "dark" } ] on conflict key do update { value = excluded.value } where value == "other"`,
	)
	if err != nil {
		t.Fatalf("upsert error: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 0 {
		t.Fatalf("RowsAffected = %d, want 0 (guard false)", n)
	}
	var value string
	if err := db.QueryRow(`from settings | filter key == "theme" | select { value }`).Scan(&value); err != nil {
		t.Fatalf("query error: %v", err)
	}
	if value != "light" {
		t.Fatalf("value = %q, want light (unchanged)", value)
	}

	// A true guard applies the update.
	res, err = db.Exec(
		`insert settings [ { key: "theme", value: "dark" } ] on conflict key do update { value = excluded.value } where value == "light"`,
	)
	if err != nil {
		t.Fatalf("upsert error: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("RowsAffected = %d, want 1 (guard true)", n)
	}
	if err := db.QueryRow(`from settings | filter key == "theme" | select { value }`).Scan(&value); err != nil {
		t.Fatalf("query error: %v", err)
	}
	if value != "dark" {
		t.Fatalf("value = %q, want dark", value)
	}
}

// TestDriver_Returning exercises `insert/update/delete … returning { … }`
// end-to-end through database/sql: the affected rows come back as a result set.
func TestDriver_Returning(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "returning.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}

	// insert … returning
	rows, err := db.Query(`insert users [ { id: 1, name: "a" }, { id: 2, name: "b" } ] returning { id, name }`)
	if err != nil {
		t.Fatalf("insert returning error: %v", err)
	}
	if got := scanIDName(t, rows); len(got) != 2 || got[0] != [2]any{int64(1), "a"} ||
		got[1] != [2]any{int64(2), "b"} {
		t.Fatalf("insert returning = %v, want [[1 a] [2 b]]", got)
	}

	// update … returning, with an expression projection
	rows, err = db.Query(
		`from users | filter id == 1 | update { name = "z" } returning { id, upper = text.upper(name) }`,
	)
	if err != nil {
		t.Fatalf("update returning error: %v", err)
	}
	if got := scanIDName(t, rows); len(got) != 1 || got[0] != [2]any{int64(1), "Z"} {
		t.Fatalf("update returning = %v, want [[1 Z]]", got)
	}

	// delete … returning
	rows, err = db.Query(`from users | filter id == 2 | delete returning { id, name }`)
	if err != nil {
		t.Fatalf("delete returning error: %v", err)
	}
	if got := scanIDName(t, rows); len(got) != 1 || got[0] != [2]any{int64(2), "b"} {
		t.Fatalf("delete returning = %v, want [[2 b]]", got)
	}

	// Inside a transaction, the staged rows are returned.
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	rows, err = tx.Query(`insert users [ { id: 3, name: "c" } ] returning { id, name }`)
	if err != nil {
		t.Fatalf("tx insert returning error: %v", err)
	}
	if got := scanIDName(t, rows); len(got) != 1 || got[0] != [2]any{int64(3), "c"} {
		t.Fatalf("tx insert returning = %v, want [[3 c]]", got)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Exec on a returning statement executes it and discards the rows.
	res, err := db.Exec(`insert users [ { id: 4, name: "d" } ] returning { id }`)
	if err != nil {
		t.Fatalf("exec returning error: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("exec returning RowsAffected = %d, want 1", n)
	}
}

// scanIDName drains a two-column (id, name) result set.
func scanIDName(t *testing.T, rows *sql.Rows) [][2]any {
	t.Helper()
	defer func() { _ = rows.Close() }()
	var out [][2]any
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, [2]any{id, name})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
	return out
}

// TestDriver_BlobColumn exercises a blob column end-to-end: arbitrary binary
// bytes (not valid UTF-8) round-trip through a bound []byte parameter and scan
// back into a []byte destination.
func TestDriver_BlobColumn(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "blob.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table files { id = int primary_key, data = blob }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}

	// A payload that is not valid UTF-8, so a text column could not hold it.
	raw := []byte{0x00, 0xff, 0xfe, 0x80, 0x01, 0x7f}
	if _, err := db.Exec(`insert files [ { id: $1, data: $2 } ]`, int64(1), raw); err != nil {
		t.Fatalf("insert error: %v", err)
	}

	var got []byte
	if err := db.QueryRow(`from files | filter id == $1 | select { data }`, int64(1)).Scan(&got); err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("blob = %x, want %x", got, raw)
	}
}

// TestDriver_InsertOnConflictUniqueIndex exercises a conflict target on a
// unique index end-to-end: the colliding row is updated via `excluded`.
func TestDriver_InsertOnConflictUniqueIndex(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "upsert-unique.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int primary_key, email = text, name = text }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}
	if _, err := db.Exec(`create unique index idx_email on users { email }`); err != nil {
		t.Fatalf("create index error: %v", err)
	}
	if _, err := db.Exec(`insert users [ { id: 1, email: "a@x", name: "old" } ]`); err != nil {
		t.Fatalf("seed insert error: %v", err)
	}

	res, err := db.Exec(
		`insert users [ { id: 2, email: "a@x", name: "new" } ] on conflict email do update { name = excluded.name }`,
	)
	if err != nil {
		t.Fatalf("upsert error: %v", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("RowsAffected: %v", err)
	}
	if n != 1 {
		t.Fatalf("RowsAffected = %d, want 1", n)
	}

	var name string
	if err := db.QueryRow(`from users | filter email == "a@x" | select { name }`).Scan(&name); err != nil {
		t.Fatalf("query error: %v", err)
	}
	if name != "new" {
		t.Fatalf("name = %q, want new", name)
	}
}

// TestDriver_AutoIncrement exercises an identity column end-to-end: an insert
// that omits the column gets a generated, increasing value.
func TestDriver_AutoIncrement(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "autoincrement.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(
		`create table playlists { id = int primary_key autoincrement, name = text not_null }`,
	); err != nil {
		t.Fatalf("create table error: %v", err)
	}
	inserts := []string{
		`insert playlists [ { name: "first" } ]`,
		`insert playlists [ { name: "second" } ]`,
	}
	for i, q := range inserts {
		res, err := db.Exec(q)
		if err != nil {
			t.Fatalf("insert error: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("LastInsertId: %v", err)
		}
		if id != int64(i+1) {
			t.Fatalf("LastInsertId = %d, want %d", id, i+1)
		}
	}

	rows, err := db.Query(`from playlists | sort {id}`)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
	if len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("generated ids = %v, want [1 2]", ids)
	}
}

// TestDriver_CompositePrimaryKey exercises a table-level composite primary key
// end-to-end: a full-key collision is rejected, a partial-key row is not.
func TestDriver_CompositePrimaryKey(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "composite_pk.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(
		`create table station_tags { stationuuid = text, tag = text, primary key {stationuuid, tag} }`,
	); err != nil {
		t.Fatalf("create table error: %v", err)
	}
	if _, err := db.Exec(`insert station_tags [ { stationuuid: "s1", tag: "jazz" } ]`); err != nil {
		t.Fatalf("seed insert error: %v", err)
	}

	// A partial-key row is a distinct key.
	if _, err := db.Exec(`insert station_tags [ { stationuuid: "s1", tag: "rock" } ]`); err != nil {
		t.Fatalf("partial-key insert error: %v", err)
	}

	// A full-key collision is rejected.
	if _, err := db.Exec(
		`insert station_tags [ { stationuuid: "s1", tag: "jazz" } ]`,
	); !errors.Is(err, engine.ErrConstraintViolation) {
		t.Fatalf("full-key insert err = %v, want ErrConstraintViolation", err)
	}
}

func TestDriver_CreateIfNotExists(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "if_not_exists.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Re-running the same migration is a no-op.
	for range 2 {
		if _, err := db.Exec(
			`create table if not exists stations { id = int primary_key, name = text }`,
		); err != nil {
			t.Fatalf("create table if not exists: %v", err)
		}
		if _, err := db.Exec(
			`create index if not exists idx_stations_name on stations { name }`,
		); err != nil {
			t.Fatalf("create index if not exists: %v", err)
		}
	}

	// Without the clause, a duplicate create is still an error.
	if _, err := db.Exec(`create table stations { id = int primary_key }`); err == nil {
		t.Error("expected an error for a duplicate create table without if not exists")
	}

	// The table is usable after the idempotent creates.
	if _, err := db.Exec(`insert stations [ { id = 1, name = "alpha" } ]`); err != nil {
		t.Fatalf("insert after idempotent create: %v", err)
	}
}

func TestDriverAdminStatements(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "admin.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Execute checkpoint
	if _, err := db.Exec("checkpoint"); err != nil {
		t.Fatalf("checkpoint execution failed: %v", err)
	}

	// Execute flush indexes
	if _, err := db.Exec("flush indexes"); err != nil {
		t.Fatalf("flush indexes execution failed: %v", err)
	}

	// Execute flush
	if _, err := db.Exec("flush"); err != nil {
		t.Fatalf("flush execution failed: %v", err)
	}

	// Create table
	if _, err := db.Exec("create table t { id = int }"); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// Begin, insert, rollback via PRQL admin statements
	if _, err := db.Exec("begin"); err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := db.Exec("insert t [ { id: 99 } ]"); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec("rollback"); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}

	// Verify row was rolled back
	var count int
	if err := db.QueryRow("from t | select { id }").Scan(&count); err == nil {
		t.Fatalf("expected 0 rows after rollback, found row with id %d", count)
	}
}

func TestDriver_PersistenceAcrossRestarts(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "persist.zdb")

	// Phase 1: Open, create schema, close
	{
		db, err := sql.Open("zenith", dbPath)
		if err != nil {
			t.Fatalf("open 1 failed: %v", err)
		}
		_, err = db.Exec(`create table products { id = int primary_key, title = text not_null }`)
		if err != nil {
			_ = db.Close()
			t.Fatalf("create table failed: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close 1 failed: %v", err)
		}
	}

	// Verify database file was created on disk
	fi, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("expected database file %q to exist on disk: %v", dbPath, err)
	}
	if fi.Size() < int64(page.PageSize*storage.ReservedPageCount) {
		t.Fatalf("expected db file size >= %d bytes, got %d", page.PageSize*storage.ReservedPageCount, fi.Size())
	}

	// Phase 2: Reopen same database file, verify table exists in catalog and can be queried
	{
		db, err := sql.Open("zenith", dbPath)
		if err != nil {
			t.Fatalf("reopen failed: %v", err)
		}
		defer func() { _ = db.Close() }()

		// Querying table schema should find 'products' without 'table not found' error
		rows, err := db.Query("from products | select { id, title }")
		if err != nil {
			t.Fatalf("expected table products to persist across reopen: %v", err)
		}
		_ = rows.Err()
		_ = rows.Close()
	}
}

func TestDriver_CheckpointerIntegration(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "checkpointer.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec("create table items { id = int }")
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// Insert row to generate WAL frames
	_, err = db.Exec("insert items [ { id: 1 } ]")
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// Trigger explicit checkpoint via PRQL
	_, err = db.Exec("checkpoint")
	if err != nil {
		t.Fatalf("checkpoint execution failed: %v", err)
	}

	// Verify Page 0 on disk has non-zero CheckpointLSN
	f, err := os.Open(dbPath)
	if err != nil {
		t.Fatalf("open db file failed: %v", err)
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, page.PageSize)
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatalf("read page 0 failed: %v", err)
	}

	var h0 storage.Header0
	if err := h0.Decode(buf); err != nil {
		t.Fatalf("decode page 0 header failed: %v", err)
	}

	if h0.CheckpointLSN == 0 {
		t.Fatalf("expected non-zero CheckpointLSN after checkpoint, got 0")
	}
}

func TestDriver_TransactionRollbackIsolation(t *testing.T) {
	// Tests that rolling back a transaction leaves no residue and does not
	// disturb rows written by other transactions. Under the single-writer
	// model, write transactions are serialized: a second Begin while one is
	// open fails with database-busy, so the rows-from-another-transaction
	// guarantee is exercised sequentially - tx A rolls back, then tx B's
	// committed rows survive intact.
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "tx_isolation.zdb")
	db, err := sql.Open("zenith", dbPath+"?busy_timeout=50ms")
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec("create table entries { id = int, label = text }")
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// Tx A starts
	txA, err := db.Begin()
	if err != nil {
		t.Fatalf("begin txA failed: %v", err)
	}

	// Tx A inserts row 1
	_, err = txA.Exec(`insert entries [ { id: 1, label: "from-A" } ]`)
	if err != nil {
		t.Fatalf("txA insert failed: %v", err)
	}

	// A second concurrent writer is rejected under the single-writer model.
	if _, err := db.Begin(); !errors.Is(err, engine.ErrDatabaseBusy) {
		t.Fatalf("begin during open tx = %v, want database busy", err)
	}

	// Tx A rolls back
	if err := txA.Rollback(); err != nil {
		t.Fatalf("txA rollback failed: %v", err)
	}

	// Tx B starts after A closed and inserts row 2
	txB, err := db.Begin()
	if err != nil {
		t.Fatalf("begin txB failed: %v", err)
	}
	_, err = txB.Exec(`insert entries [ { id: 2, label: "from-B" } ]`)
	if err != nil {
		t.Fatalf("txB insert failed: %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("txB commit failed: %v", err)
	}

	// Verify entries table: row 1 must be gone, row 2 must be present!
	rows, err := db.Query("from entries | select { id, label }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		var label string
		if err := rows.Scan(&id, &label); err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}

	if len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("expected only row 2 from Tx B to remain, got rows with ids: %v", ids)
	}
}

// Contract: closing a sql.DB releases the underlying engine.Database so
// :memory: state is freed and file locks are released for subsequent opens.
func TestDriver_CloseReleasesDatabaseAndMemoryState(t *testing.T) {
	db1, err := sql.Open("zenith", ":memory:")
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	if _, err := db1.Exec("create table mem_leak_check { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}

	db2, err := sql.Open("zenith", ":memory:")
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	defer func() { _ = db2.Close() }()
	// If db1 leaked its refcount, mem_leak_check would still exist in :memory:.
	if _, err := db2.Exec("create table mem_leak_check { id = int }"); err != nil {
		t.Fatalf("recreate table after Close failed (refcount leaked): %v", err)
	}
}

// Contract: ResetSession rolls back an uncommitted admin `begin` transaction
// when a pooled connection is returned, preventing leaked writer locks.
func TestDriver_ResetSessionRollsBackUncommittedAdminBegin(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("zenith", filepath.Join(t.TempDir(), "reset_tx.zdb"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "begin"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "insert t [ { id: 99 } ]"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// Returning the connection to the pool triggers ResetSession.
	if err := conn.Close(); err != nil {
		t.Fatalf("conn.Close: %v", err)
	}

	// Next caller must not see the uncommitted row and must be able to begin a tx.
	var count int
	if err := db.QueryRowContext(ctx, "from t | aggregate { c = count id }").Scan(&count); err != nil {
		t.Fatalf("query: %v", err)
	}
	if count != 0 {
		t.Fatalf("row count = %d, want 0 (uncommitted begin should be rolled back)", count)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx after ResetSession failed: %v", err)
	}
	_ = tx.Rollback()
}
