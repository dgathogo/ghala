package page

import (
	"testing"
)

// buildIndexWAL builds a WAL buffer containing the given index changes for txID, optionally
// followed by a Commit Mark if commitTxID matches txID.
func buildIndexWAL(txID uint32, changes []IndexChange, commit bool) []byte {
	total := 0
	for _, ic := range changes {
		total += WALFrameHeaderSize + ic.EncodedSize()
	}
	if commit {
		total += WALFrameHeaderSize
	}

	buf := make([]byte, total)
	offset := 0
	for _, ic := range changes {
		payload := make([]byte, ic.EncodedSize())
		_ = ic.Encode(payload)
		frame := NewWALFrame(0, txID, InvalidPageIDMarker, FrameTypeIndexChange, len(payload))
		_ = frame.Encode(buf[offset:], payload)
		offset += frame.TotalSize()
	}
	if commit {
		commitFrame := NewWALFrame(0, txID, InvalidPageIDMarker, FrameTypeCommitMark, 0)
		_ = commitFrame.Encode(buf[offset:], nil)
	}
	return buf
}

func TestIndexRecovery_ReplaysCommittedInserts(t *testing.T) {
	tree := NewBTreePage(PageTypeBTreeLeaf)

	changes := []IndexChange{
		{Op: IndexOpInsert, Key: []byte("apple"), RowID: NewRowID(1, 0)},
		{Op: IndexOpInsert, Key: []byte("banana"), RowID: NewRowID(2, 0)},
	}
	buf := buildIndexWAL(10, changes, true)

	result, err := ReplayIndexChanges(buf, tree)
	if err != nil {
		t.Fatalf("ReplayIndexChanges failed: %v", err)
	}
	if result.ReplayedCount() != 2 {
		t.Errorf("replayed count = %d, expected 2", result.ReplayedCount())
	}

	rowID, found, err := tree.LookupLeaf([]byte("apple"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !found || rowID != NewRowID(1, 0) {
		t.Errorf("apple not replayed: found=%v rowID=%v", found, rowID)
	}

	_, found, err = tree.LookupLeaf([]byte("banana"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !found {
		t.Error("banana not replayed")
	}
}

func TestIndexRecovery_ReplaysCommittedDeletes(t *testing.T) {
	tree := NewBTreePage(PageTypeBTreeLeaf)
	_, _ = tree.InsertLeaf([]byte("stale"), NewRowID(9, 0))

	changes := []IndexChange{
		{Op: IndexOpDelete, Key: []byte("stale"), RowID: NewRowID(9, 0)},
	}
	buf := buildIndexWAL(10, changes, true)

	result, err := ReplayIndexChanges(buf, tree)
	if err != nil {
		t.Fatalf("ReplayIndexChanges failed: %v", err)
	}
	if result.ReplayedCount() != 1 {
		t.Errorf("replayed count = %d, expected 1", result.ReplayedCount())
	}

	_, found, err := tree.LookupLeaf([]byte("stale"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if found {
		t.Error("stale entry should have been deleted during recovery")
	}
}

func TestIndexRecovery_SkipsUncommitted(t *testing.T) {
	tree := NewBTreePage(PageTypeBTreeLeaf)

	// Index changes for txID 10, but NO commit mark -> not replayed
	changes := []IndexChange{
		{Op: IndexOpInsert, Key: []byte("ghost"), RowID: NewRowID(1, 0)},
	}
	buf := buildIndexWAL(10, changes, false)

	result, err := ReplayIndexChanges(buf, tree)
	if err != nil {
		t.Fatalf("ReplayIndexChanges failed: %v", err)
	}
	if result.ReplayedCount() != 0 {
		t.Errorf("replayed count = %d, expected 0", result.ReplayedCount())
	}

	_, found, err := tree.LookupLeaf([]byte("ghost"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if found {
		t.Error("uncommitted change should not be replayed")
	}
}

func TestIndexRecovery_MixedCommittedAndUncommitted(t *testing.T) {
	tree := NewBTreePage(PageTypeBTreeLeaf)

	// Committed tx 10 inserts apple; uncommitted tx 20 inserts ghost
	committedChanges := []IndexChange{
		{Op: IndexOpInsert, Key: []byte("apple"), RowID: NewRowID(1, 0)},
	}
	uncommittedChanges := []IndexChange{
		{Op: IndexOpInsert, Key: []byte("ghost"), RowID: NewRowID(2, 0)},
	}

	// Build a combined WAL: tx10 committed, tx20 not
	committedBuf := buildIndexWAL(10, committedChanges, true)
	uncommittedBuf := buildIndexWAL(20, uncommittedChanges, false)
	buf := make([]byte, len(committedBuf)+len(uncommittedBuf))
	copy(buf[:len(committedBuf)], committedBuf)
	copy(buf[len(committedBuf):], uncommittedBuf)

	result, err := ReplayIndexChanges(buf, tree)
	if err != nil {
		t.Fatalf("ReplayIndexChanges failed: %v", err)
	}
	if result.ReplayedCount() != 1 {
		t.Errorf("replayed count = %d, expected 1", result.ReplayedCount())
	}

	_, found, _ := tree.LookupLeaf([]byte("apple"))
	if !found {
		t.Error("committed apple should be replayed")
	}
	_, found, _ = tree.LookupLeaf([]byte("ghost"))
	if found {
		t.Error("uncommitted ghost should not be replayed")
	}
}

func TestIndexRecovery_EmptyWAL(t *testing.T) {
	tree := NewBTreePage(PageTypeBTreeLeaf)

	result, err := ReplayIndexChanges(make([]byte, 0), tree)
	if err != nil {
		t.Fatalf("ReplayIndexChanges failed: %v", err)
	}
	if result.ReplayedCount() != 0 {
		t.Errorf("replayed count = %d, expected 0", result.ReplayedCount())
	}
}
