package wal

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWALWriter_OpenClose(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}

	if w.LSN() != 0 {
		t.Errorf("initial LSN = %d, expected 0", w.LSN())
	}
	if w.Offset() != 0 {
		t.Errorf("initial offset = %d, expected 0", w.Offset())
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestWALWriter_AppendFrame(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	payload := []byte("page write payload")
	frame := NewFrame(1, 10, 5, FrameTypePageWrite, len(payload))

	lsn, err := w.AppendFrame(frame, payload)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	if lsn != 1 {
		t.Errorf("appended LSN = %d, expected 1", lsn)
	}

	// Offset should advance by header + payload
	expectedOffset := int64(WALFrameHeaderSize + len(payload))
	if w.Offset() != expectedOffset {
		t.Errorf("offset = %d, expected %d", w.Offset(), expectedOffset)
	}

	// LSN advances monotonically
	lsn2, err := w.AppendFrame(NewFrame(2, 10, 6, FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame 2 failed: %v", err)
	}
	if lsn2 != 2 {
		t.Errorf("second LSN = %d, expected 2", lsn2)
	}
	if w.LSN() != 2 {
		t.Errorf("current LSN = %d, expected 2", w.LSN())
	}
}

func TestWALWriter_CommitFsync(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	// Append a page write frame, then commit
	payload := []byte("committed page data")
	_, err = w.AppendFrame(NewFrame(1, 42, 3, FrameTypePageWrite, len(payload)), payload)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}

	// Commit writes a Commit Mark (Type 3) and fsyncs
	if err := w.Commit(42); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// LSN should advance by 1 for the commit mark
	if w.LSN() != 2 {
		t.Errorf("LSN after commit = %d, expected 2", w.LSN())
	}

	// Verify the commit mark frame is at the end of the file
	commitOffset := w.Offset() - int64(WALFrameHeaderSize)
	if commitOffset != int64(WALFrameHeaderSize+len(payload)) {
		t.Errorf("commit mark offset = %d, expected %d", commitOffset, WALFrameHeaderSize+len(payload))
	}
}

func TestWALWriter_Abort(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	if err := w.Abort(7); err != nil {
		t.Fatalf("Abort failed: %v", err)
	}

	if w.LSN() != 1 {
		t.Errorf("LSN after abort = %d, expected 1", w.LSN())
	}
}

func TestWALWriter_Errors(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}

	// Operations after close must fail
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	if _, err := w.AppendFrame(NewFrame(1, 1, 1, FrameTypePageWrite, 0), nil); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on append after close, got %v", err)
	}
	if err := w.Commit(1); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on commit after close, got %v", err)
	}
	if err := w.Abort(1); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on abort after close, got %v", err)
	}
	if err := w.Sync(); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on sync after close, got %v", err)
	}
}

func TestWALWriter_ConcurrentAppends(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	var wg sync.WaitGroup
	const writers = 8
	const framesPerWriter = 25

	wg.Add(writers)
	for range writers {
		go func() {
			defer wg.Done()
			for range framesPerWriter {
				_, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil)
				if err != nil {
					t.Errorf("concurrent append failed: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	if w.LSN() != writers*framesPerWriter {
		t.Errorf("expected LSN = %d, got %d", writers*framesPerWriter, w.LSN())
	}
}

// SPEC.md Section 5: Crash Recovery Process and WAL Append-Only Durability
func TestWALWriter_ReopenPreservesExistingFrames(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w1, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter 1 failed: %v", err)
	}

	payload1 := []byte("frame 1 payload")
	f1 := NewFrame(0, 10, 1, FrameTypePageWrite, len(payload1))
	lsn1, err := w1.AppendFrame(f1, payload1)
	if err != nil || lsn1 != 1 {
		t.Fatalf("AppendFrame 1 failed: lsn=%d, err=%v", lsn1, err)
	}

	if err := w1.Commit(10); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	offsetBeforeClose := w1.Offset()
	lsnBeforeClose := w1.LSN()
	if lsnBeforeClose != 2 {
		t.Fatalf("expected LSN 2 before close, got %d", lsnBeforeClose)
	}
	if err := w1.Close(); err != nil {
		t.Fatalf("Close 1 failed: %v", err)
	}

	// Reopen existing WAL file
	w2, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter 2 failed: %v", err)
	}
	defer w2.Close()

	if w2.Offset() != offsetBeforeClose {
		t.Fatalf("reopened offset = %d, expected %d", w2.Offset(), offsetBeforeClose)
	}
	if w2.LSN() != lsnBeforeClose {
		t.Fatalf("reopened LSN = %d, expected %d", w2.LSN(), lsnBeforeClose)
	}

	// Append frame 3 after reopen
	payload2 := []byte("frame 3 payload after reopen")
	f2 := NewFrame(0, 20, 2, FrameTypePageWrite, len(payload2))
	lsn3, err := w2.AppendFrame(f2, payload2)
	if err != nil {
		t.Fatalf("AppendFrame after reopen failed: %v", err)
	}
	if lsn3 != 3 {
		t.Fatalf("expected LSN 3 after reopen, got %d", lsn3)
	}

	// Verify all 3 frames exist and can be decoded sequentially
	data, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}

	rec := AnalyzeWAL(data)
	if rec.FrameCount() != 3 {
		t.Fatalf("expected 3 valid frames, got %d", rec.FrameCount())
	}
	if !rec.IsCommitted(10) {
		t.Errorf("Tx 10 should remain committed")
	}
}

func TestWALWriter_ReopenTruncatesTornFrame(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "torn.wal")

	w1, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter 1 failed: %v", err)
	}

	payload := []byte("valid frame")
	f1 := NewFrame(0, 10, 1, FrameTypePageWrite, len(payload))
	if _, err := w1.AppendFrame(f1, payload); err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	if err := w1.Commit(10); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	validOffset := w1.Offset()
	_ = w1.Close()

	// Append 15 bytes of corrupt/torn garbage to simulate crash mid-write
	f, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	if _, err := f.Write([]byte("corrupt-garbage")); err != nil {
		t.Fatalf("Write garbage failed: %v", err)
	}
	_ = f.Close()

	// Reopen writer: must detect torn write, truncate file, and set offset to validOffset
	w2, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter 2 failed: %v", err)
	}
	defer w2.Close()

	if w2.Offset() != validOffset {
		t.Fatalf("offset after torn truncate = %d, expected %d", w2.Offset(), validOffset)
	}

	fi, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if fi.Size() != validOffset {
		t.Fatalf("file size on disk = %d, expected %d after truncate", fi.Size(), validOffset)
	}

	// Append frame after truncation
	f2 := NewFrame(0, 20, 2, FrameTypePageWrite, 0)
	lsn, err := w2.AppendFrame(f2, nil)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	if lsn != 3 {
		t.Fatalf("expected LSN 3, got %d", lsn)
	}
}

func TestWALWriter_Truncate(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "truncate.wal")

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	payload := []byte("frame 1")
	f1 := NewFrame(0, 10, 1, FrameTypePageWrite, len(payload))
	_, _ = w.AppendFrame(f1, payload)
	offset1 := w.Offset()

	f2 := NewFrame(0, 20, 2, FrameTypePageWrite, len(payload))
	_, _ = w.AppendFrame(f2, payload)

	// Truncate back to offset1
	if err := w.Truncate(offset1); err != nil {
		t.Fatalf("Truncate failed: %v", err)
	}
	if w.Offset() != offset1 {
		t.Fatalf("offset = %d, expected %d", w.Offset(), offset1)
	}
	if w.LSN() != 1 {
		t.Fatalf("LSN = %d, expected 1", w.LSN())
	}

	fi, _ := os.Stat(walPath)
	if fi.Size() != offset1 {
		t.Fatalf("file size on disk = %d, expected %d", fi.Size(), offset1)
	}

	// Truncate to 0
	if err := w.Truncate(0); err != nil {
		t.Fatalf("Truncate(0) failed: %v", err)
	}
	if w.Offset() != 0 || w.LSN() != 0 {
		t.Fatalf("offset=%d, lsn=%d, expected 0, 0", w.Offset(), w.LSN())
	}

	// Negative truncate offset rejected
	if err := w.Truncate(-1); err == nil {
		t.Fatal("expected error for negative truncate offset")
	}
}
