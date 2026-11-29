package wal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for clearing the log with LSN continuity:
//
//   - Clear discards the WAL file's contents but keeps the frame sequence
//     monotonic: the LSN watermark and the durable watermark continue from the
//     highest frame ever written, and the next appended frame takes the next
//     LSN. Page PageLSN stamps and the persisted checkpoint watermark stay
//     comparable across the reset, so replay after a crash still applies every
//     frame newer than a page instead of silently skipping it.
//   - ContinueFrom seeds a cleared log's frame sequence from a known
//     watermark — the checkpoint LSN whose flush captured the cleared frames —
//     so a fresh session never reuses LSNs the base file's pages already
//     carry. The durable watermark rises with it: frames up to the watermark
//     were captured by that checkpoint.

func TestWriterClearKeepsLSNMonotonic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clear.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	frame := NewFrame(0, 7, 3, FrameTypePageWrite, page.PageSize)
	if _, err := w.AppendFrame(frame, make([]byte, page.PageSize)); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	if err := w.Commit(7); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	frame2 := NewFrame(0, 8, 4, FrameTypePageWrite, page.PageSize)
	if _, err := w.AppendFrame(frame2, make([]byte, page.PageSize)); err != nil {
		t.Fatalf("AppendFrame 2: %v", err)
	}

	lsnBefore := w.LSN()
	if lsnBefore == 0 {
		t.Fatal("expected nonzero LSN before Clear")
	}

	if err := w.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after Clear: %v", err)
	}
	if fi.Size() != 0 {
		t.Fatalf("WAL size after Clear = %d, want 0", fi.Size())
	}
	if w.LSN() != lsnBefore {
		t.Fatalf("LSN after Clear = %d, want %d (sequence must not reset)", w.LSN(), lsnBefore)
	}
	if w.DurableLSN() != lsnBefore {
		t.Fatalf("DurableLSN after Clear = %d, want %d", w.DurableLSN(), lsnBefore)
	}

	frame3 := NewFrame(0, 9, 5, FrameTypePageWrite, page.PageSize)
	lsn, err := w.AppendFrame(frame3, make([]byte, page.PageSize))
	if err != nil {
		t.Fatalf("AppendFrame after Clear: %v", err)
	}
	if lsn != lsnBefore+1 {
		t.Fatalf("first frame after Clear has LSN %d, want %d", lsn, lsnBefore+1)
	}
}

func TestWriterContinueFromSeedsClearedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "continue.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	if w.LSN() != 0 {
		t.Fatalf("fresh empty log LSN = %d, want 0", w.LSN())
	}

	w.ContinueFrom(57)

	if w.LSN() != 57 {
		t.Fatalf("LSN after ContinueFrom = %d, want 57", w.LSN())
	}
	if w.DurableLSN() != 57 {
		t.Fatalf("DurableLSN after ContinueFrom = %d, want 57", w.DurableLSN())
	}

	frame := NewFrame(0, 1, 1, FrameTypePageWrite, page.PageSize)
	lsn, err := w.AppendFrame(frame, make([]byte, page.PageSize))
	if err != nil {
		t.Fatalf("AppendFrame after ContinueFrom: %v", err)
	}
	if lsn != 58 {
		t.Fatalf("first frame after ContinueFrom has LSN %d, want 58", lsn)
	}
}

func TestWriterContinueFromNeverMovesBackwards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backwards.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	frame := NewFrame(0, 7, 3, FrameTypePageWrite, page.PageSize)
	if _, err := w.AppendFrame(frame, make([]byte, page.PageSize)); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	if err := w.Commit(7); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	frame2 := NewFrame(0, 8, 4, FrameTypePageWrite, page.PageSize)
	if _, err := w.AppendFrame(frame2, make([]byte, page.PageSize)); err != nil {
		t.Fatalf("AppendFrame 2: %v", err)
	}
	lsnBefore := w.LSN()

	w.ContinueFrom(lsnBefore - 1) // below the current watermark

	if w.LSN() != lsnBefore {
		t.Fatalf("LSN after low-watermark ContinueFrom = %d, want %d", w.LSN(), lsnBefore)
	}
}

func TestWriterClearIfAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clearifat.wal")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	frame := NewFrame(0, 1, 1, FrameTypePageWrite, page.PageSize)
	lsn1, err := w.AppendFrame(frame, make([]byte, page.PageSize))
	if err != nil {
		t.Fatalf("AppendFrame 1: %v", err)
	}
	frame2 := NewFrame(0, 2, 2, FrameTypePageWrite, page.PageSize)
	lsn2, err := w.AppendFrame(frame2, make([]byte, page.PageSize))
	if err != nil {
		t.Fatalf("AppendFrame 2: %v", err)
	}

	cleared, err := w.ClearIfAt(lsn1)
	if err != nil {
		t.Fatalf("ClearIfAt(stale): %v", err)
	}
	if cleared || w.Offset() == 0 {
		t.Fatalf("ClearIfAt(stale) cleared=%v offset=%d, want false and non-zero", cleared, w.Offset())
	}

	cleared, err = w.ClearIfAt(lsn2)
	if err != nil {
		t.Fatalf("ClearIfAt(exact): %v", err)
	}
	if !cleared || w.Offset() != 0 || w.LSN() != lsn2 {
		t.Fatalf("ClearIfAt(exact) cleared=%v offset=%d lsn=%d", cleared, w.Offset(), w.LSN())
	}
}
