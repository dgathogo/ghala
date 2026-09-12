package page

import (
	"path/filepath"
	"testing"
)

func newTestQueue(t *testing.T) (*WALWriter, *DeferredIndexQueue) {
	dir := t.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	return wal, NewDeferredIndexQueue(wal)
}

func TestReadYourWrites_InsertVisibleInSession(t *testing.T) {
	wal, q := newTestQueue(t)
	defer wal.Close()

	// Key not in B+Tree, but inserted in the session queue -> must be visible
	_ = q.EnqueueInsert([]byte("new-key"), NewRowID(5, 0))

	rowID, found := q.Lookup([]byte("new-key"), 0, false)
	if !found {
		t.Error("session insert should be visible (read-your-writes)")
	}
	if rowID != NewRowID(5, 0) {
		t.Errorf("rowID = %v, expected %v", rowID, NewRowID(5, 0))
	}
}

func TestReadYourWrites_DeleteHidesTreeEntry(t *testing.T) {
	wal, q := newTestQueue(t)
	defer wal.Close()

	// Key exists in B+Tree, but deleted in the session queue -> must be hidden
	_ = q.EnqueueDelete([]byte("existing-key"), NewRowID(3, 1))

	_, found := q.Lookup([]byte("existing-key"), NewRowID(3, 1), true)
	if found {
		t.Error("session delete should hide the tree entry")
	}
}

func TestReadYourWrites_CommittedQueueVisible(t *testing.T) {
	wal, q := newTestQueue(t)
	defer wal.Close()

	// Insert then commit -> moves to committed queue, still visible
	_ = q.EnqueueInsert([]byte("committed-key"), NewRowID(9, 0))
	_ = q.Commit(1)

	rowID, found := q.Lookup([]byte("committed-key"), 0, false)
	if !found {
		t.Error("committed insert should be visible")
	}
	if rowID != NewRowID(9, 0) {
		t.Errorf("rowID = %v, expected %v", rowID, NewRowID(9, 0))
	}
}

func TestReadYourWrites_NoPendingUsesTree(t *testing.T) {
	wal, q := newTestQueue(t)
	defer wal.Close()

	// No pending ops -> uses B+Tree state
	rowID, found := q.Lookup([]byte("tree-key"), NewRowID(2, 3), true)
	if !found || rowID != NewRowID(2, 3) {
		t.Errorf("should use tree state: found=%v rowID=%v", found, rowID)
	}

	_, found = q.Lookup([]byte("missing"), 0, false)
	if found {
		t.Error("missing key should not be found")
	}
}

func TestReadYourWrites_SessionOverridesCommitted(t *testing.T) {
	wal, q := newTestQueue(t)
	defer wal.Close()

	// Committed insert of key -> rowID A
	_ = q.EnqueueInsert([]byte("dup-key"), NewRowID(1, 0))
	_ = q.Commit(1)

	// Session insert of same key -> rowID B (most recent wins)
	_ = q.EnqueueInsert([]byte("dup-key"), NewRowID(2, 0))

	rowID, found := q.Lookup([]byte("dup-key"), 0, false)
	if !found {
		t.Error("key should be found")
	}
	if rowID != NewRowID(2, 0) {
		t.Errorf("session op should override committed: rowID = %v, expected %v", rowID, NewRowID(2, 0))
	}
}

func TestReadYourWrites_DeleteOverridesCommittedInsert(t *testing.T) {
	wal, q := newTestQueue(t)
	defer wal.Close()

	// Committed insert of key
	_ = q.EnqueueInsert([]byte("key"), NewRowID(1, 0))
	_ = q.Commit(1)

	// Session delete of same key -> hidden
	_ = q.EnqueueDelete([]byte("key"), NewRowID(1, 0))

	_, found := q.Lookup([]byte("key"), 0, false)
	if found {
		t.Error("session delete should override committed insert")
	}
}

func TestReadYourWrites_FlushFallsBackToTree(t *testing.T) {
	wal, q := newTestQueue(t)
	defer wal.Close()

	// Committed insert, then flush (simulating apply to B+Tree)
	_ = q.EnqueueInsert([]byte("key"), NewRowID(1, 0))
	_ = q.Commit(1)
	_ = q.Flush()

	// After flush, the committed queue is empty; lookup falls back to tree state
	_, found := q.Lookup([]byte("key"), 0, false)
	if found {
		t.Error("after flush, lookup should fall back to tree state (not found)")
	}
}
