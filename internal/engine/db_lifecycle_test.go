package engine

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

// Contract: Release and GetOrCreateWithOptions never race so a caller never
// receives a Database that is concurrently torn down by Release.
func TestDatabase_ReleaseGetOrCreateRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifecycle.ghala")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				db, err := GetOrCreate(path)
				if err != nil {
					t.Errorf("GetOrCreate: %v", err)
					return
				}
				if db.IsClosed() {
					t.Errorf("GetOrCreate returned a closed Database")
				}
				if err := db.Release(); err != nil {
					t.Errorf("Release: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// Contract: closing a Database while autocommit DML is running never panics or
// writes to a closed WAL/FileManager.
func TestDatabase_CloseDuringAutocommitDML(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "close_dml.ghala")
	db, err := GetOrCreate(path)
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if _, err := db.Exec(ctx, "create table t { id = int, v = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 50 {
			_, err := db.Exec(ctx, "insert t [ { id: $1, v: $2 } ]", i, i)
			if err != nil {
				return
			}
		}
	})
	_ = db.Close()
	wg.Wait()
}

// Contract: calling Exec on a transaction that was explicitly committed or
// rolled back returns ErrTxClosed instead of silently running autocommit.
func TestTx_ExecAfterCommitOrRollbackReturnsErrTxClosed(t *testing.T) {
	ctx := context.Background()
	db, err := GetOrCreate(filepath.Join(t.TempDir(), "tx_closed.ghala"))
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(ctx, "create table t { id = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	tx1, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx 1: %v", err)
	}
	if err := tx1.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, err := tx1.Exec(ctx, "insert t [ { id: 1 } ]"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Exec after Commit = %v, want ErrTxClosed", err)
	}

	tx2, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx 2: %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, err := tx2.Exec(ctx, "insert t [ { id: 2 } ]"); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("Exec after Rollback = %v, want ErrTxClosed", err)
	}
}

// Contract: a writer waiting on writerMu honors context cancellation instead of
// blocking until busyTimeout.
func TestWriteGate_HonorsContextCancel(t *testing.T) {
	ctx := context.Background()
	db, err := GetOrCreate(filepath.Join(t.TempDir(), "gate_cancel.ghala"))
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.BeginTx(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("BeginTx with canceled ctx = %v, want context.Canceled", err)
	}
}
