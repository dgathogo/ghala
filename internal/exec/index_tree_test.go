package exec

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

// Contract tests for the multi-page index tree:
//
// - A leaf page holds a limited number of entries; inserts beyond capacity
//   split into a new chained page instead of failing. The tree's entry count
//   and key set survive any number of splits.
// - Lookups collect every entry matching a key, including duplicates that
//   span page boundaries.
// - Deletes remove entries on any page.
// - Flush writes every page in the chain; loading from the head page
//   reconstructs an equivalent tree.

// leafCapacity measures how many int-key entries fit in one raw leaf page.
func leafCapacity(t *testing.T) int {
	t.Helper()
	bp := page.NewBTreePage(page.PageTypeBTreeLeaf)
	key := page.EncodeInt64KeyBytes(make([]byte, 8), 0)
	for i := 0; ; i++ {
		page.EncodeInt64KeyBytes(key, int64(i))
		if _, err := bp.InsertLeaf(key, page.RowID(i+1)); err != nil {
			if errors.Is(err, page.ErrPageFull) {
				return i
			}
			t.Fatalf("unexpected insert error: %v", err)
		}
	}
}

func newTestIndexTree(t *testing.T, nextID *uint32) *IndexTree {
	t.Helper()
	alloc := func() (uint32, error) {
		id := *nextID
		*nextID++
		return id, nil
	}
	head, _ := alloc()
	return NewIndexTree(head, alloc)
}

func TestIndexTree_SplitsBeyondPageCapacity(t *testing.T) {
	capacity := leafCapacity(t)
	total := capacity + 50 // force at least one split
	var nextID uint32 = 100
	tree := newTestIndexTree(t, &nextID)

	for i := range total {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	if got := tree.Count(); got != total {
		t.Fatalf("tree holds %d entries, want %d", got, total)
	}
	if pages := len(tree.PageIDs()); pages < 2 {
		t.Fatalf("expected multi-page chain, got %d page(s)", pages)
	}

	// Every key is still findable after the splits.
	for i := range total {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		ids, err := tree.LookupAll(key)
		if err != nil {
			t.Fatalf("lookup %d failed: %v", i, err)
		}
		if len(ids) != 1 || ids[0] != page.RowID(i+1) {
			t.Fatalf("lookup %d returned %v", i, ids)
		}
	}

	// Chain entries remain globally sorted by key.
	var prev []byte
	for _, pid := range tree.PageIDs() {
		bp := tree.Page(pid)
		for i := range bp.Count() {
			k, _, err := bp.GetLeaf(i)
			if err != nil {
				t.Fatalf("GetLeaf failed: %v", err)
			}
			if prev != nil && string(k) < string(prev) {
				t.Fatalf("chain not sorted at page %d entry %d", pid, i)
			}
			prev = append([]byte(nil), k...)
		}
	}
}

func TestIndexTree_LookupDuplicatesAcrossPages(t *testing.T) {
	capacity := leafCapacity(t)
	total := capacity + 60
	var nextID uint32 = 200
	tree := newTestIndexTree(t, &nextID)

	// Every entry shares one key: duplicates necessarily span page boundaries.
	key := []byte("dup")
	for i := range total {
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	ids, err := tree.LookupAll(key)
	if err != nil {
		t.Fatalf("lookup failed: %v", err)
	}
	if len(ids) != total {
		t.Fatalf("lookup returned %d entries, want %d (duplicates must span pages)", len(ids), total)
	}
}

func TestIndexTree_DeleteAcrossPages(t *testing.T) {
	capacity := leafCapacity(t)
	total := capacity + 50
	var nextID uint32 = 300
	tree := newTestIndexTree(t, &nextID)

	for i := range total {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	// Delete from the first page, a middle page, and the last page.
	for _, i := range []int{0, capacity / 2, total - 1} {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Delete(key); err != nil {
			t.Fatalf("delete %d failed: %v", i, err)
		}
	}

	if got := tree.Count(); got != total-3 {
		t.Fatalf("tree holds %d entries after 3 deletes, want %d", got, total-3)
	}
	for _, i := range []int{0, capacity / 2, total - 1} {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		ids, err := tree.LookupAll(key)
		if err != nil {
			t.Fatalf("lookup %d failed: %v", i, err)
		}
		if len(ids) != 0 {
			t.Fatalf("deleted key %d still findable", i)
		}
	}
}

func TestIndexTree_FlushLoadRoundTrip(t *testing.T) {
	capacity := leafCapacity(t)
	total := capacity + 40
	var nextID uint32 = 400
	tree := newTestIndexTree(t, &nextID)

	for i := range total {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	fio := iotest.NewFaultIO()
	if err := tree.Flush(func(pageID uint32, buf []byte) error {
		return fio.WritePage(page.ID(pageID), buf)
	}); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	read := func(pageID uint32, buf []byte) error {
		return fio.ReadPage(page.ID(pageID), buf)
	}
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}
	loaded, err := LoadIndexTree(tree.HeadID(), read, alloc)
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}

	if got := loaded.Count(); got != total {
		t.Fatalf("loaded tree holds %d entries, want %d", got, total)
	}
	for i := range total {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		ids, err := loaded.LookupAll(key)
		if err != nil {
			t.Fatalf("loaded lookup %d failed: %v", i, err)
		}
		if len(ids) != 1 || ids[0] != page.RowID(i+1) {
			t.Fatalf("loaded lookup %d returned %v", i, ids)
		}
	}
}

func TestIndexTree_EmptyTree(t *testing.T) {
	var nextID uint32 = 500
	tree := newTestIndexTree(t, &nextID)

	if got := tree.Count(); got != 0 {
		t.Fatalf("empty tree holds %d entries", got)
	}
	key := []byte("k")
	ids, err := tree.LookupAll(key)
	if err != nil || len(ids) != 0 {
		t.Fatalf("lookup on empty tree returned %v err %v", ids, err)
	}
	if err := tree.Insert(key, page.RowID(1)); err != nil {
		t.Fatalf("insert into empty tree failed: %v", err)
	}
	if got := tree.Count(); got != 1 {
		t.Fatalf("tree holds %d entries after first insert", got)
	}
}

// Allocator failure at split time must surface, not silently drop entries.
func TestIndexTree_SplitAllocatorFailure(t *testing.T) {
	capacity := leafCapacity(t)
	var nextID uint32 = 600
	allocBudget := 1 // head page only; splits must fail
	alloc := func() (uint32, error) {
		if allocBudget <= 0 {
			return 0, errors.New("allocator exhausted")
		}
		allocBudget--
		id := nextID
		nextID++
		return id, nil
	}
	head, _ := alloc()
	tree := NewIndexTree(head, alloc)

	var insertErr error
	for i := range capacity + 10 {
		key := page.EncodeInt64KeyBytes(make([]byte, 8), int64(i))
		if err := tree.Insert(key, page.RowID(i+1)); err != nil {
			insertErr = err
			break
		}
	}
	if insertErr == nil {
		t.Fatal("expected allocator exhaustion to fail the insert at split time")
	}
}
