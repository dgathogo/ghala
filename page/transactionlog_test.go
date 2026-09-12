package page

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTransactionLog_BeginRecordsStartOffset(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)

	// Append a frame first so the start offset is non-zero
	_, err = wal.AppendFrame(NewWALFrame(0, 1, 1, FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	offsetBeforeBegin := wal.Offset()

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

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)

	_ = tl.Begin(7)
	startOffset := tl.StartOffset(7)

	// Append a page write frame for the transaction
	_, err = wal.AppendFrame(NewWALFrame(0, 7, 3, FrameTypePageWrite, 4), []byte("data"))
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}

	// Rollback appends an Abort Mark (Type 4)
	if err := tl.Rollback(7); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}

	// Append-only: the WAL offset must have ADVANCED past the start offset, not truncated back
	if wal.Offset() <= startOffset {
		t.Errorf("WAL offset %d must advance past start offset %d (no truncation)", wal.Offset(), startOffset)
	}

	// LSN advanced by 2 (page write + abort mark)
	if wal.LSN() != 2 {
		t.Errorf("LSN = %d, expected 2", wal.LSN())
	}
}

func TestTransactionLog_Commit(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)

	_ = tl.Begin(5)
	_, err = wal.AppendFrame(NewWALFrame(0, 5, 2, FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}

	if err := tl.Commit(5); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Commit appends a Commit Mark (Type 3) and fsyncs
	if wal.LSN() != 2 {
		t.Errorf("LSN = %d, expected 2", wal.LSN())
	}
}

func TestTransactionLog_StartOffsetNotFound(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)

	if tl.StartOffset(999) != -1 {
		t.Errorf("StartOffset for unknown txID = %d, expected -1", tl.StartOffset(999))
	}
}

func TestTransactionLog_RollbackDiscardedInRecovery(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}

	tl := NewTransactionLog(wal)

	// Committed transaction 1
	_ = tl.Begin(1)
	_, err = wal.AppendFrame(NewWALFrame(0, 1, 10, FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	_ = tl.Commit(1)

	// Aborted transaction 2
	_ = tl.Begin(2)
	_, err = wal.AppendFrame(NewWALFrame(0, 2, 20, FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	_ = tl.Rollback(2)

	// Read the WAL file back and run recovery
	fileSize := wal.Offset()
	_ = wal.Close()

	f, err := os.OpenFile(walPath, os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatalf("open WAL for read failed: %v", err)
	}
	buf := make([]byte, int(fileSize))
	n, err := f.ReadAt(buf, 0)
	if err != nil {
		t.Fatalf("read WAL failed: %v", err)
	}
	_ = f.Close()
	buf = buf[:n]

	rec := AnalyzeWAL(buf)

	// Tx 1 committed, Tx 2 aborted
	if !rec.IsCommitted(1) {
		t.Error("Tx 1 should be committed")
	}
	if rec.IsCommitted(2) {
		t.Error("Tx 2 (aborted) should NOT be committed")
	}

	// Tx 2's page write frame must not be replayed
	pageWriteTx2 := NewWALFrame(0, 2, 20, FrameTypePageWrite, 0)
	if rec.ShouldReplay(pageWriteTx2, 0) {
		t.Error("aborted transaction's page write should not be replayed")
	}
}
