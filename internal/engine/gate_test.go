package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
	"time"
)

// Contract tests for the database concurrency gate:
//
// - Single writer: at most one write transaction is active at a time. A second
//   BeginTx waits until the first commits or rolls back.
// - Busy timeout: a writer that cannot take the gate within the configured
//   timeout fails with ErrDatabaseBusy, never a hang.
// - Autocommit mutations are writers too: an autocommit Exec waits for an open
//   transaction and fails with ErrDatabaseBusy past the timeout.
// - Rollback-mode isolation: a reader query started while a write transaction
//   is open blocks until the transaction closes, then sees exactly the
//   committed state - never the transaction's uncommitted rows.
// - A read query inside the write transaction itself must not deadlock: the
//   transaction already holds the gate exclusively.

func openGateDB(t *testing.T, opts Options) (*Database, *Session, *Session) {
	t.Helper()
	db, err := GetOrCreateWithOptions(":memory:", opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	return db, db.NewSession(), db.NewSession()
}

func drainRows(t *testing.T, rows driver.Rows, want int) {
	t.Helper()
	count := 0
	var dest [1]driver.Value
	for {
		err := rows.Next(dest[:])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("rows.Next: %v", err)
		}
		count++
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if count != want {
		t.Fatalf("rows = %d, want %d", count, want)
	}
}

func TestWriteMu_OnlyOneWriteTxAtATime(t *testing.T) {
	db, sessA, _ := openGateDB(t, Options{})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}

	// A second writer must wait, not interleave.
	acquired := make(chan error, 1)
	go func() {
		txB, err := db.BeginTx(ctx)
		if err != nil {
			acquired <- err
			return
		}
		acquired <- nil
		_ = txB.Rollback()
	}()

	select {
	case err := <-acquired:
		t.Fatalf("second BeginTx succeeded while the first was open: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := txA.Commit(); err != nil {
		t.Fatalf("Commit A: %v", err)
	}
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("second BeginTx after commit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second BeginTx never acquired the gate after the first committed")
	}
}

func TestWriteMu_BusyTimeoutReturnsErrDatabaseBusy(t *testing.T) {
	db, sessA, _ := openGateDB(t, Options{BusyTimeout: 50 * time.Millisecond})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()

	_, err = db.BeginTx(ctx)
	if !errors.Is(err, ErrDatabaseBusy) {
		t.Fatalf("BeginTx past busy timeout = %v, want ErrDatabaseBusy", err)
	}
}

func TestWriteMu_AutocommitWaitsForOpenTx(t *testing.T) {
	_, sessA, sessB := openGateDB(t, Options{BusyTimeout: 50 * time.Millisecond})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}

	_, err = sessB.Exec(ctx, `insert t [ { id = 1 } ]`, nil)
	if !errors.Is(err, ErrDatabaseBusy) {
		t.Fatalf("autocommit insert during open tx = %v, want ErrDatabaseBusy", err)
	}

	if err := txA.Commit(); err != nil {
		t.Fatalf("Commit A: %v", err)
	}
	if _, err := sessB.Exec(ctx, `insert t [ { id = 2 } ]`, nil); err != nil {
		t.Fatalf("autocommit insert after commit: %v", err)
	}
}

func TestGate_ReaderBlocksDuringWriteTx(t *testing.T) {
	_, sessA, sessB := openGateDB(t, Options{})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}
	if _, err := txA.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	// A concurrent reader must not observe the uncommitted row: its query
	// cannot even start streaming while the writer holds the gate.
	type result struct {
		count int
		err   error
	}
	done := make(chan result, 1)
	go func() {
		rows, err := sessB.Query(ctx, `from t`, nil)
		if err != nil {
			done <- result{err: err}
			return
		}
		count := 0
		var dest [1]driver.Value
		for {
			err := rows.Next(dest[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				done <- result{err: err}
				return
			}
			count++
		}
		_ = rows.Close()
		done <- result{count: count}
	}()

	select {
	case r := <-done:
		t.Fatalf("reader completed during open write tx: count=%d err=%v", r.count, r.err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := txA.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("reader after commit: %v", r.err)
		}
		if r.count != 1 {
			t.Fatalf("reader saw %d rows after commit, want 1", r.count)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader never completed after the transaction committed")
	}
}

func TestGate_ReaderSeesNoRolledBackRows(t *testing.T) {
	_, sessA, sessB := openGateDB(t, Options{})

	ctx := context.Background()
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx A: %v", err)
	}
	if _, err := txA.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		rows, err := sessB.Query(ctx, `from t`, nil)
		if err != nil {
			done <- err
			return
		}
		var dest [1]driver.Value
		for {
			err := rows.Next(dest[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				done <- err
				return
			}
		}
		_ = rows.Close()
		done <- nil
	}()

	time.Sleep(50 * time.Millisecond)
	if err := txA.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reader after rollback: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader never completed after the transaction rolled back")
	}

	// The rolled-back row must not be visible after the reader proceeds.
	rows, err := sessB.Query(ctx, `from t`, nil)
	if err != nil {
		t.Fatalf("query after rollback: %v", err)
	}
	drainRows(t, rows, 0)
}

func TestGate_QueryInsideTxDoesNotDeadlock(t *testing.T) {
	_, sessA, _ := openGateDB(t, Options{})

	ctx := context.Background()
	if _, err := sessA.Exec(ctx, `insert t [ { id = 1 } ]`, nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	txA, err := sessA.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = txA.Rollback() }()

	// The transaction holds the gate exclusively; its own read query must
	// stream without taking the read gate again.
	finished := make(chan error, 1)
	go func() {
		rows, err := sessA.Query(ctx, `from t`, nil)
		if err != nil {
			finished <- err
			return
		}
		var dest [1]driver.Value
		for {
			err := rows.Next(dest[:])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				finished <- err
				return
			}
		}
		_ = rows.Close()
		finished <- nil
	}()

	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("query inside tx: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("query inside the write transaction deadlocked on the read gate")
	}
}
