package txn

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/wal"
)

// Contract tests for the WAL transaction log: rollback appends an abort mark
// without truncating the log, commit appends a durable commit mark, and
// recovery drops an aborted transaction's frames while keeping committed ones.

func TestTransactionLog_RollbackAppendOnly(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)

	// Append a page write frame for the transaction, then roll it back. The
	// abort mark is appended (the WAL offset advances); the log is not
	// truncated.
	_, err = w.AppendFrame(wal.NewFrame(0, 7, 3, wal.FrameTypePageWrite, 4), []byte("data"))
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	offsetBefore := w.Offset()

	if err := tl.Rollback(7); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}

	if w.Offset() <= offsetBefore {
		t.Errorf("WAL offset %d must advance past the pre-rollback offset %d (no truncation)", w.Offset(), offsetBefore)
	}

	// LSN advanced by 2 for this transaction's writer (page write + abort mark)
	if w.LSN() != 2 {
		t.Errorf("LSN = %d, expected 2", w.LSN())
	}
}

func TestTransactionLog_Commit(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)

	_, err = w.AppendFrame(wal.NewFrame(0, 5, 2, wal.FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}

	if err := tl.Commit(5); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Commit appends a Commit Mark (FrameTypeCommitMark) and fsyncs
	if w.LSN() != 2 {
		t.Errorf("LSN = %d, expected 2", w.LSN())
	}
}

func TestTransactionLog_RollbackDiscardedInRecovery(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}

	tl := NewTransactionLog(w)

	// Tx 1: write page 1, commit
	_, err = w.AppendFrame(wal.NewFrame(0, 1, 1, wal.FrameTypePageWrite, 4), []byte("data"))
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	if err := tl.Commit(1); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Tx 2: write page 2, rollback
	frame2 := wal.NewFrame(0, 2, 2, wal.FrameTypePageWrite, 4)
	_, err = w.AppendFrame(frame2, []byte("data"))
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	if err := tl.Rollback(2); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}

	walSize := w.Offset()
	_ = w.Close()

	// Replay WAL
	f, err := os.OpenFile(walPath, os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatalf("open WAL for read failed: %v", err)
	}
	buf := make([]byte, int(walSize))
	n, err := f.ReadAt(buf, 0)
	if err != nil {
		t.Fatalf("read WAL failed: %v", err)
	}
	_ = f.Close()
	buf = buf[:n]

	rec := wal.AnalyzeWAL(buf)
	if !rec.IsCommitted(1) {
		t.Error("Tx 1 should be committed")
	}
	if rec.IsCommitted(2) {
		t.Error("Tx 2 (aborted) should NOT be committed")
	}

	// ShouldReplay for aborted frame must return false
	if rec.ShouldReplay(frame2, 0) {
		t.Error("aborted transaction's page write should not be replayed")
	}
}
