package engine

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

func TestEngineLifecycle(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "engine_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// 1. Create table
	_, err = db.Exec(ctx, "create table users { id = int, name = text }")
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// 2. Insert records
	affected, err := db.Exec(
		ctx,
		`insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`,
	)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if affected != 2 {
		t.Fatalf("expected 2 affected rows, got %d", affected)
	}

	// 3. Query
	plan, err := db.Query(ctx, "from users | select { id, name } | sort { id }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = plan.Close() }()

	tup1, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next failed: %v", err)
	}
	if tup1.Values[0] != int64(1) || tup1.Values[1] != "Alice" {
		t.Fatalf("unexpected tuple 1: %v", tup1.Values)
	}

	tup2, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next failed: %v", err)
	}
	if tup2.Values[0] != int64(2) || tup2.Values[1] != "Bob" {
		t.Fatalf("unexpected tuple 2: %v", tup2.Values)
	}

	_, err = plan.Next(ctx)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}

	// 4. Telemetry: the database owns an independent collector whose registry
	// always reports the full metric set.
	if metrics := db.Metrics(); len(metrics) == 0 {
		t.Fatal("db.Metrics returned no metrics; the registry must always report every metric")
	}
}

func TestEngineTransactionRollback(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tx_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	_, err = db.Exec(ctx, "create table accounts { id = int, balance = int }")
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// Start explicit transaction
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}

	_, err = tx.Exec(ctx, "insert accounts [ { id: 100, balance: 500 } ]")
	if err != nil {
		t.Fatalf("tx insert failed: %v", err)
	}

	// Rollback
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}

	// Double rollback should return ErrTxClosed
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("expected ErrTxClosed on double rollback, got: %v", err)
	}

	// Double commit should return ErrTxClosed
	if err := tx.Commit(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("expected ErrTxClosed on commit after rollback, got: %v", err)
	}

	// Verify table is empty
	plan, err := db.Query(ctx, "from accounts | select { id }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = plan.Close() }()

	_, err = plan.Next(ctx)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after rollback, got: %v", err)
	}
}

func TestEngineErrors(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "err_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	ctx := context.Background()

	// Query nonexistent table
	_, err = db.Query(ctx, "from nonexistent | select { id }")
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("expected ErrTableNotFound, got: %v", err)
	}

	// Close database
	if err := db.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Double close should succeed cleanly
	if err := db.Close(); err != nil {
		t.Fatalf("double close failed: %v", err)
	}

	// Operations on closed database must return ErrDatabaseClosed
	if _, err := db.Exec(ctx, "from t | select { id }"); !errors.Is(err, ErrDatabaseClosed) {
		t.Fatalf("expected ErrDatabaseClosed on Exec, got: %v", err)
	}
	if _, err := db.Query(ctx, "from t | select { id }"); !errors.Is(err, ErrDatabaseClosed) {
		t.Fatalf("expected ErrDatabaseClosed on Query, got: %v", err)
	}
	if _, err := db.BeginTx(ctx); !errors.Is(err, ErrDatabaseClosed) {
		t.Fatalf("expected ErrDatabaseClosed on BeginTx, got: %v", err)
	}
}

func TestEngineDDLAndDML(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ddl_dml_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// DDL statements: enum, type, table, index
	_, err = db.Exec(ctx, "create enum Role { admin = 0, user = 1 }")
	if err != nil {
		t.Fatalf("create enum failed: %v", err)
	}
	_, err = db.Exec(ctx, "create type Address { street = text, zip = int }")
	if err != nil {
		t.Fatalf("create type failed: %v", err)
	}
	_, err = db.Exec(
		ctx,
		"create table members { id = int primary_key, name = text, status = text }",
	)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	_, err = db.Exec(ctx, "create index idx_members_name on members { name }")
	if err != nil {
		t.Fatalf("create index failed: %v", err)
	}

	// Insert
	_, err = db.Exec(
		ctx,
		`insert members [ { id: 1, name: "Alice", status: "active" }, { id: 2, name: "Bob", status: "pending" } ]`,
	)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// Update with transaction rollback
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	if tx.TxID() == 0 {
		t.Fatal("expected non-zero TxID")
	}
	_, err = tx.Exec(ctx, `from members | filter id == 1 | update { status: "inactive" }`)
	if err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}

	// Verify rollback reverted update
	plan, err := db.Query(ctx, "from members | filter id == 1 | select { status }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	tup, err := plan.Next(ctx)
	if err != nil || tup.Values[0] != "active" {
		t.Fatalf("expected status active, got %v", tup.Values)
	}
	_ = plan.Close()

	// Delete with transaction rollback
	tx2, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	_, err = tx2.Exec(ctx, `from members | filter id == 2 | delete`)
	if err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}

	// Verify row still exists
	plan2, err := db.Query(ctx, "from members | filter id == 2 | select { name }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	tup2, err := plan2.Next(ctx)
	if err != nil || tup2.Values[0] != "Bob" {
		t.Fatalf("expected Bob, got %v", tup2.Values)
	}
	_ = plan2.Close()

	// Update and Delete committing
	tx3, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	_, err = tx3.Exec(ctx, `from members | filter id == 1 | update { status: "suspended" }`)
	if err != nil {
		t.Fatalf("update failed: %v", err)
	}
	_, err = tx3.Exec(ctx, `from members | filter id == 2 | delete`)
	if err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if err := tx3.Commit(); err != nil {
		t.Fatalf("commit failed: %v", err)
	}

	// Drop index and drop table
	if _, err := db.Exec(ctx, "drop index idx_members_name"); err != nil {
		t.Fatalf("drop index failed: %v", err)
	}
	if _, err := db.Exec(ctx, "drop table members"); err != nil {
		t.Fatalf("drop table failed: %v", err)
	}
}

func TestEngineAdminAndStatements(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "admin_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Checkpoint and flush
	if _, err := db.Exec(ctx, "checkpoint"); err != nil {
		t.Fatalf("checkpoint failed: %v", err)
	}
	if _, err := db.Exec(ctx, "flush"); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	// PRQL begin / commit statements
	var txPtr *Tx
	_, _, err = db.ExecStatements(ctx, &txPtr, "create table test_tx { id = int }", nil)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	_, _, err = db.ExecStatements(ctx, &txPtr, "begin", nil)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if txPtr == nil {
		t.Fatal("expected non-nil txPtr after begin")
	}
	_, _, err = db.ExecStatements(ctx, &txPtr, "insert test_tx [ { id: 42 } ]", nil)
	if err != nil {
		t.Fatalf("insert in tx failed: %v", err)
	}
	_, _, err = db.ExecStatements(ctx, &txPtr, "commit", nil)
	if err != nil {
		t.Fatalf("commit failed: %v", err)
	}
	if txPtr != nil {
		t.Fatal("expected nil txPtr after commit")
	}

	// PRQL begin / rollback statements
	_, _, err = db.ExecStatements(ctx, &txPtr, "begin", nil)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	_, _, err = db.ExecStatements(ctx, &txPtr, "insert test_tx [ { id: 99 } ]", nil)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	_, _, err = db.ExecStatements(ctx, &txPtr, "rollback", nil)
	if err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
}

func TestEngineRegistryAndDirtySource(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "registry_test.db")

	db1, err := GetOrCreate(dbPath)
	if err != nil {
		t.Fatalf("GetOrCreate failed: %v", err)
	}

	// Re-opening same path returns same instance with incremented refcount
	db2, err := GetOrCreate(dbPath)
	if err != nil {
		t.Fatalf("second GetOrCreate failed: %v", err)
	}
	if db1 != db2 {
		t.Fatal("expected same db instance for same path")
	}

	// Release db2
	if err := db2.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}

	// Test dirty source directly
	src := &engineDirtySource{cat: db1.cat}
	_ = src.RequiresWALRetention()
	dirtyPages := src.DirtyPages()
	if len(dirtyPages) == 0 {
		t.Fatal("expected non-empty dirty pages")
	}
	buf := make([]byte, 8192)
	_ = src.PageImage(dirtyPages[0], buf)
	src.Clear(dirtyPages)

	// Clean up using RemoveForTest
	RemoveForTest(dbPath)
	if !db1.IsClosed() {
		t.Fatal("expected db to be closed after RemoveForTest")
	}
}

func TestEngineSessionAndRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "session_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	sess := db.NewSession()
	if sess.IsClosed() {
		t.Fatal("session should not be closed")
	}
	if err := sess.Ping(); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	ctx := context.Background()
	_, err = sess.Exec(ctx, "create table test_session { id = int, val = text }", nil)
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}

	// BeginTx on session
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	_, err = sess.Exec(ctx, `insert test_session [ { id: 1, val: "hello" } ]`, nil)
	if err != nil {
		t.Fatalf("insert in tx failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit failed: %v", err)
	}

	// Query via session
	rows, err := sess.Query(ctx, "from test_session | select { id, val }", nil)
	if err != nil {
		t.Fatalf("Query failed: %v", err)
	}
	cols := rows.Columns()
	if len(cols) != 2 || cols[0] != "id" || cols[1] != "val" {
		t.Fatalf("unexpected columns: %v", cols)
	}

	dest := make([]driver.Value, 2)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("Next failed: %v", err)
	}
	if dest[0] != int64(1) || dest[1] != "hello" {
		t.Fatalf("unexpected row: %v", dest)
	}

	// Next at EOF
	if err := rows.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
	_ = rows.Close()

	// Close session
	if err := sess.Close(); err != nil {
		t.Fatalf("session Close failed: %v", err)
	}
	if !sess.IsClosed() {
		t.Fatal("session should be closed")
	}
	if err := sess.Ping(); !errors.Is(err, ErrDatabaseClosed) {
		t.Fatalf("expected ErrDatabaseClosed on closed session ping, got %v", err)
	}
}

// TestOpenFailsOnCorruptCatalog pins the loud-failure contract: opening a
// database whose catalog pages are unreadable must return an error instead of
// silently continuing with an empty catalog (which a later save would then
// persist over the existing file).
func TestOpenFailsOnCorruptCatalog(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "corrupt.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("initial open failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	fm, err := storage.OpenFileManager(dbPath, os.O_RDWR)
	if err != nil {
		t.Fatalf("reopen storage failed: %v", err)
	}
	garbage := bytes.Repeat([]byte{0xFF}, page.PageSize)
	for pid := uint32(2); pid <= 6; pid++ {
		if err := fm.WritePage(page.ID(pid), garbage); err != nil {
			_ = fm.Close()
			t.Fatalf("corrupting page %d failed: %v", pid, err)
		}
	}
	_ = fm.Close()

	if _, err := Open(dbPath); err == nil {
		t.Fatal("expected Open to fail loudly on a corrupt catalog")
	}
}

// TestEngine_RowsSurviveRestart pins the durability contract: rows inserted
// before Close() must be restored upon Open() and queryable.
func TestEngine_RowsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "restart.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	ctx := context.Background()
	_, err = db.Exec(ctx, "create table users { id = int, name = text }")
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	_, err = db.Exec(ctx, "insert users [ { id: 1, name: 'Alice' }, { id: 2, name: 'Bob' } ]")
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// Close database
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// Reopen database
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()

	plan, err := db2.Query(ctx, "from users | select { id, name } | sort { id }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = plan.Close() }()

	tup1, err := plan.Next(ctx)
	if err != nil || tup1 == nil {
		t.Fatalf("expected row 1, got tup=%v err=%v", tup1, err)
	}
	if tup1.Values[0] != int64(1) || tup1.Values[1] != "Alice" {
		t.Errorf("row 1 mismatch: %v", tup1.Values)
	}

	tup2, err := plan.Next(ctx)
	if err != nil || tup2 == nil {
		t.Fatalf("expected row 2, got tup=%v err=%v", tup2, err)
	}
	if tup2.Values[0] != int64(2) || tup2.Values[1] != "Bob" {
		t.Errorf("row 2 mismatch: %v", tup2.Values)
	}
}
