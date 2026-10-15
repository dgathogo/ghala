package table

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// newTestPool returns a buffer pool over a RAM-backed page store.
func newTestPool(t *testing.T) *buffer.Pool {
	t.Helper()
	p, err := buffer.NewPool(storage.NewMemIO(), 64)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	return p
}

// newHeapTable returns a pool-backed table rooted at rootID with an overflow
// allocator that hands out increasing page IDs starting at rootID+1.
func newHeapTable(t *testing.T, rootID uint32) *Table {
	t.Helper()
	tbl := NewTable([]string{"id"})
	tbl.SetRootPageID(rootID)
	tbl.SetPool(newTestPool(t))
	next := rootID + 1
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	return tbl
}

// pageSlotCount reads a heap page's live slot count from the pool.
func pageSlotCount(t *testing.T, tbl *Table, id page.ID) int {
	t.Helper()
	img, err := tbl.PageImage(id)
	if err != nil {
		t.Fatalf("page image %d: %v", id, err)
	}
	sp, err := page.WrapSlottedPage(img)
	if err != nil {
		t.Fatalf("wrap page %d: %v", id, err)
	}
	return int(sp.SlotCount())
}
