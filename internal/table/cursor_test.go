package table

import (
	"errors"
	"io"
	"testing"
	"time"
)

// Contract tests for cursor lifetime under the single-writer gate:
//
// - A scan holds the table read lock for its lifetime: a mutation started
//   while a cursor is open mid-scan blocks until the cursor is closed. Under
//   the engine's gate a writer and a scan never overlap anyway; the lock is
//   the backpressure that keeps a misbehaving caller (rows streamed past
//   their transaction's end) from reading a page mid-mutation.
// - The read lock is released when the scan is exhausted (EOF), not only on
//   Close, so a caller that drains a plan and then mutates the same table in
//   the same statement cannot self-deadlock.
// - While a cursor is positioned on a page, that page's frame stays pinned in
//   the buffer pool: the cursor reads the page in place instead of snapshotting
//   it, so the frame must not be evicted or reused mid-iteration.

func newMultiPageTable(t *testing.T) *Table {
	t.Helper()
	tbl := newSealedHeapTable(t, 2)
	rows := make([][]any, 0, 1200)
	for i := range 1200 {
		rows = append(rows, []any{int64(i)})
	}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if tbl.HeapPageCount() < 2 {
		t.Fatalf("expected a multi-page heap, got %d pages", tbl.HeapPageCount())
	}
	return tbl
}

func TestCursor_ScanBlocksWritersUntilClosed(t *testing.T) {
	tbl := newMultiPageTable(t)

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	// Position mid-scan: the first page is loaded and the scan is open.
	if _, err := iter.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, _, err := tbl.InsertRows([][]any{{int64(9999)}}, nil)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("insert proceeded while a scan was open mid-iteration (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}

	if err := iter.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("insert after close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("insert never proceeded after the cursor closed")
	}
}

func TestCursor_ScanReleasesReadLockOnEOF(t *testing.T) {
	tbl := newMultiPageTable(t)

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	for {
		if _, err := iter.Next(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Next: %v", err)
		}
	}

	// The scan is exhausted; a mutation must proceed without an explicit
	// Close, so a drain-then-mutate statement cannot self-deadlock.
	done := make(chan error, 1)
	go func() {
		_, _, _, err := tbl.InsertRows([][]any{{int64(9999)}}, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("insert after EOF: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("insert blocked after the scan reached EOF")
	}
	_ = iter.Close()
}

func TestCursor_HoldsPagePinWhileIterating(t *testing.T) {
	tbl := newMultiPageTable(t)

	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}

	pageID := row.RowID.PageID()
	n, err := tbl.Pool().PinCount(pageID)
	if err != nil {
		t.Fatalf("PinCount: %v", err)
	}
	if n < 1 {
		t.Fatalf("current page pin count = %d, want >= 1 while the cursor is positioned on it", n)
	}

	if err := iter.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	n, err = tbl.Pool().PinCount(pageID)
	if err != nil {
		t.Fatalf("PinCount after close: %v", err)
	}
	if n != 0 {
		t.Fatalf("pin count after close = %d, want 0", n)
	}
}
