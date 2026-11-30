package table

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the heap page chain:
//
// - A table's rows live in a chain of slotted pages: the root page followed
//   by overflow pages linked through each page's next-page pointer. Inserts
//   past a full page continue on a fresh overflow page instead of failing.
// - The chain is linked: page i's next pointer names page i+1's ID, and the
//   last page's next pointer is zero.
// - Overflow requires a page allocator; without one the insert fails with
//   ErrNoPageAllocator rather than silently dropping the row.
// - Appends report which pages they touched, so each modified page can be
//   framed under its own page ID.
// - Rebuilding the chain clears every page and refills it, reusing the
//   existing pages in place: page identity is stable across updates.

// heapChainCapacity inserts fixed-size payloads into a fresh single-page
// table until the page is full, returning how many fit.
func heapChainCapacity(t *testing.T, payload []byte) int {
	t.Helper()
	td := NewTable([]string{"id"})
	td.SetRootPageID(1)
	td.SetPool(newTestPool(t))
	for i := 0; ; i++ {
		if _, _, err := td.AppendPayloads([][]byte{payload}); err != nil {
			if errors.Is(err, ErrNoPageAllocator) {
				return i
			}
			t.Fatalf("unexpected append error at %d: %v", i, err)
		}
	}
}

func TestHeapChain_OverflowLinksPages(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)
	if capacity == 0 {
		t.Fatal("page holds no payloads of 64 bytes")
	}

	td := newHeapTable(t, 7)

	const extra = 3
	total := capacity + extra
	payloads := make([][]byte, total)
	for i := range payloads {
		payloads[i] = payload
	}
	if _, _, err := td.AppendPayloads(payloads); err != nil {
		t.Fatalf("append failed: %v", err)
	}

	if td.HeapPageCount() < 2 {
		t.Fatalf("chain has %d pages after %d payloads, want >= 2", td.HeapPageCount(), total)
	}
	slots := 0
	chain := td.HeapPageIDs()
	for i, id := range chain {
		img, err := td.PageImage(id)
		if err != nil {
			t.Fatalf("page image %d: %v", id, err)
		}
		sp, err := page.WrapSlottedPage(img)
		if err != nil {
			t.Fatalf("wrap page %d: %v", id, err)
		}
		slots += int(sp.SlotCount())
		if i < len(chain)-1 {
			if got, want := sp.NextPageID(), chain[i+1]; got != want {
				t.Fatalf("page %d links to %d, want %d", i, got, want)
			}
		} else if got := sp.NextPageID(); got != 0 {
			t.Fatalf("last page links to %d, want 0", got)
		}
	}
	if slots != total {
		t.Fatalf("chain holds %d slots, want %d", slots, total)
	}
	if got := chain[0]; got != page.ID(td.RootPageID()) {
		t.Fatalf("chain head ID %d, want root %d", got, td.RootPageID())
	}
}

func TestHeapChain_NoAllocatorFailsLoud(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)

	td := NewTable([]string{"id"})
	td.SetRootPageID(1)
	td.SetPool(newTestPool(t))
	payloads := make([][]byte, capacity+1)
	for i := range payloads {
		payloads[i] = payload
	}
	_, _, err := td.AppendPayloads(payloads)
	if !errors.Is(err, ErrNoPageAllocator) {
		t.Fatalf("expected ErrNoPageAllocator past capacity, got %v", err)
	}
}

func TestHeapChain_AppendReportsTouchedPages(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)

	td := newHeapTable(t, 3)
	root := page.ID(td.RootPageID())
	overflow := page.ID(td.RootPageID() + 1)

	// Fill the first page exactly, then append two more: the first spills to
	// a fresh overflow page, the second lands on that same overflow page.
	fill := make([][]byte, capacity)
	for i := range fill {
		fill[i] = payload
	}
	_, touched, err := td.AppendPayloads(fill)
	if err != nil {
		t.Fatalf("fill append failed: %v", err)
	}
	for _, id := range touched {
		if id != root {
			t.Fatalf("fill touched page %d, want only root %d", id, root)
		}
	}

	// The first payload past a full page rewires the full page's next pointer
	// and lands on a fresh overflow page: both images changed, so both are
	// reported. The second payload lands on the same overflow page.
	_, touched, err = td.AppendPayloads([][]byte{payload, payload})
	if err != nil {
		t.Fatalf("overflow append failed: %v", err)
	}
	if len(touched) != 2 || touched[0] != root || touched[1] != overflow {
		t.Fatalf("overflow touched %v, want [%d %d]", touched, root, overflow)
	}
}

func TestTable_CopyPageImage_StampsFreshChecksumAfterMutation(t *testing.T) {
	tbl := newHeapTable(t, 10)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1)}}, nil); err != nil {
		t.Fatalf("InsertRows 1: %v", err)
	}

	// Simulate a reloaded checkpointed page carrying a non-zero CRC32 in the frame.
	f, err := tbl.Pool().FetchPage(10)
	if err != nil {
		t.Fatalf("FetchPage: %v", err)
	}
	sp, err := page.WrapSlottedPageValue(f.Data())
	if err != nil {
		_ = tbl.Pool().UnpinPage(10, false)
		t.Fatalf("WrapSlottedPageValue: %v", err)
	}
	sp.StampChecksum()
	_ = tbl.Pool().UnpinPage(10, false)

	// Mutating the in-memory page leaves the stale non-zero CRC inside the pool frame.
	if _, _, _, err := tbl.InsertRows([][]any{{int64(2)}}, nil); err != nil {
		t.Fatalf("InsertRows 2: %v", err)
	}

	img := make([]byte, page.PageSize)
	if err := tbl.CopyPageImage(10, img); err != nil {
		t.Fatalf("CopyPageImage: %v", err)
	}
	copySP, err := page.WrapSlottedPageValue(img)
	if err != nil {
		t.Fatalf("WrapSlottedPageValue img: %v", err)
	}
	if err := copySP.VerifyChecksum(); err != nil {
		t.Fatalf("VerifyChecksum after CopyPageImage = %v, want nil", err)
	}
}
