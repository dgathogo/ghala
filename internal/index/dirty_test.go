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
