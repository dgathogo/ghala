package table

// Contract tests for Table.RewriteRows: dropping a column re-encodes every live
// row against the shorter schema, preserving the remaining values and RowIDs.
// The returned undo entries restore the prior payloads, so a failed DDL can
// revert the rewrite without disturbing rows written by other transactions.

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

func rewriteTable(t *testing.T) *Table {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "a", "b"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "a", TypeID: encoding.TypeInt},
			{Name: "b", TypeID: encoding.TypeVarchar},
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

func seedRewriteRows(t *testing.T, tbl *Table) {
	t.Helper()
	var payloads [][]byte
	for i := 1; i <= 3; i++ {
		p, err := SerializeRow(tbl, []any{int64(i), int64(i * 10), "row"})
		if err != nil {
			t.Fatalf("serialize row %d: %v", i, err)
		}
		payloads = append(payloads, p)
	}
	if _, _, err := tbl.AppendPayloads(payloads); err != nil {
		t.Fatalf("AppendPayloads: %v", err)
	}
}

func TestRewriteRows_DropsMiddleColumn(t *testing.T) {
	tbl := rewriteTable(t)
	seedRewriteRows(t, tbl)

	touched, undo, err := tbl.RewriteRows(1) // drop "a"
	if err != nil {
		t.Fatalf("RewriteRows: %v", err)
	}
	if len(touched) == 0 {
		t.Fatal("RewriteRows reported no touched pages")
	}
	if len(undo) != 3 {
		t.Fatalf("undo entries = %d, want 3", len(undo))
	}

	// The caller drops the column from the live schema after the rewrite.
	tbl.DropColumn("a")

	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("row count = %d, want 3", len(rows))
	}
	for i, row := range rows {
		wantID := int64(i + 1)
		if row.Values[0] != wantID {
			t.Errorf("row %d id = %v, want %d", i, row.Values[0], wantID)
		}
		if row.Values[1] != "row" {
			t.Errorf("row %d b = %v, want row", i, row.Values[1])
		}
	}
}

func TestRewriteRows_DropsLastColumn(t *testing.T) {
	tbl := rewriteTable(t)
	seedRewriteRows(t, tbl)

	if _, _, err := tbl.RewriteRows(2); err != nil { // drop "b"
		t.Fatalf("RewriteRows: %v", err)
	}
	tbl.DropColumn("b")

	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for i, row := range rows {
		if row.Values[0] != int64(i+1) || row.Values[1] != int64((i+1)*10) {
			t.Errorf("row %d = %v, want [%d %d]", i, row.Values, i+1, (i+1)*10)
		}
	}
}

func TestRewriteRows_UndoRestoresPriorPayloads(t *testing.T) {
	tbl := rewriteTable(t)
	seedRewriteRows(t, tbl)

	_, undo, err := tbl.RewriteRows(1)
	if err != nil {
		t.Fatalf("RewriteRows: %v", err)
	}
	if err := tbl.UndoRows(undo); err != nil {
		t.Fatalf("UndoRows: %v", err)
	}

	// The live schema was never changed, so the original values decode again.
	rows, err := ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for i, row := range rows {
		want := []any{int64(i + 1), int64((i + 1) * 10), "row"}
		for c := range want {
			if row.Values[c] != want[c] {
				t.Errorf("row %d col %d = %v, want %v", i, c, row.Values[c], want[c])
			}
		}
	}
}

func TestRewriteRows_RejectsInvalidIndex(t *testing.T) {
	tbl := rewriteTable(t)
	seedRewriteRows(t, tbl)

	for _, idx := range []int{-1, 3} {
		if _, _, err := tbl.RewriteRows(idx); err == nil {
			t.Errorf("RewriteRows(%d) succeeded, want error", idx)
		}
	}
}

func TestRewriteRows_RequiresPool(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "a"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "a", TypeID: encoding.TypeInt},
		},
	)
	if _, _, err := tbl.RewriteRows(1); !errors.Is(err, ErrNoPool) {
		t.Errorf("RewriteRows without pool = %v, want ErrNoPool", err)
	}
}
