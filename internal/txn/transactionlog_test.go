package txn

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/wal"
)

func TestTransactionLog_BeginRecordsStartOffset(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)

	// Append a frame first so the start offset is non-zero
	_, err = w.AppendFrame(wal.NewFrame(0, 1, 1, wal.FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	offsetBeforeBegin := w.Offset()

	if err := tl.Begin(42); err != nil {
		t.Fatalf("Begin failed: %v", err)
	}

	if tl.StartOffset(42) != offsetBeforeBegin {
		t.Errorf("start offset = %d, expected %d", tl.StartOffset(42), offsetBeforeBegin)
	}
}

func TestTransactionLog_RollbackAppendOnly(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)

	_ = tl.Begin(7)
	startOffset := tl.StartOffset(7)

	// Append a page write frame for the transaction
	_, err = w.AppendFrame(wal.NewFrame(0, 7, 3, wal.FrameTypePageWrite, 4), []byte("data"))
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}

	// Rollback appends an Abort Mark (FrameTypeAbortMark)
	if err := tl.Rollback(7); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}

	// Append-only: the WAL offset must have ADVANCED past the start offset, not truncated back
	if w.Offset() <= startOffset {
		t.Errorf("WAL offset %d must advance past start offset %d (no truncation)", w.Offset(), startOffset)
	}

	// LSN advanced by 2 (page write + abort mark)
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

	_ = tl.Begin(5)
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

func TestTransactionLog_StartOffsetNotFound(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)

	if tl.StartOffset(999) != -1 {
		t.Errorf("StartOffset for unknown txID = %d, expected -1", tl.StartOffset(999))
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

	// Tx 1: begin, write page 1, commit
	_ = tl.Begin(1)
	_, err = w.AppendFrame(wal.NewFrame(0, 1, 1, wal.FrameTypePageWrite, 4), []byte("data"))
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	_ = tl.Commit(1)

	// Tx 2: begin, write page 2, rollback
	_ = tl.Begin(2)
	frame2 := wal.NewFrame(0, 2, 2, wal.FrameTypePageWrite, 4)
	_, err = w.AppendFrame(frame2, []byte("data"))
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	_ = tl.Rollback(2)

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
