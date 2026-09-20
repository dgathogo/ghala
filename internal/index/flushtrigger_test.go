package index

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func newFlushSetup(t *testing.T) (*wal.Writer, *DeferredIndexQueue, *page.BTreePage, *FlushTrigger) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	q := NewDeferredIndexQueue(w)
	tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
	ft := NewFlushTrigger(q, tree)
	return w, q, tree, ft
}

func TestFlushTrigger_FlushAppliesInserts(t *testing.T) {
	wal, q, tree, ft := newFlushSetup(t)
	defer wal.Close()

	// Two committed inserts
	_ = q.EnqueueInsert([]byte("apple"), page.NewRowID(1, 0))
	_ = q.EnqueueInsert([]byte("banana"), page.NewRowID(2, 0))
	_ = q.Commit(1)

	if err := ft.FlushIndexes(); err != nil {
		t.Fatalf("FlushIndexes failed: %v", err)
	}

	// Queue cleared
	if q.CommittedCount() != 0 {
		t.Errorf("committed count after flush = %d, expected 0", q.CommittedCount())
	}

	// Entries now in the B+Tree
	rowID, found, err := tree.LookupLeaf([]byte("apple"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !found || rowID != page.NewRowID(1, 0) {
		t.Errorf("apple not flushed to tree: found=%v rowID=%v", found, rowID)
	}

	_, found, err = tree.LookupLeaf([]byte("banana"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !found {
		t.Error("banana not flushed to tree")
	}
}

func TestFlushTrigger_FlushAppliesDeletes(t *testing.T) {
	wal, q, tree, ft := newFlushSetup(t)
	defer wal.Close()

	// Seed the B+Tree with an entry
	_, _ = tree.InsertLeaf([]byte("stale"), page.NewRowID(9, 0))

	// Committed delete
	_ = q.EnqueueDelete([]byte("stale"), page.NewRowID(9, 0))
	_ = q.Commit(1)

	if err := ft.FlushIndexes(); err != nil {
		t.Fatalf("FlushIndexes failed: %v", err)
	}

	// Entry removed from the B+Tree
	_, found, err := tree.LookupLeaf([]byte("stale"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if found {
		t.Error("stale entry should have been deleted from tree")
	}
}

func TestFlushTrigger_FlushCount(t *testing.T) {
	wal, q, _, ft := newFlushSetup(t)
	defer wal.Close()

	if ft.FlushCount() != 0 {
		t.Errorf("initial flush count = %d, expected 0", ft.FlushCount())
	}

	_ = q.EnqueueInsert([]byte("k1"), page.NewRowID(1, 0))
	_ = q.Commit(1)
	_ = ft.FlushIndexes()

	if ft.FlushCount() != 1 {
		t.Errorf("flush count = %d, expected 1", ft.FlushCount())
	}

	_ = q.EnqueueInsert([]byte("k2"), page.NewRowID(2, 0))
	_ = q.Commit(1)
	_ = ft.FlushIndexes()

	if ft.FlushCount() != 2 {
		t.Errorf("flush count = %d, expected 2", ft.FlushCount())
	}
}

func TestFlushTrigger_FlushOnTransactionClose(t *testing.T) {
	wal, q, tree, ft := newFlushSetup(t)
	defer wal.Close()

	// Transaction writes then closes -> triggers flush
	_ = q.EnqueueInsert([]byte("tx-key"), page.NewRowID(5, 0))
	_ = q.Commit(1)

	if err := ft.FlushOnTransactionClose(); err != nil {
		t.Fatalf("FlushOnTransactionClose failed: %v", err)
	}

	_, found, err := tree.LookupLeaf([]byte("tx-key"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !found {
		t.Error("transaction-close flush should apply changes to tree")
	}
	if q.CommittedCount() != 0 {
		t.Errorf("committed count after flush = %d, expected 0", q.CommittedCount())
	}
}

func TestFlushTrigger_EmptyFlush(t *testing.T) {
	wal, q, _, ft := newFlushSetup(t)
	defer wal.Close()

	// Flush with no committed changes is a no-op
	if err := ft.FlushIndexes(); err != nil {
		t.Fatalf("FlushIndexes failed: %v", err)
	}
	if ft.FlushCount() != 1 {
		t.Errorf("flush count = %d, expected 1", ft.FlushCount())
	}
	if q.CommittedCount() != 0 {
		t.Errorf("committed count = %d, expected 0", q.CommittedCount())
	}
}
