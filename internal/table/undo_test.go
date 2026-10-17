package table

import (
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for transaction undo and heap maintenance:
//
// - UndoRows reverses an insert by marking the inserted slot dead, and reverses
//   an update or delete by restoring the prior payload in place.
// - RestoreSlot revives a slot marked dead by a delete.
// - SetPageLSN stamps the page header; PageImage reads the stamped image back.
// - ResetHeap clears the chain to a single empty root page.

// newIntTable returns a pool-backed single-column int table.
func newIntTable(t *testing.T) *Table {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id"},
		[]ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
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

func TestUndoRows_ReversesInsert(t *testing.T) {
	tbl := newIntTable(t)

	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1)}, {int64(2)}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if tbl.RowCount() != 2 {
		t.Fatalf("rows = %d, want 2", tbl.RowCount())
	}

	if err := tbl.UndoRows([]RowUndo{{RowID: rowIDs[0], Inserted: true}}); err != nil {
		t.Fatalf("UndoRows: %v", err)
	}
	if tbl.RowCount() != 1 {
		t.Fatalf("rows = %d after undo, want 1", tbl.RowCount())
	}
	if _, err := tbl.RowAt(rowIDs[0]); !errors.Is(err, page.ErrSlotDeleted) {
		t.Fatalf("undone row still readable: %v", err)
	}
}

func TestUndoRows_ReversesDelete(t *testing.T) {
	tbl := newIntTable(t)

	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(7)}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	_, undo, err := tbl.DeleteRows(rowIDs, nil)
	if err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	if tbl.RowCount() != 0 {
		t.Fatalf("rows = %d after delete, want 0", tbl.RowCount())
	}

	if err := tbl.UndoRows(undo); err != nil {
		t.Fatalf("UndoRows: %v", err)
	}
	if tbl.RowCount() != 1 {
		t.Fatalf("rows = %d after undo, want 1", tbl.RowCount())
	}
	row, err := tbl.RowAt(rowIDs[0])
	if err != nil {
		t.Fatalf("RowAt after undo: %v", err)
	}
	if row[0] != int64(7) {
		t.Fatalf("restored row = %v, want [7]", row)
	}
}

func TestUndoRows_ReversesUpdate(t *testing.T) {
	tbl := newIntTable(t)

	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1)}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	_, undo, err := tbl.UpdateRows(
		[]CellUpdate{{RowID: rowIDs[0], ColIdx: 0, NewVal: int64(99)}},
		nil,
	)
	if err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	row, err := tbl.RowAt(rowIDs[0])
	if err != nil {
		t.Fatalf("RowAt: %v", err)
	}
	if row[0] != int64(99) {
		t.Fatalf("updated row = %v, want [99]", row)
	}

	if err := tbl.UndoRows(undo); err != nil {
		t.Fatalf("UndoRows: %v", err)
	}
	row, err = tbl.RowAt(rowIDs[0])
	if err != nil {
		t.Fatalf("RowAt after undo: %v", err)
	}
	if row[0] != int64(1) {
		t.Fatalf("restored row = %v, want [1]", row)
	}
}

func TestSetPageLSN_AndPageImage(t *testing.T) {
	tbl := newIntTable(t)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1)}}, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	id := tbl.HeapPageIDs()[0]

	if err := tbl.SetPageLSN(id, 4242); err != nil {
		t.Fatalf("SetPageLSN: %v", err)
	}
	img, err := tbl.PageImage(id)
	if err != nil {
		t.Fatalf("PageImage: %v", err)
	}
	sp, err := page.WrapSlottedPage(img)
	if err != nil {
		t.Fatalf("WrapSlottedPage: %v", err)
	}
	if sp.PageLSN() != 4242 {
		t.Fatalf("page LSN = %d, want 4242", sp.PageLSN())
	}
}

func TestResetHeap_TruncatesChain(t *testing.T) {
	payload := make([]byte, 64)
	capacity := heapChainCapacity(t, payload)

	tbl := newHeapTable(t, 1)
	full := make([][]byte, capacity+2)
	for i := range full {
		full[i] = payload
	}
	if _, _, err := tbl.AppendPayloads(full); err != nil {
		t.Fatalf("append: %v", err)
	}
	if tbl.HeapPageCount() < 2 {
		t.Fatalf("chain has %d pages, want >= 2", tbl.HeapPageCount())
	}

	if err := tbl.ResetHeap(); err != nil {
		t.Fatalf("ResetHeap: %v", err)
	}
	if tbl.HeapPageCount() != 1 {
		t.Fatalf("chain has %d pages after reset, want 1", tbl.HeapPageCount())
	}
	if got := pageSlotCount(t, tbl, tbl.HeapPageIDs()[0]); got != 0 {
		t.Fatalf("root holds %d slots after reset, want 0", got)
	}
}

func TestPoolAndHeapPageIDs(t *testing.T) {
	tbl := newIntTable(t)
	if tbl.Pool() == nil {
		t.Fatal("Pool() returned nil")
	}
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1)}, {int64(2)}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	if tbl.HeapPageCount() != len(tbl.HeapPageIDs()) {
		t.Fatalf(
			"HeapPageCount = %d, HeapPageIDs length = %d, want equal",
			tbl.HeapPageCount(),
			len(tbl.HeapPageIDs()),
		)
	}
	if len(rowIDs) != 2 {
		t.Fatalf("rowIDs = %d, want 2", len(rowIDs))
	}
}

func TestNewCursorAndDecodePayload(t *testing.T) {
	tbl := newIntTable(t)
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(42)}}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	cur, err := tbl.NewCursor()
	if err != nil {
		t.Fatalf("NewCursor: %v", err)
	}
	defer func() { _ = cur.Close() }()
	row, err := cur.Next()
	if err != nil {
		t.Fatalf("cursor Next: %v", err)
	}
	if row.Values[0] != int64(42) {
		t.Fatalf("cursor row = %v, want [42]", row.Values)
	}
	if _, err := cur.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}

	payload, err := tbl.ReadSlot(rowIDs[0])
	if err != nil {
		t.Fatalf("ReadSlot: %v", err)
	}
	vals, err := tbl.DecodePayload(payload)
	if err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if vals[0] != int64(42) {
		t.Fatalf("decoded = %v, want [42]", vals)
	}
}

func TestTypeIDToString(t *testing.T) {
	cases := []struct {
		id   encoding.TypeID
		want string
	}{
		{encoding.TypeInt, "INT"},
		{encoding.TypeDouble, "DOUBLE"},
		{encoding.TypeVarchar, "VARCHAR"},
		{encoding.TypeBoolean, "BOOLEAN"},
		{encoding.TypeUUID, "UUID"},
		{encoding.TypeTimestampTZ, "TIMESTAMP"},
		{encoding.TypeDecimal, "DECIMAL"},
		{encoding.TypeBlob, "BLOB"},
		{encoding.TypeEnum, "ENUM"},
		{encoding.TypeJSONB, "JSONB"},
		{encoding.TypeComposite, "COMPOSITE"},
		{encoding.TypeID(9999), "UNKNOWN"},
	}
	for _, tc := range cases {
		if got := typeIDToString(tc.id); got != tc.want {
			t.Errorf("typeIDToString(%d) = %q, want %q", tc.id, got, tc.want)
		}
	}
}
