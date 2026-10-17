package engine

import (
	"context"
	"errors"
	"testing"
)

// Contract tests for DDL auto-commit:
//
// - A DDL statement inside an open transaction implicitly commits the
//   transaction first, then runs as its own autocommit statement. The
//   transaction's earlier work is durable before the DDL executes.
// - After an in-transaction DDL, the transaction is ended: Rollback fails
//   with ErrTxClosed, and the DDL's effects survive (a rollback cannot
//   un-create a table).
// - A failed DDL leaves the transaction's earlier work committed and the
//   session back in autocommit.
// - A dropped table's removal is durable without an explicit commit.

func TestDDL_AutoCommitsOpenTx(t *testing.T) {
	db, dbPath := openPinTestDB(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	sess := db.NewSession()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	// DDL inside the transaction: implicitly commits it first.
	if _, err := sess.Exec(ctx, `create table t2 { id = int }`, nil); err != nil {
		t.Fatalf("create table in tx: %v", err)
	}

	// The transaction ended at the DDL.
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Rollback after in-tx DDL = %v, want ErrTxClosed", err)
	}

	// Both the transaction's earlier work and the DDL are durable.
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()

	rows, err := db2.Query(ctx, `from t`)
	if err != nil {
		t.Fatalf("query t: %v", err)
	}
	count := 0

	for {
		if _, err := rows.Next(ctx); err != nil {
			break
		}
		count++
	}
	_ = rows.Close()
	if count != 1 {
		t.Fatalf("rows in t after reopen = %d, want 1 (the tx's insert must be durable)", count)
	}
	if _, err := db2.Exec(ctx, `insert t2 [ { id = 9 } ]`); err != nil {
		t.Fatalf("insert into t2 after reopen: %v (the DDL must be durable)", err)
	}
}

func TestDDL_InTxRollbackLeavesTable(t *testing.T) {
	db, dbPath := openPinTestDB(t)
	ctx := context.Background()

	sess := db.NewSession()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `create table kept { id = int }`); err != nil {
		t.Fatalf("create table in tx: %v", err)
	}

	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Rollback after in-tx DDL = %v, want ErrTxClosed", err)
	}

	// The table survives: DDL is never rolled back.
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.Exec(ctx, `insert kept [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert into kept after reopen: %v (the table must survive)", err)
	}
}

func TestDDL_DropAutoCommitsOpenTx(t *testing.T) {
	db, dbPath := openPinTestDB(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	sess := db.NewSession()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	if _, err := sess.Exec(ctx, `drop table t`, nil); err != nil {
		t.Fatalf("drop table in tx: %v", err)
	}

	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Rollback after in-tx drop = %v, want ErrTxClosed", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.Query(ctx, `from t`); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("query dropped table after reopen = %v, want ErrTableNotFound", err)
	}
}

func TestDDL_FailureKeepsCommittedWork(t *testing.T) {
	db, dbPath := openPinTestDB(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	sess := db.NewSession()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	// A failing DDL (duplicate table name) ends the transaction with the
	// earlier work committed and returns the error.
	if _, err := sess.Exec(ctx, `create table t { id = int }`, nil); err == nil {
		t.Fatal("duplicate create table must fail")
	}

	// The session is back in autocommit: this insert commits on its own.
	if _, err := sess.Exec(ctx, `insert t [ { id = 2 } ]`, nil); err != nil {
		t.Fatalf("autocommit insert after failed DDL: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	rows, err := db2.Query(ctx, `from t`)
	if err != nil {
		t.Fatalf("query t: %v", err)
	}
	count := 0

	for {
		if _, err := rows.Next(ctx); err != nil {
			break
		}
		count++
	}
	_ = rows.Close()
	if count != 2 {
		t.Fatalf("rows in t after reopen = %d, want 2 (tx insert + autocommit insert)", count)
	}
}
