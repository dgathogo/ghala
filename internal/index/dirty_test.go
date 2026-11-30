package index

import (
	"bytes"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract: DirtyPageIDs reports every page whose encoded image changed since
// the last ClearDirty. The commit path frames exactly this set, so a page that
// changed without being marked would leave the base-file tree stale after a
// crash. This test diffs the whole tree before and after a batch of mutations
// and asserts the dirty set covers every difference.
func TestIndexTree_DirtyPageIDsCoverEveryChangedPage(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)

	// Grow past a single leaf so splits exercise the interior levels.
	capacity := leafCapacity(t)
	for i := range capacity * 3 {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	before := snapshotTree(t, tree)
	tree.ClearDirty()

	// Inserts (possibly splitting), deletes, and re-inserts.
	for i := capacity * 3; i < capacity*5; i++ {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	for i := range capacity {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Delete(key); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}

	after := snapshotTree(t, tree)
	dirty := make(map[uint32]struct{})
	for _, id := range tree.DirtyPageIDs() {
		dirty[id] = struct{}{}
	}
	for id, img := range after {
		prev, existed := before[id]
		if existed && bytes.Equal(prev, img) {
			continue
		}
		if _, ok := dirty[id]; !ok {
			t.Errorf("page %d changed but is not marked dirty", id)
		}
	}
}

// Contract: CheckpointDirtyPageIDs reports every page whose encoded image
// changed since the last ClearCheckpointDirty, independently of the framing set
// that ClearDirty resets. The checkpoint writes exactly this set to the base
// file; because index pages live only in memory, a page that changed and was
// framed but then dropped from the checkpoint set would never reach the base
// file.
func TestIndexTree_CheckpointDirtyOutlivesClearDirty(t *testing.T) {
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)

	capacity := leafCapacity(t)
	for i := range capacity * 2 {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	before := snapshotTree(t, tree)
	tree.ClearDirty()
	tree.ClearCheckpointDirty()

	for i := capacity * 2; i < capacity*3; i++ {
		key := EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	// The commit path frames and clears the framing set; the checkpoint set must
	// survive so the checkpoint still writes the changed pages.
	tree.ClearDirty()

	after := snapshotTree(t, tree)
	checkpointDirty := make(map[uint32]struct{})
	for _, id := range tree.CheckpointDirtyPageIDs() {
		checkpointDirty[id] = struct{}{}
	}
	for id, img := range after {
		prev, existed := before[id]
		if existed && bytes.Equal(prev, img) {
			continue
		}
		if _, ok := checkpointDirty[id]; !ok {
			t.Errorf("page %d changed but is not checkpoint-dirty", id)
		}
	}
	if len(checkpointDirty) == 0 {
		t.Fatal("checkpoint dirty set is empty after mutations")
	}

	tree.ClearCheckpointDirty()
	if got := tree.CheckpointDirtyPageIDs(); len(got) != 0 {
		t.Fatalf("CheckpointDirtyPageIDs after clear = %v, want empty", got)
	}

	// ClearCheckpointDirtyIfGen preserves newly dirtied pages when gen advances.
	if err := tree.Insert(EncodeInt64KeyBytes(make([]byte, 8), int64(capacity*4)), page.RowID(999999)); err != nil {
		t.Fatalf("insert gen test: %v", err)
	}
	gen := tree.CheckpointDirtyGen()
	if err := tree.Insert(EncodeInt64KeyBytes(make([]byte, 8), int64(capacity*4+1)), page.RowID(999998)); err != nil {
		t.Fatalf("insert gen test 2: %v", err)
	}
	tree.ClearCheckpointDirtyIfGen(gen)
	if got := tree.CheckpointDirtyPageIDs(); len(got) == 0 {
		t.Fatal("ClearCheckpointDirtyIfGen cleared dirty set despite newer mutation")
	}
	tree.ClearCheckpointDirtyIfGen(tree.CheckpointDirtyGen())
	if got := tree.CheckpointDirtyPageIDs(); len(got) != 0 {
		t.Fatalf("CheckpointDirtyPageIDs after matching gen = %v, want empty", got)
	}
}

// TestIndexTree_NewTreeMarksHeadDirty verifies that a freshly created tree marks
// its empty head leaf page dirty for both WAL framing and checkpoint flushing so
// empty-table indexes still reach the base file before WAL truncation.
func TestIndexTree_NewTreeMarksHeadDirty(t *testing.T) {
	tree := NewTree(100, nil)

	if got := tree.DirtyPageIDs(); len(got) != 1 || got[0] != 100 {
		t.Fatalf("DirtyPageIDs after NewTree = %v, want [100]", got)
	}
	if got := tree.CheckpointDirtyPageIDs(); len(got) != 1 || got[0] != 100 {
		t.Fatalf("CheckpointDirtyPageIDs after NewTree = %v, want [100]", got)
	}

	tree.ClearDirty()
	if got := tree.DirtyPageIDs(); len(got) != 0 {
		t.Fatalf("DirtyPageIDs after ClearDirty = %v, want empty", got)
	}
	if got := tree.CheckpointDirtyPageIDs(); len(got) != 1 || got[0] != 100 {
		t.Fatalf("CheckpointDirtyPageIDs after ClearDirty = %v, want [100]", got)
	}

	tree.ClearCheckpointDirty()
	if got := tree.CheckpointDirtyPageIDs(); len(got) != 0 {
		t.Fatalf("CheckpointDirtyPageIDs after ClearCheckpointDirty = %v, want empty", got)
	}
}

// snapshotTree encodes every page of the tree, stamping the head leaf the same
// way the framing path does.
func snapshotTree(t *testing.T, tree *Tree) map[uint32][]byte {
	t.Helper()
	out := make(map[uint32][]byte)
	for _, id := range tree.PageIDs() {
		buf := make([]byte, page.PageSize)
		if !tree.PageImage(id, buf) {
			continue
		}
		out[id] = buf
	}
	return out
}
