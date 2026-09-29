package txn

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/wal"
)

func TestSession_BeginCommit(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	if sess.State() != TxIdle {
		t.Errorf("initial state = %v, expected TxIdle", sess.State())
	}

	if err := sess.Begin(); err != nil {
		t.Fatalf("Begin failed: %v", err)
	}
	if sess.State() != TxActive {
		t.Errorf("state after Begin = %v, expected TxActive", sess.State())
	}
	if !sess.InTransaction() {
		t.Error("expected InTransaction after Begin")
	}

	if err := sess.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	if sess.State() != TxIdle {
		t.Errorf("state after Commit = %v, expected TxIdle", sess.State())
	}
}

func TestSession_StatementErrorEntersErrorState(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	_ = sess.Begin()
	lsnBefore := w.LSN()

	// Statement failure -> automatic Abort Mark + error state
	if err := sess.StatementError(); err != nil {
		t.Fatalf("StatementError failed: %v", err)
	}

	if sess.State() != TxAborted {
		t.Errorf("state after StatementError = %v, expected TxAborted", sess.State())
	}
	if !sess.IsInErrorState() {
		t.Error("expected IsInErrorState after StatementError")
	}

	// An Abort Mark (FrameTypeAbortMark) must have been appended
	if w.LSN() != lsnBefore+1 {
		t.Errorf("LSN = %d, expected %d (abort mark appended)", w.LSN(), lsnBefore+1)
	}
}

func TestSession_ErrorStateOnlyRollbackAccepted(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	_ = sess.Begin()
	_ = sess.StatementError()

	// In error state, only ROLLBACK is accepted (PostgreSQL behavior)
	if err := sess.Begin(); !errors.Is(err, ErrTransactionAborted) {
		t.Errorf("Begin in error state = %v, expected ErrTransactionAborted", err)
	}
	if err := sess.Commit(); !errors.Is(err, ErrTransactionAborted) {
		t.Errorf("Commit in error state = %v, expected ErrTransactionAborted", err)
	}
	if err := sess.StatementError(); !errors.Is(err, ErrTransactionAborted) {
		t.Errorf("StatementError in error state = %v, expected ErrTransactionAborted", err)
	}

	// ROLLBACK is accepted and clears the error state
	if err := sess.Rollback(); err != nil {
		t.Fatalf("Rollback in error state failed: %v", err)
	}
	if sess.State() != TxIdle {
		t.Errorf("state after Rollback = %v, expected TxIdle", sess.State())
	}
}

func TestSession_RollbackClearsErrorState(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	_ = sess.Begin()
	_ = sess.StatementError()

	_ = sess.Rollback()

	if sess.IsInErrorState() {
		t.Error("error state should be cleared after Rollback")
	}
	if sess.InTransaction() {
		t.Error("should not be in a transaction after Rollback")
	}

	// A new transaction can begin after recovery from error state
	if err := sess.Begin(); err != nil {
		t.Fatalf("Begin after Rollback failed: %v", err)
	}
}

func TestSession_OperationsWithoutTransaction(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	// Commit without an active transaction
	if err := sess.Commit(); !errors.Is(err, ErrNoActiveTransaction) {
		t.Errorf("Commit without transaction = %v, expected ErrNoActiveTransaction", err)
	}

	// Rollback without an active transaction
	if err := sess.Rollback(); !errors.Is(err, ErrNoActiveTransaction) {
		t.Errorf("Rollback without transaction = %v, expected ErrNoActiveTransaction", err)
	}

	// StatementError without an active transaction
	if err := sess.StatementError(); !errors.Is(err, ErrNoActiveTransaction) {
		t.Errorf("StatementError without transaction = %v, expected ErrNoActiveTransaction", err)
	}
}

func TestSession_TransactionIDsAreUnique(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	_ = sess.Begin()
	tx1 := sess.TxID()
	_ = sess.Commit()

	_ = sess.Begin()
	tx2 := sess.TxID()

	if tx2 <= tx1 {
		t.Errorf("expected monotonically increasing TxID: tx1=%d tx2=%d", tx1, tx2)
	}
}

func TestSession_CloseImplicitCommit(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "close_commit.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	// Close idle session is a no-op
	if err := sess.Close(); err != nil {
		t.Fatalf("Close idle failed: %v", err)
	}

	// Begin tx and close on active session -> implicit commit
	sess2 := NewTransaction(tl)
	if err := sess2.Begin(); err != nil {
		t.Fatalf("Begin failed: %v", err)
	}
	lsnBefore := w.LSN()

	if err := sess2.Close(); err != nil {
		t.Fatalf("Close in-tx failed: %v", err)
	}
	if sess2.State() != TxIdle {
		t.Errorf("expected state TxIdle, got %v", sess2.State())
	}
	if w.LSN() != lsnBefore+1 {
		t.Errorf("expected Commit Mark appended on Close: lsnBefore=%d, now=%d", lsnBefore, w.LSN())
	}
}

func TestSession_CloseIdempotentAndRejectsOperations(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "close_idempotent.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	_ = sess.Begin()
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	if !sess.IsClosed() {
		t.Error("expected IsClosed to be true after Close")
	}

	// Idempotent close
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}

	// Operations on closed session must return ErrTransactionClosed
	if err := sess.Begin(); !errors.Is(err, ErrTransactionClosed) {
		t.Errorf("Begin on closed = %v, expected ErrTransactionClosed", err)
	}
	if err := sess.Commit(); !errors.Is(err, ErrTransactionClosed) {
		t.Errorf("Commit on closed = %v, expected ErrTransactionClosed", err)
	}
	if err := sess.Rollback(); !errors.Is(err, ErrTransactionClosed) {
		t.Errorf("Rollback on closed = %v, expected ErrTransactionClosed", err)
	}
	if err := sess.StatementError(); !errors.Is(err, ErrTransactionClosed) {
		t.Errorf("StatementError on closed = %v, expected ErrTransactionClosed", err)
	}
}

func TestSession_ConcurrentClose(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "concurrent_close.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)
	_ = sess.Begin()

	var wg sync.WaitGroup
	const closers = 16
	wg.Add(closers)
	for range closers {
		go func() {
			defer wg.Done()
			_ = sess.Close()
		}()
	}
	wg.Wait()

	if !sess.IsClosed() {
		t.Error("expected session to be closed")
	}
}
