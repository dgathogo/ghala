package page

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSession_BeginCommit(t *testing.T) {
	dir := t.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

	if sess.State() != SessionIdle {
		t.Errorf("initial state = %v, expected SessionIdle", sess.State())
	}

	if err := sess.Begin(); err != nil {
		t.Fatalf("Begin failed: %v", err)
	}
	if sess.State() != SessionInTransaction {
		t.Errorf("state after Begin = %v, expected SessionInTransaction", sess.State())
	}
	if !sess.InTransaction() {
		t.Error("expected InTransaction after Begin")
	}

	if err := sess.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	if sess.State() != SessionIdle {
		t.Errorf("state after Commit = %v, expected SessionIdle", sess.State())
	}
}

func TestSession_StatementErrorEntersErrorState(t *testing.T) {
	dir := t.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

	_ = sess.Begin()
	lsnBefore := wal.LSN()

	// Statement failure -> automatic Abort Mark + error state
	if err := sess.StatementError(); err != nil {
		t.Fatalf("StatementError failed: %v", err)
	}

	if sess.State() != SessionError {
		t.Errorf("state after StatementError = %v, expected SessionError", sess.State())
	}
	if !sess.IsInErrorState() {
		t.Error("expected IsInErrorState after StatementError")
	}

	// An Abort Mark (Type 4) must have been appended
	if wal.LSN() != lsnBefore+1 {
		t.Errorf("LSN = %d, expected %d (abort mark appended)", wal.LSN(), lsnBefore+1)
	}
}

func TestSession_ErrorStateOnlyRollbackAccepted(t *testing.T) {
	dir := t.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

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
	if sess.State() != SessionIdle {
		t.Errorf("state after Rollback = %v, expected SessionIdle", sess.State())
	}
}

func TestSession_RollbackClearsErrorState(t *testing.T) {
	dir := t.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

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
	wal, err := OpenWALWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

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
	wal, err := OpenWALWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

	_ = sess.Begin()
	tx1 := sess.TxID()
	_ = sess.Commit()

	_ = sess.Begin()
	tx2 := sess.TxID()

	if tx2 <= tx1 {
		t.Errorf("expected monotonically increasing TxID: tx1=%d tx2=%d", tx1, tx2)
	}
}
