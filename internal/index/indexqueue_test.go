package index

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func TestIndexChange_EncodeDecode(t *testing.T) {
	ic := Change{Op: IndexOpInsert, Key: []byte("user:42"), RowID: page.NewRowID(3, 7)}

	buf := make([]byte, ic.EncodedSize())
	if err := ic.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	var decoded Change
	if err := decoded.Decode(buf); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if decoded.Op != IndexOpInsert {
		t.Errorf("decoded op = %d, expected %d", decoded.Op, IndexOpInsert)
	}
	if string(decoded.Key) != "user:42" {
		t.Errorf("decoded key = %q, expected user:42", decoded.Key)
	}
	if decoded.RowID != page.NewRowID(3, 7) {
		t.Errorf("decoded rowID = %v, expected %v", decoded.RowID, page.NewRowID(3, 7))
	}
}

func TestIndexChange_EncodedSize(t *testing.T) {
	ic := Change{Op: IndexOpInsert, Key: []byte("abc"), RowID: page.NewRowID(1, 0)}
	// 1 (op) + 2 (keyLen) + 3 (key) + 8 (rowID) = 14
	if ic.EncodedSize() != 14 {
		t.Errorf("EncodedSize = %d, expected 14", ic.EncodedSize())
	}
}

func TestDeferredQueue_Enqueue(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)

	_ = q.EnqueueInsert([]byte("key1"), page.NewRowID(1, 0))
	_ = q.EnqueueDelete([]byte("key2"), page.NewRowID(2, 0))

	if q.SessionCount() != 2 {
		t.Errorf("session count = %d, expected 2", q.SessionCount())
	}
	if q.CommittedCount() != 0 {
		t.Errorf("committed count = %d, expected 0", q.CommittedCount())
	}

	// Verify session entry
	ic, ok := q.GetSession(0)
	if !ok {
		t.Error("session entry 0 not found")
	}
	if ic.Op != IndexOpInsert || string(ic.Key) != "key1" {
		t.Errorf("session entry 0 mismatch: op=%d key=%q", ic.Op, ic.Key)
	}
}

func TestDeferredQueue_CommitMovesToCommitted(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)

	_ = q.EnqueueInsert([]byte("key1"), page.NewRowID(1, 0))
	_ = q.EnqueueInsert([]byte("key2"), page.NewRowID(2, 0))

	if err := q.Commit(42); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	if q.SessionCount() != 0 {
		t.Errorf("session count after commit = %d, expected 0", q.SessionCount())
	}
	if q.CommittedCount() != 2 {
		t.Errorf("committed count after commit = %d, expected 2", q.CommittedCount())
	}
}

func TestDeferredQueue_CommitTxIDValidation(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)

	// 1. Commit with TxID 0 is rejected
	_ = q.EnqueueInsert([]byte("k1"), page.NewRowID(1, 0))
	if err := q.Commit(0); !errors.Is(err, ErrInvalidTxID) {
		t.Fatalf("expected ErrInvalidTxID for Commit(0), got %v", err)
	}
	if q.SessionCount() != 1 {
		t.Errorf("session count should remain 1 after rejected commit, got %d", q.SessionCount())
	}
	if q.CommittedCount() != 0 {
		t.Errorf("committed count should remain 0 after rejected commit, got %d", q.CommittedCount())
	}

	// 2. SetTxID to 10 and commit with mismatched TxID 20 -> rejected
	q.SetTxID(10)
	if err := q.Commit(20); !errors.Is(err, ErrTransactionMismatch) {
		t.Fatalf("expected ErrTransactionMismatch for Commit(20), got %v", err)
	}
	if q.SessionCount() != 1 {
		t.Errorf("session count should remain 1 after mismatched commit, got %d", q.SessionCount())
	}
	if q.CommittedCount() != 0 {
		t.Errorf("committed count should remain 0 after mismatched commit, got %d", q.CommittedCount())
	}

	// 3. Commit with matching TxID 10 -> succeeds
	if err := q.Commit(10); err != nil {
		t.Fatalf("Commit(10) with matching TxID failed: %v", err)
	}
	if q.SessionCount() != 0 {
		t.Errorf("session count after valid commit = %d, expected 0", q.SessionCount())
	}
	if q.CommittedCount() != 1 {
		t.Errorf("committed count after valid commit = %d, expected 1", q.CommittedCount())
	}
}

func TestDeferredQueue_RollbackDiscards(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)

	_ = q.EnqueueInsert([]byte("key1"), page.NewRowID(1, 0))
	_ = q.EnqueueDelete([]byte("key2"), page.NewRowID(2, 0))

	if err := q.Rollback(); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}

	if q.SessionCount() != 0 {
		t.Errorf("session count after rollback = %d, expected 0", q.SessionCount())
	}
	if q.CommittedCount() != 0 {
		t.Errorf("committed count after rollback = %d, expected 0", q.CommittedCount())
	}
}

func TestDeferredQueue_FlushClearsCommitted(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)

	_ = q.EnqueueInsert([]byte("key1"), page.NewRowID(1, 0))
	_ = q.Commit(1)

	if q.CommittedCount() != 1 {
		t.Errorf("committed count = %d, expected 1", q.CommittedCount())
	}

	if err := q.Flush(); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}

	if q.CommittedCount() != 0 {
		t.Errorf("committed count after flush = %d, expected 0", q.CommittedCount())
	}
	if q.PendingCount() != 0 {
		t.Errorf("pending count after flush = %d, expected 0", q.PendingCount())
	}
}

func TestDeferredQueue_WALLogging(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")
	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}

	q := NewDeferredIndexQueue(w)

	_ = q.EnqueueInsert([]byte("key1"), page.NewRowID(1, 0))
	_ = q.EnqueueInsert([]byte("key2"), page.NewRowID(2, 0))
	_ = q.Commit(7)

	// Each enqueue logs an Index Change frame (Type 5); the queue commit itself does not
	// write a WAL frame (the Commit Mark is written by the transaction layer).
	if w.LSN() != 2 {
		t.Errorf("LSN = %d, expected 2 (2 index frames)", w.LSN())
	}

	// Read the WAL back and verify the index change frames are present
	fileSize := w.Offset()
	_ = w.Close()

	f, err := os.OpenFile(walPath, os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatalf("open WAL failed: %v", err)
	}
	buf := make([]byte, int(fileSize))
	n, err := f.ReadAt(buf, 0)
	if err != nil {
		t.Fatalf("read WAL failed: %v", err)
	}
	_ = f.Close()
	buf = buf[:n]

	rec := wal.AnalyzeWAL(buf)
	if rec.FrameCount() != 2 {
		t.Errorf("recovery frame count = %d, expected 2", rec.FrameCount())
	}
	if q.CommittedCount() != 2 {
		t.Errorf("committed count = %d, expected 2", q.CommittedCount())
	}
}
