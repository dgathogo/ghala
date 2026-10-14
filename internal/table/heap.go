package table

import (
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrNoPageAllocator indicates a heap insert needed an overflow page but the
// table has no page allocator configured.
var ErrNoPageAllocator = errors.New("zenithdb: no page allocator configured for heap overflow")

// HeapLast returns the last page of the heap chain, creating the root page
// when the chain is empty. It is exposed so benchmarks and tests can reset the
// chain to a steady state; production code appends through AppendPayloads.
func (t *Table) HeapLast() *page.SlottedPage {
	if len(t.Heaps) == 0 {
		heap := page.NewSlottedPage(page.PageTypeHeap)
		t.Heaps = []*page.SlottedPage{heap}
		t.HeapIDs = []uint32{t.RootPageID}
	}
	return t.Heaps[len(t.Heaps)-1]
}

// AppendPayloads appends serialized payloads to the heap chain, overflow-
// allocating a new page through the chain's allocator when the last page is
// full. Returns the positions of touched pages (indices into Heaps) so the
// caller can frame each with its own page ID. A page whose next-page pointer
// was rewired to reach a fresh overflow page counts as touched: its image
// changed even though no payload landed on it, and a missing frame would
// make replay restore a chain truncated before the overflow.
func (t *Table) AppendPayloads(payloads [][]byte) ([]uint16, error) {
	touched := make([]uint16, 0, len(payloads))
	framed := make(map[uint16]bool, len(payloads))
	mark := func(pos uint16) {
		if !framed[pos] {
			framed[pos] = true
			touched = append(touched, pos)
		}
	}
	for _, payload := range payloads {
		sp := t.HeapLast()
		pos := uint16(len(t.Heaps) - 1)
		if _, err := sp.Insert(payload); err != nil {
			if !errors.Is(err, page.ErrPageFull) {
				return touched, err
			}
			if t.heapAlloc == nil {
				return touched, ErrNoPageAllocator
			}
			newID, aerr := t.heapAlloc()
			if aerr != nil {
				return touched, fmt.Errorf("allocate heap page: %w", aerr)
			}
			overflow := page.NewSlottedPage(page.PageTypeHeap)
			overflow.SetNextPageID(0)
			sp.SetNextPageID(page.ID(newID))
			mark(pos)
			t.Heaps = append(t.Heaps, overflow)
			t.HeapIDs = append(t.HeapIDs, newID)
			pos = uint16(len(t.Heaps) - 1)
			if _, err := t.Heaps[pos].Insert(payload); err != nil {
				return touched, err
			}
		}
		mark(pos)
	}
	return touched, nil
}

// ReplaceAll clears the heap chain and refills it from the given payloads.
// Used by update and delete rebuilds, which rewrite row positions wholesale;
// callers frame every page of the chain afterwards, so no touched positions
// are returned.
func (t *Table) ReplaceAll(payloads [][]byte) error {
	for i := range t.Heaps {
		if err := t.Heaps[i].Clear(); err != nil {
			return err
		}
	}
	_, err := t.AppendPayloads(payloads)
	return err
}

// SetHeapAllocator injects the overflow-page allocator for file-backed tables.
func (t *Table) SetHeapAllocator(alloc func() (uint32, error)) {
	t.heapAlloc = alloc
}
