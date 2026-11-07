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
