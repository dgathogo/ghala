package wal

import (
	"errors"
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
