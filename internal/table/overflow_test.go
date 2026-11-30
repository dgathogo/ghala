package table

// Contract tests for overflow storage: a row larger than a heap slot is split
// across a chain of PageTypeOverflow pages, reassembled on read, and its pages
// are reported for WAL framing and the orphan sweep.

import (
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

func overflowTable(t *testing.T) *Table {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "body"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "body", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(1)
	tbl.SetPool(newTestPool(t))
	next := uint32(2)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	return tbl
}

func TestOverflow_RoundTrip(t *testing.T) {
	tbl := overflowTable(t)
	big := strings.Repeat("x", 20000)

	rowIDs, touched, _, err := tbl.InsertRows([][]any{{int64(1), big}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if len(rowIDs) != 1 {
		t.Fatalf("row IDs = %d, want 1", len(rowIDs))
	}
	overflowIDs := tbl.OverflowPageIDs()
	if len(overflowIDs) == 0 {
		t.Fatal("no overflow pages allocated")
	}
	// Every overflow page must be reported as touched so the caller frames it.
	touchedSet := make(map[page.ID]bool, len(touched))
	for _, id := range touched {
		touchedSet[id] = true
	}
	for _, id := range overflowIDs {
		if !touchedSet[id] {
			t.Errorf("overflow page %d was not reported as touched", id)
		}
	}

	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].Values[0] != int64(1) || rows[0].Values[1] != big {
		t.Fatalf("row did not round-trip (id=%v, body len=%d)", rows[0].Values[0], len(rows[0].Values[1].(string)))
	}
}

func TestOverflow_UpdateShrinksToInline(t *testing.T) {
	tbl := overflowTable(t)
	big := strings.Repeat("y", 20000)
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1), big}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if len(tbl.OverflowPageIDs()) == 0 {
		t.Fatal("expected overflow pages")
	}

	if _, _, err := tbl.UpdateRows([]CellUpdate{{RowID: rowIDs[0], ColIdx: 1, NewVal: "small"}}, nil); err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if len(rows) != 1 || rows[0].Values[1] != "small" {
		t.Fatalf("row after shrink = %v, want body \"small\"", rows)
	}
}

func TestOverflow_RestoreRebuildsOverflowIDs(t *testing.T) {
	tbl := overflowTable(t)
	big := strings.Repeat("z", 20000)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1), big}}, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	want := tbl.OverflowPageIDs()
	if len(want) == 0 {
		t.Fatal("expected overflow pages")
	}

	// A fresh table over the same pool restores the chain and rediscovers the
	// overflow pages from the v4 slot headers.
	restored := NewTableWithMeta(tbl.Schema(), tbl.ColumnMeta())
	restored.SetPool(tbl.Pool())
	if _, _, err := restored.RestoreChain(1); err != nil {
		t.Fatalf("RestoreChain: %v", err)
	}
	got := restored.OverflowPageIDs()
	if len(got) != len(want) {
		t.Fatalf("restored overflow pages = %v, want %v", got, want)
	}
	rows, err := ScanAll(restored)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if len(rows) != 1 || rows[0].Values[1] != big {
		t.Fatal("restored row did not round-trip")
	}
}

func TestOverflow_CorruptChainRejected(t *testing.T) {
	tbl := overflowTable(t)
	big := strings.Repeat("q", 20000)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1), big}}, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	// A v4 header whose total length disagrees with the chain is corrupt.
	header := make([]byte, overflowHeaderSize)
	header[0] = rowFormatV4Tag
	// total length 1, first page 0: an empty chain cannot satisfy length 1.
	header[1] = 1
	if _, err := tbl.loadPayload(header); err == nil {
		t.Fatal("loadPayload accepted a truncated overflow chain")
	}
}

func TestOverflow_UpdateAndDeleteReclaimAndUndoSafe(t *testing.T) {
	tbl := overflowTable(t)
	big := strings.Repeat("x", 20000)
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1), big}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	oldIDs := tbl.OverflowPageIDs()
	if len(oldIDs) == 0 {
		t.Fatal("expected overflow pages after large insert")
	}

	// Updating from overflow to inline captures the superseded overflow chain
	// in undo so aborting/reverting can restore the row intact.
	_, undo, err := tbl.UpdateRows([]CellUpdate{{RowID: rowIDs[0], ColIdx: 1, NewVal: "small"}}, nil)
	if err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	if len(undo) != 1 {
		t.Fatalf("len(undo) = %d, want 1", len(undo))
	}
	chainIDs := tbl.overflowChainIDs(undo[0].Payload)
	if len(chainIDs) != len(oldIDs) {
		t.Fatalf("overflowChainIDs len = %d, want %d (%v vs %v)", len(chainIDs), len(oldIDs), chainIDs, oldIDs)
	}
	if err := tbl.UndoRows(undo); err != nil {
		t.Fatalf("UndoRows: %v", err)
	}
	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll after undo: %v", err)
	}
	if len(rows) != 1 || rows[0].Values[1] != big {
		t.Fatal("UndoRows did not restore overflow payload")
	}

	// Deleting the committed overflow row collects its chain and removes it once committed.
	_, delUndo, err := tbl.DeleteRows(rowIDs, nil)
	if err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	delChain := tbl.overflowChainIDs(delUndo[0].Payload)
	if len(delChain) != len(oldIDs) {
		t.Fatalf("delete overflowChainIDs len = %d, want %d", len(delChain), len(oldIDs))
	}
	tbl.RemoveOverflowPageIDs(delChain)
	if got := tbl.OverflowPageIDs(); len(got) != 0 {
		t.Fatalf("OverflowPageIDs after reclaim = %v, want empty", got)
	}
}

func TestHeap_ReusesFreedSpaceWithoutGrowingChain(t *testing.T) {
	tbl := overflowTable(t)
	batch := make([][]any, 60)
	pad := strings.Repeat("p", 120)
	for i := range batch {
		batch[i] = []any{int64(i + 1), pad}
	}
	ids, _, _, err := tbl.InsertRows(batch, nil)
	if err != nil {
		t.Fatalf("InsertRows initial: %v", err)
	}
	initialPages := len(tbl.heapPageIDs)
	if initialPages < 2 {
		t.Fatalf("expected >= 2 heap pages for test setup, got %d", initialPages)
	}

	// Delete the first half of rows so early heap pages regain free space.
	if _, _, err := tbl.DeleteRows(ids[:len(ids)/2], nil); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	if tbl.insertPageIdx != 0 {
		t.Fatalf("insertPageIdx = %d after deletes starting on root page, want 0", tbl.insertPageIdx)
	}

	reuseBatch := make([][]any, 20)
	for i := range reuseBatch {
		reuseBatch[i] = []any{int64(1000 + i), pad}
	}
	if _, _, _, err := tbl.InsertRows(reuseBatch, nil); err != nil {
		t.Fatalf("InsertRows reuse: %v", err)
	}
	if len(tbl.heapPageIDs) != initialPages {
		t.Fatalf("heap page count grew from %d to %d despite freed slots", initialPages, len(tbl.heapPageIDs))
	}
}
