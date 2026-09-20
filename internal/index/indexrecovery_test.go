package index

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// buildIndexWAL builds a WAL buffer containing the given index changes for txID, optionally
// followed by a Commit Mark if commitTxID matches txID.
func buildIndexWAL(txID uint32, changes []Change, commit bool) []byte {
	total := 0
	for _, ic := range changes {
		total += wal.WALFrameHeaderSize + ic.EncodedSize()
	}
	if commit {
		total += wal.WALFrameHeaderSize
	}

	buf := make([]byte, total)
	offset := 0
	for _, ic := range changes {
		payload := make([]byte, ic.EncodedSize())
		_ = ic.Encode(payload)
		frame := wal.NewFrame(0, txID, wal.InvalidPageIDMarker, wal.FrameTypeIndexChange, len(payload))
		_ = frame.Encode(buf[offset:], payload)
		offset += frame.TotalSize()
	}
	if commit {
		commitFrame := wal.NewFrame(0, txID, wal.InvalidPageIDMarker, wal.FrameTypeCommitMark, 0)
		_ = commitFrame.Encode(buf[offset:], nil)
	}
	return buf
}

func TestIndexRecovery_ReplaysCommittedInserts(t *testing.T) {
	tree := page.NewBTreePage(page.PageTypeBTreeLeaf)

	changes := []Change{
		{Op: IndexOpInsert, Key: []byte("apple"), RowID: page.NewRowID(1, 0)},
		{Op: IndexOpInsert, Key: []byte("banana"), RowID: page.NewRowID(2, 0)},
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
	if !found || rowID != page.NewRowID(1, 0) {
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
	tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
	_, _ = tree.InsertLeaf([]byte("stale"), page.NewRowID(9, 0))

	changes := []Change{
		{Op: IndexOpDelete, Key: []byte("stale"), RowID: page.NewRowID(9, 0)},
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
	tree := page.NewBTreePage(page.PageTypeBTreeLeaf)

	// Index changes for txID 10, but NO commit mark -> not replayed
	changes := []Change{
		{Op: IndexOpInsert, Key: []byte("ghost"), RowID: page.NewRowID(1, 0)},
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
	tree := page.NewBTreePage(page.PageTypeBTreeLeaf)

	// Committed tx 10 inserts apple; uncommitted tx 20 inserts ghost
	committedChanges := []Change{
		{Op: IndexOpInsert, Key: []byte("apple"), RowID: page.NewRowID(1, 0)},
	}
	uncommittedChanges := []Change{
		{Op: IndexOpInsert, Key: []byte("ghost"), RowID: page.NewRowID(2, 0)},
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
	tree := page.NewBTreePage(page.PageTypeBTreeLeaf)

	result, err := ReplayIndexChanges(make([]byte, 0), tree)
	if err != nil {
		t.Fatalf("ReplayIndexChanges failed: %v", err)
	}
	if result.ReplayedCount() != 0 {
		t.Errorf("replayed count = %d, expected 0", result.ReplayedCount())
	}
}

func TestIndexRecovery_EndToEndWithWALWriterAndQueue(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "recovery.wal")
	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}

	q := NewDeferredIndexQueue(w)
	q.SetTxID(42)

	// Enqueue insert through the queue
	if err := q.EnqueueInsert([]byte("user:100"), page.NewRowID(10, 1)); err != nil {
		t.Fatalf("EnqueueInsert failed: %v", err)
	}

	// Commit queue and commit WAL with TxID 42
	if err := q.Commit(42); err != nil {
		t.Fatalf("queue Commit failed: %v", err)
	}
	if err := w.Commit(42); err != nil {
		t.Fatalf("wal Commit failed: %v", err)
	}

	walSize := w.Offset()
	_ = w.Close()

	// Read WAL back from disk
	f, err := os.Open(walPath)
	if err != nil {
		t.Fatalf("open WAL file failed: %v", err)
	}
	buf := make([]byte, walSize)
	_, err = f.Read(buf)
	_ = f.Close()
	if err != nil {
		t.Fatalf("read WAL file failed: %v", err)
	}

	// Replay into B+Tree
	tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
	res, err := ReplayIndexChanges(buf, tree)
	if err != nil {
		t.Fatalf("ReplayIndexChanges failed: %v", err)
	}
	if res.ReplayedCount() != 1 {
		t.Fatalf("replayed count = %d, expected 1", res.ReplayedCount())
	}

	rowID, found, err := tree.LookupLeaf([]byte("user:100"))
	if err != nil {
		t.Fatalf("LookupLeaf failed: %v", err)
	}
	if !found || rowID != page.NewRowID(10, 1) {
		t.Fatalf("expected rowID (10, 1) for user:100, got found=%v rowID=%v", found, rowID)
	}
}

func TestIndexRecovery_TornAndCorruptedFrames(t *testing.T) {
	// Tests resilience against torn, truncated, and corrupted WAL frames during index replay.
	// Validates that torn writes at EOF stop replay cleanly without crashing or panicking,
	// and corrupted payloads return errors.

	t.Run("TruncatedHeaderLessThen24Bytes", func(t *testing.T) {
		tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
		truncated := make([]byte, 10) // cap == len
		copy(truncated, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})

		res, err := ReplayIndexChanges(truncated, tree)
		if err != nil {
			t.Fatalf("expected nil error on truncated header, got: %v", err)
		}
		if res.ReplayedCount() != 0 {
			t.Fatalf("expected 0 replayed, got %d", res.ReplayedCount())
		}
	})

	t.Run("CorruptedFrameChecksumStopsReplay", func(t *testing.T) {
		tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
		changes := []Change{
			{Op: IndexOpInsert, Key: []byte("item1"), RowID: page.NewRowID(1, 0)},
		}
		validBuf := buildIndexWAL(10, changes, true)
		corrupted := make([]byte, len(validBuf)) // cap == len
		copy(corrupted, validBuf)
		// Corrupt a byte in the header to break CRC
		corrupted[2] ^= 0xFF

		res, err := ReplayIndexChanges(corrupted, tree)
		if err != nil {
			t.Fatalf("expected clean stop on corrupted frame at EOF, got: %v", err)
		}
		if res.ReplayedCount() != 0 {
			t.Fatalf("expected 0 replayed, got %d", res.ReplayedCount())
		}
	})

	t.Run("TruncatedTrailingFrameAfterCommitted", func(t *testing.T) {
		tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
		changes := []Change{
			{Op: IndexOpInsert, Key: []byte("item1"), RowID: page.NewRowID(1, 0)},
		}
		validBuf := buildIndexWAL(10, changes, true)

		// Append a partial 8-byte torn write (cap == len)
		buf := make([]byte, len(validBuf)+8)
		copy(buf[:len(validBuf)], validBuf)
		copy(buf[len(validBuf):], []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x01, 0x02, 0x03, 0x04})

		res, err := ReplayIndexChanges(buf, tree)
		if err != nil {
			t.Fatalf("expected clean stop on trailing torn frame, got: %v", err)
		}
		if res.ReplayedCount() != 1 {
			t.Fatalf("expected 1 replayed from valid prefix, got %d", res.ReplayedCount())
		}
		_, found, err := tree.LookupLeaf([]byte("item1"))
		if err != nil || !found {
			t.Fatalf("item1 should have been replayed before torn frame, found=%v err=%v", found, err)
		}
	})

	t.Run("TruncatedPayloadUnderflow", func(t *testing.T) {
		tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
		changes := []Change{
			{Op: IndexOpInsert, Key: []byte("item1"), RowID: page.NewRowID(1, 0)},
		}
		validBuf := buildIndexWAL(10, changes, true)

		// Truncate the buffer so the header indicates a payload length larger than remaining buf
		truncatedLen := wal.WALFrameHeaderSize + 2
		truncated := make([]byte, truncatedLen) // cap == len
		copy(truncated, validBuf[:truncatedLen])

		res, err := ReplayIndexChanges(truncated, tree)
		if err != nil {
			t.Fatalf("expected clean stop on truncated frame payload, got: %v", err)
		}
		if res.ReplayedCount() != 0 {
			t.Fatalf("expected 0 replayed, got %d", res.ReplayedCount())
		}
	})
}
