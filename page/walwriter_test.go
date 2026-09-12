package page

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestWALWriter_OpenClose(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}

	if wal.LSN() != 0 {
		t.Errorf("initial LSN = %d, expected 0", wal.LSN())
	}
	if wal.Offset() != 0 {
		t.Errorf("initial offset = %d, expected 0", wal.Offset())
	}

	if err := wal.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestWALWriter_AppendFrame(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	payload := []byte("page write payload")
	frame := NewWALFrame(1, 10, 5, FrameTypePageWrite, len(payload))

	lsn, err := wal.AppendFrame(frame, payload)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	if lsn != 1 {
		t.Errorf("appended LSN = %d, expected 1", lsn)
	}

	// Offset should advance by header + payload
	expectedOffset := int64(WALFrameHeaderSize + len(payload))
	if wal.Offset() != expectedOffset {
		t.Errorf("offset = %d, expected %d", wal.Offset(), expectedOffset)
	}

	// LSN advances monotonically
	lsn2, err := wal.AppendFrame(NewWALFrame(2, 10, 6, FrameTypePageWrite, 0), nil)
	if err != nil {
		t.Fatalf("AppendFrame 2 failed: %v", err)
	}
	if lsn2 != 2 {
		t.Errorf("second LSN = %d, expected 2", lsn2)
	}
	if wal.LSN() != 2 {
		t.Errorf("current LSN = %d, expected 2", wal.LSN())
	}
}

func TestWALWriter_CommitFsync(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	// Append a page write frame, then commit
	payload := []byte("committed page data")
	_, err = wal.AppendFrame(NewWALFrame(1, 42, 3, FrameTypePageWrite, len(payload)), payload)
	if err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}

	// Commit writes a Commit Mark (Type 3) and fsyncs
	if err := wal.Commit(42); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// LSN should advance by 1 for the commit mark
	if wal.LSN() != 2 {
		t.Errorf("LSN after commit = %d, expected 2", wal.LSN())
	}

	// Verify the commit mark frame is at the end of the file
	commitOffset := wal.Offset() - int64(WALFrameHeaderSize)
	if commitOffset != int64(WALFrameHeaderSize+len(payload)) {
		t.Errorf("commit mark offset = %d, expected %d", commitOffset, WALFrameHeaderSize+len(payload))
	}
}

func TestWALWriter_Abort(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	if err := wal.Abort(7); err != nil {
		t.Fatalf("Abort failed: %v", err)
	}

	if wal.LSN() != 1 {
		t.Errorf("LSN after abort = %d, expected 1", wal.LSN())
	}
}

func TestWALWriter_Errors(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}

	// Operations after close must fail
	if err := wal.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	if _, err := wal.AppendFrame(NewWALFrame(1, 1, 1, FrameTypePageWrite, 0), nil); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on append after close, got %v", err)
	}
	if err := wal.Commit(1); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on commit after close, got %v", err)
	}
	if err := wal.Abort(1); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on abort after close, got %v", err)
	}
	if err := wal.Sync(); !errors.Is(err, ErrWALClosed) {
		t.Errorf("expected ErrWALClosed on sync after close, got %v", err)
	}
}

func TestWALWriter_ConcurrentAppends(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	wal, err := OpenWALWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	defer wal.Close()

	var wg sync.WaitGroup
	const writers = 8
	const framesPerWriter = 25

	wg.Add(writers)
	for range writers {
		go func() {
			defer wg.Done()
			for range framesPerWriter {
				_, err := wal.AppendFrame(NewWALFrame(0, 1, 1, FrameTypePageWrite, 0), nil)
				if err != nil {
					t.Errorf("concurrent append failed: %v", err)
					return
				}
			}
		}()
	}

	wg.Wait()

	// Every frame must have been assigned a unique LSN
	if wal.LSN() != writers*framesPerWriter {
		t.Errorf("LSN = %d, expected %d", wal.LSN(), writers*framesPerWriter)
	}
}
