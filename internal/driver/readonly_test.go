package driver_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	_ "ghala.dev/internal/driver"
	"ghala.dev/internal/engine"
	"ghala.dev/internal/table"
)

func TestDriver_ReadOnlyModeAndTxAndStagedRowLimit(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "driver_ro.ghala")

	rw, err := sql.Open("ghala", dbPath+"?staged_row_limit=2")
	if err != nil {
		t.Fatalf("sql.Open rw: %v", err)
	}
	if _, err := rw.Exec(`create table items { id = int primary_key, name = text }`); err != nil {
		_ = rw.Close()
		t.Fatalf("create table: %v", err)
	}
	if _, err := rw.Exec(`insert items [ { id = 1, name = "a" }, { id = 2, name = "b" } ]`); err != nil {
		_ = rw.Close()
		t.Fatalf("insert 2 rows: %v", err)
	}

	// staged_row_limit=2 rejects staging a 3rd row inside a transaction.
	tx, err := rw.Begin()
	if err != nil {
		_ = rw.Close()
		t.Fatalf("rw.Begin: %v", err)
	}
	ins := `insert items [ { id = 3, name = "c" }, { id = 4, name = "d" }, { id = 5, name = "e" } ]`
	if _, err := tx.Exec(ins); !errors.Is(err, table.ErrWorkspaceFull) {
		_ = tx.Rollback()
		_ = rw.Close()
		t.Fatalf("exceed staged_row_limit err = %v, want ErrWorkspaceFull", err)
	}
	_ = tx.Rollback()

	// Explicit read-only Tx on RW handle works for reads and rejects writes.
	ctx := context.Background()
	roTxOnRW, err := rw.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = rw.Close()
		t.Fatalf("BeginTx ReadOnly on RW: %v", err)
	}
	var count int
	if err := roTxOnRW.QueryRowContext(ctx, `from items | aggregate { n = count }`).Scan(&count); err != nil {
		_ = roTxOnRW.Rollback()
		_ = rw.Close()
		t.Fatalf("query in roTxOnRW: %v", err)
	}
	if count != 2 {
		_ = roTxOnRW.Rollback()
		_ = rw.Close()
		t.Fatalf("count = %d, want 2", count)
	}
	if _, err := roTxOnRW.Exec(`insert items [ { id = 9, name = "x" } ]`); !errors.Is(err, engine.ErrReadOnly) {
		_ = roTxOnRW.Rollback()
		_ = rw.Close()
		t.Fatalf("write in roTxOnRW = %v, want ErrReadOnly", err)
	}
	// Admin commit/rollback inside API-opened read-only sql.Tx must fail with ErrReadOnly.
	if _, err := roTxOnRW.Exec("commit\ninsert items [ { id = 10, name = \"bypass\" } ]"); !errors.Is(
		err, engine.ErrReadOnly,
	) {
		_ = roTxOnRW.Rollback()
		_ = rw.Close()
		t.Fatalf("single-call bypass in roTxOnRW = %v, want ErrReadOnly", err)
	}
	if _, err := roTxOnRW.Exec(`commit`); !errors.Is(err, engine.ErrReadOnly) {
		_ = roTxOnRW.Rollback()
		_ = rw.Close()
		t.Fatalf("admin commit in roTxOnRW = %v, want ErrReadOnly", err)
	}
	if _, err := roTxOnRW.Exec(`insert items [ { id = 11, name = "bypass2" } ]`); !errors.Is(err, engine.ErrReadOnly) {
		_ = roTxOnRW.Rollback()
		_ = rw.Close()
		t.Fatalf("post-commit-attempt insert in roTxOnRW = %v, want ErrReadOnly", err)
	}
	if err := roTxOnRW.Commit(); err != nil {
		_ = rw.Close()
		t.Fatalf("roTxOnRW.Commit: %v", err)
	}

	// Same-process RW + ?mode=ro handle shares live DB safely without leaking writable ops.
	roShared, err := sql.Open("ghala", dbPath+"?mode=ro")
	if err != nil {
		_ = rw.Close()
		t.Fatalf("sql.Open ?mode=ro while rw open: %v", err)
	}
	if _, err := roShared.Exec(`insert items [ { id = 99, name = "nope" } ]`); !errors.Is(err, engine.ErrReadOnly) {
		_ = roShared.Close()
		_ = rw.Close()
		t.Fatalf("roShared write while rw open = %v, want ErrReadOnly", err)
	}
	_ = roShared.Close()

	// :memory:?mode=ro must not poison RW :memory: registry entry.
	memRO, err := sql.Open("ghala", ":memory:?mode=ro")
	if err != nil {
		_ = rw.Close()
		t.Fatalf("sql.Open :memory:?mode=ro: %v", err)
	}
	if _, err := memRO.Exec(`create table x { id = int }`); !errors.Is(err, engine.ErrReadOnly) {
		_ = memRO.Close()
		_ = rw.Close()
		t.Fatalf(":memory:?mode=ro create table = %v, want ErrReadOnly", err)
	}
	_ = memRO.Close()
	memRW, err := sql.Open("ghala", ":memory:")
	if err != nil {
		_ = rw.Close()
		t.Fatalf("sql.Open :memory: after :memory:?mode=ro: %v", err)
	}
	if _, err := memRW.Exec(`create table x { id = int }`); err != nil {
		_ = memRW.Close()
		_ = rw.Close()
		t.Fatalf(":memory: RW create table after RO = %v", err)
	}
	_ = memRW.Close()

	if err := rw.Close(); err != nil {
		t.Fatalf("close rw: %v", err)
	}

	// Pure ?mode=ro DSN handle.
	ro, err := sql.Open("ghala", dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("sql.Open ro: %v", err)
	}
	defer func() { _ = ro.Close() }()

	if err := ro.QueryRow(`from items | aggregate { n = count }`).Scan(&count); err != nil {
		t.Fatalf("query on ?mode=ro: %v", err)
	}
	if count != 2 {
		t.Fatalf("ro count = %d, want 2", count)
	}

	if _, err := ro.Exec(`insert items [ { id = 3, name = "c" } ]`); !errors.Is(err, engine.ErrReadOnly) {
		t.Fatalf("exec write on ?mode=ro = %v, want ErrReadOnly", err)
	}

	// db.Begin() on ?mode=ro starts an implicit RO Tx.
	implicitTx, err := ro.Begin()
	if err != nil {
		t.Fatalf("ro.Begin(): %v", err)
	}
	if err := implicitTx.QueryRow(`from items | filter id == 1 | select { name }`).Scan(new(string)); err != nil {
		_ = implicitTx.Rollback()
		t.Fatalf("query in implicitTx: %v", err)
	}
	if _, err := implicitTx.Exec(`insert items [ { id = 3, name = "c" } ]`); !errors.Is(err, engine.ErrReadOnly) {
		_ = implicitTx.Rollback()
		t.Fatalf("write in implicitTx = %v, want ErrReadOnly", err)
	}
	if err := implicitTx.Rollback(); err != nil {
		t.Fatalf("implicitTx.Rollback: %v", err)
	}
}
