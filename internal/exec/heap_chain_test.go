package exec

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/telemetry"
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
// - Appends report which chain positions they touched, so each modified page
//   can be framed under its own page ID.
// - Rebuilding the chain clears every page and refills it, reusing the
//   existing pages in place: page identity is stable across updates.

// heapChainCapacity inserts fixed-size payloads into a fresh single-page
// table until the page is full, returning how many fit.
func heapChainCapacity(t *testing.T, payload []byte) int {
	t.Helper()
	td := NewTableData([]string{"id"})
	for i := 0; ; i++ {
		if _, err := td.heapAppendPayloads([][]byte{payload}); err != nil {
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

	td := NewTableData([]string{"id"})
	td.RootPageID = 7
	nextID := uint32(100)
	td.SetHeapAllocator(func() (uint32, error) {
		nextID++
		return nextID - 1, nil
	})

	const extra = 3
	total := capacity + extra
	payloads := make([][]byte, total)
	for i := range payloads {
		payloads[i] = payload
	}
	if _, err := td.heapAppendPayloads(payloads); err != nil {
		t.Fatalf("append failed: %v", err)
	}

	if len(td.Heaps) < 2 {
		t.Fatalf("chain has %d pages after %d payloads, want >= 2", len(td.Heaps), total)
	}
	slots := 0
	for i, hp := range td.Heaps {
		slots += int(hp.SlotCount())
		if i < len(td.HeapIDs)-1 {
			if got, want := hp.NextPageID(), page.ID(td.HeapIDs[i+1]); got != want {
				t.Fatalf("page %d links to %d, want %d", i, got, want)
			}
		} else if got := hp.NextPageID(); got != 0 {
			t.Fatalf("last page links to %d, want 0", got)
		}
	}
	if slots != total {
		t.Fatalf("chain holds %d slots, want %d", slots, total)
	}
	if got := td.HeapIDs[0]; got != td.RootPageID {
		t.Fatalf("chain head ID %d, want root %d", got, td.RootPageID)
	}
}

func TestHeapChain_NoAllocatorFailsLoud(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)

	td := NewTableData([]string{"id"})
	payloads := make([][]byte, capacity+1)
	for i := range payloads {
		payloads[i] = payload
	}
	_, err := td.heapAppendPayloads(payloads)
	if !errors.Is(err, ErrNoPageAllocator) {
		t.Fatalf("expected ErrNoPageAllocator past capacity, got %v", err)
	}
}

func TestHeapChain_AppendReportsTouchedPositions(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)

	td := NewTableData([]string{"id"})
	td.RootPageID = 3
	nextID := uint32(50)
	td.SetHeapAllocator(func() (uint32, error) {
		nextID++
		return nextID - 1, nil
	})

	// Fill the first page exactly, then append two more: the first spills to
	// a fresh overflow page, the second lands on that same overflow page.
	fill := make([][]byte, capacity)
	for i := range fill {
		fill[i] = payload
	}
	touched, err := td.heapAppendPayloads(fill)
	if err != nil {
		t.Fatalf("fill append failed: %v", err)
	}
	for _, pos := range touched {
		if pos != 0 {
			t.Fatalf("fill touched position %d, want only 0", pos)
		}
	}

	// The first payload past a full page rewires the full page's next pointer
	// and lands on a fresh overflow page: both images changed, so both are
	// reported. The second payload lands on the same overflow page.
	touched, err = td.heapAppendPayloads([][]byte{payload, payload})
	if err != nil {
		t.Fatalf("overflow append failed: %v", err)
	}
	if len(touched) != 2 || touched[0] != 0 || touched[1] != 1 {
		t.Fatalf("overflow touched %v, want [0 1]", touched)
	}
}

func TestHeapChain_ReplaceAllReusesPages(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)

	td := NewTableData([]string{"id"})
	td.RootPageID = 9
	nextID := uint32(60)
	td.SetHeapAllocator(func() (uint32, error) {
		nextID++
		return nextID - 1, nil
	})

	full := make([][]byte, capacity+2)
	for i := range full {
		full[i] = payload
	}
	if _, err := td.heapAppendPayloads(full); err != nil {
		t.Fatalf("initial append failed: %v", err)
	}
	pagesBefore := len(td.Heaps)
	if pagesBefore < 2 {
		t.Fatalf("chain has %d pages, want >= 2", pagesBefore)
	}

	// A rebuild that needs far less space clears and refills the existing
	// pages; the chain keeps its length and page IDs.
	small := make([][]byte, 2)
	for i := range small {
		small[i] = payload
	}
	if err := td.heapReplaceAll(small); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	if len(td.Heaps) != pagesBefore {
		t.Fatalf("chain length changed from %d to %d, want stable", pagesBefore, len(td.Heaps))
	}
	slots := 0
	for _, hp := range td.Heaps {
		slots += int(hp.SlotCount())
	}
	if slots != 2 {
		t.Fatalf("chain holds %d slots after replace, want 2", slots)
	}
}

func TestRebuildPage_CountsSerializationFailure(t *testing.T) {
	td := NewTableDataWithMeta(
		[]string{"id"},
		[]ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
	)
	td.Rows = [][]any{{int64(1)}, {"not-an-int"}}

	before := telemetry.Default.Snapshot().ErrorsTotal
	td.RebuildPage()
	if snap := telemetry.Default.Snapshot(); snap.ErrorsTotal <= before {
		t.Fatal("expected serialization failure to be counted")
	}
	slots := 0
	for _, hp := range td.Heaps {
		slots += int(hp.SlotCount())
	}
	if slots != 1 {
		t.Fatalf("chain holds %d slots, want 1 (the serializable row)", slots)
	}
}
