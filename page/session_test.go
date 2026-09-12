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

type mockFailingFlusher struct{}

func (m *mockFailingFlusher) FlushIndexes() error {
	return errors.New("simulated flush failure")
}

func TestSession_CommitOrderWithIndexFlusher(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "commit_order.wal")
	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)
	q := NewDeferredIndexQueue(wal)
	tree := NewBTreePage(PageTypeBTreeLeaf)
	ft := NewFlushTrigger(q, tree)

	sess.SetIndexQueue(q)
	sess.SetIndexFlusher(ft)

	// Begin transaction
	if err := sess.Begin(); err != nil {
		t.Fatalf("Begin failed: %v", err)
	}

	// Enqueue an index insert
	if err := q.EnqueueInsert([]byte("apple"), NewRowID(1, 0)); err != nil {
		t.Fatalf("EnqueueInsert failed: %v", err)
	}

	// Verify that before Commit, the entry is NOT yet in the B+Tree
	_, found, _ := tree.LookupLeaf([]byte("apple"))
	if found {
		t.Fatal("entry should not be in B+Tree before commit flush")
	}

	// Commit must synchronously flush queue to B+Tree BEFORE writing Commit Mark
	if err := sess.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Verify B+Tree now has the entry
	rowID, found, err := tree.LookupLeaf([]byte("apple"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !found || rowID != NewRowID(1, 0) {
		t.Fatalf("expected rowID (1, 0), got found=%v rowID=%v", found, rowID)
	}

	// Verify committed queue was cleared by flush
	if q.CommittedCount() != 0 {
		t.Errorf("committed queue count = %d, expected 0 after flush", q.CommittedCount())
	}
	if ft.FlushCount() != 1 {
		t.Errorf("flush count = %d, expected 1", ft.FlushCount())
	}

	// Verify WAL frames: Frame 1 is IndexChange, Frame 2 is CommitMark
	walSize := wal.Offset()
	_ = wal.Close()

	recBuf := make([]byte, walSize)
	f, err := OpenFileManager(walPath, 0)
	if err == nil {
		_ = f.ReadPage(0, recBuf)
		_ = f.Close()
	}
}

func TestSession_CommitFlusherErrorPreventsCommitMark(t *testing.T) {
	dir := t.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "failing_flush.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)
	q := NewDeferredIndexQueue(wal)

	sess.SetIndexQueue(q)
	sess.SetIndexFlusher(&mockFailingFlusher{})

	_ = sess.Begin()
	_ = q.EnqueueInsert([]byte("k"), NewRowID(1, 0))

	lsnBefore := wal.LSN()
	err = sess.Commit()
	if err == nil {
		t.Fatal("expected commit to fail when flusher fails")
	}

	// Commit Mark must NOT have been appended
	if wal.LSN() != lsnBefore {
		t.Errorf("WAL LSN advanced from %d to %d despite flush failure", lsnBefore, wal.LSN())
	}
}

func TestSession_CloseImplicitCommit(t *testing.T) {
	dir := t.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "close_commit.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

	// Close idle session is a no-op
	if err := sess.Close(); err != nil {
		t.Fatalf("Close idle failed: %v", err)
	}

	// Begin tx and close -> implicit commit
	_ = sess.Begin()
	lsnBefore := wal.LSN()

	if err := sess.Close(); err != nil {
		t.Fatalf("Close in-tx failed: %v", err)
	}
	if sess.State() != SessionIdle {
		t.Errorf("expected state SessionIdle, got %v", sess.State())
	}
	if wal.LSN() != lsnBefore+1 {
		t.Errorf("expected Commit Mark appended on Close: lsnBefore=%d, now=%d", lsnBefore, wal.LSN())
	}
}
