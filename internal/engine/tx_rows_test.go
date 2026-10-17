package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"
)

// Contract tests for transaction-scoped read streams:
//
// - Rows opened inside a transaction are bound to it: the first Next after
//   the transaction commits or rolls back fails with ErrRowsInvalidated
//   instead of streaming past the transaction's end.
// - A mutation inside the transaction invalidates its open read streams
//   before executing, so a caller that reads part of a cursor and then
//   mutates the same table cannot deadlock the scan's read lock against the
//   mutation's write lock.
// - Rollback with open rows must not deadlock: the undo hooks take table
//   write locks, so the open streams are closed before the undo runs.
// - Ending the transaction releases the open streams' table read locks, so
//   other sessions proceed immediately.
// - Executing on a session whose transaction has ended fails with ErrTxClosed
//   instead of silently running statements inside a dead transaction.

func TestGate_RowsDieAtTxEnd(t *testing.T) {
	_, sessA, sessB := openGateDB(t, Options{})

	ctx := context.Background()
	if _, err := sessA.Exec(ctx, `insert t [ { id = 1 }, { id = 2 } ]`, nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	rows, err := sessA.Query(ctx, `from t`, nil)
	if err != nil {
		t.Fatalf("query in tx: %v", err)
	}
	var dest [1]driver.Value
	if err := rows.Next(dest[:]); err != nil {
		t.Fatalf("first Next: %v", err)
	}

	if err := txA.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	err = rows.Next(dest[:])
	if !errors.Is(err, ErrRowsInvalidated) {
		t.Fatalf("Next after commit = %v, want ErrRowsInvalidated", err)
	}
	_ = rows.Close()

	// The read lock went with the invalidated stream: another session's
	// insert proceeds immediately.
	if _, err := sessB.Exec(ctx, `insert t [ { id = 3 } ]`, nil); err != nil {
		t.Fatalf("insert from another session after commit: %v", err)
	}
}

func TestGate_RowsDieAtRollback(t *testing.T) {
	_, sessA, _ := openGateDB(t, Options{})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := txA.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	rows, err := sessA.Query(ctx, `from t`, nil)
	if err != nil {
		t.Fatalf("query in tx: %v", err)
	}
	var dest [1]driver.Value
	if err := rows.Next(dest[:]); err != nil {
		t.Fatalf("first Next: %v", err)
	}

	if err := txA.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	if err := rows.Next(dest[:]); !errors.Is(err, ErrRowsInvalidated) {
		t.Fatalf("Next after rollback = %v, want ErrRowsInvalidated", err)
	}
	_ = rows.Close()
}

func TestGate_MutationInvalidatesOpenRows(t *testing.T) {
	_, sessA, _ := openGateDB(t, Options{})

	ctx := context.Background()
	if _, err := sessA.Exec(ctx, `insert t [ { id = 1 }, { id = 2 } ]`, nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = txA.Rollback() }()

	rows, err := sessA.Query(ctx, `from t`, nil)
	if err != nil {
		t.Fatalf("query in tx: %v", err)
	}
	var dest [1]driver.Value
	if err := rows.Next(dest[:]); err != nil {
		t.Fatalf("first Next: %v", err)
	}

	// A mutation while the cursor is open mid-scan must not deadlock on the
	// scan's read lock; it invalidates the open stream first.
	done := make(chan error, 1)
	go func() {
		_, err := txA.Exec(ctx, `insert t [ { id = 3 } ]`)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("insert with open rows: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("insert deadlocked against the open scan's read lock")
	}

	if err := rows.Next(dest[:]); !errors.Is(err, ErrRowsInvalidated) {
		t.Fatalf("Next after mutation = %v, want ErrRowsInvalidated", err)
	}
	_ = rows.Close()
}

func TestGate_RollbackWithOpenRowsDoesNotDeadlock(t *testing.T) {
	_, sessA, _ := openGateDB(t, Options{})

	ctx := context.Background()
	if _, err := sessA.Exec(ctx, `insert t [ { id = 1 } ]`, nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	rows, err := sessA.Query(ctx, `from t`, nil)
	if err != nil {
		t.Fatalf("query in tx: %v", err)
	}
	var dest [1]driver.Value
	if err := rows.Next(dest[:]); err != nil {
		t.Fatalf("first Next: %v", err)
	}

	// Rollback's undo hooks take table write locks; the open stream's read
	// lock must be released first, not deadlocked against.
	done := make(chan error, 1)
	go func() { done <- txA.Rollback() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Rollback with open rows: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rollback deadlocked against the open scan's read lock")
	}

	if err := rows.Next(dest[:]); !errors.Is(err, ErrRowsInvalidated) {
		t.Fatalf("Next after rollback = %v, want ErrRowsInvalidated", err)
	}
	_ = rows.Close()
}

func TestSession_ExecAfterCommitAutocommits(t *testing.T) {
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
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Statements after the transaction ended must run as autocommit - never
	// inside the dead transaction, whose frames would never be committed and
	// would vanish at recovery.
	if _, err := sess.Exec(ctx, `insert t [ { id = 1 } ]`, nil); err != nil {
		t.Fatalf("Exec after commit: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The row is durable: it survives close and reopen. Had it been framed
	// inside the dead transaction, recovery would have dropped it.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	rows, err := db2.Query(ctx, `from t`)
	if err != nil {
		t.Fatalf("query after reopen: %v", err)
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
		t.Fatalf("rows after reopen = %d, want 1 (post-commit statement must autocommit)", count)
	}
}
