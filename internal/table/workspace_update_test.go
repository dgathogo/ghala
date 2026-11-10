package table

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// rowAtCountingView counts how many times a view decodes a row by RowID, so a
// test can assert an update touches only the rows it changed rather than every
// row the transaction has patched so far.
type rowAtCountingView struct {
	View
	rowAts *int
}

func (c rowAtCountingView) RowAt(id page.RowID) ([]any, error) {
	*c.rowAts++
	return c.View.RowAt(id)
}

// TestWorkspace_UpdateTouchesOnlyChangedRows pins the unique-key maintenance
// across the statements of one transaction: an update must refresh only the
// rows it changed, not rebuild the index from every patched row, which would
// make a transaction of N update statements O(N²).
func TestWorkspace_UpdateTouchesOnlyChangedRows(t *testing.T) {
	const rows = 200

	base, _ := newIndexedTable(t)
	seed := make([][]any, rows)
	for i := range rows {
		seed[i] = []any{int64(i), fmt.Sprintf("e%d@x", i)}
	}
	if _, _, _, err := base.InsertRows(seed, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var rowAts int
	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", rowAtCountingView{View: base, rowAts: &rowAts})
	lk, ok := view.(pkLookup)
	if !ok {
		t.Fatal("workspace view does not implement LookupPrimaryKey")
	}

	// Each statement updates one row's indexed column.
	for i := range rows {
		id, found, err := lk.LookupPrimaryKey([]any{int64(i)})
		if err != nil || !found {
			t.Fatalf("lookup %d: found=%v err=%v", i, found, err)
		}
		if _, _, err := view.UpdateRows(
			[]CellUpdate{{RowID: id, ColIdx: 1, NewVal: fmt.Sprintf("u%d@x", i)}},
			nil,
		); err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
	}

	// Rebuilding the unique-key index per statement would decode every patched
	// row: O(rows²). Each statement must touch only the row it updated.
	if rowAts > 4*rows {
		t.Fatalf("base RowAt called %d times for %d single-row updates; want O(rows)", rowAts, rows)
	}
}

// TestWorkspace_DeleteTouchesOnlyDeletedRows pins the key-index maintenance
// across the statements of one transaction: a delete must drop only the deleted
// rows' keys, not rebuild the index from every patched row, which would make a
// transaction of N delete statements O(N²).
func TestWorkspace_DeleteTouchesOnlyDeletedRows(t *testing.T) {
	const rows = 200

	base, _ := newIndexedTable(t)
	seed := make([][]any, rows)
	for i := range rows {
		seed[i] = []any{int64(i), fmt.Sprintf("e%d@x", i)}
	}
	if _, _, _, err := base.InsertRows(seed, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var rowAts int
	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", rowAtCountingView{View: base, rowAts: &rowAts})
	lk, ok := view.(pkLookup)
	if !ok {
		t.Fatal("workspace view does not implement LookupPrimaryKey")
	}

	// Patch every row so each carries a staged patch to rebuild from.
	ids := make([]page.RowID, 0, rows)
	cells := make([]CellUpdate, 0, rows)
	for i := range rows {
		id, found, err := lk.LookupPrimaryKey([]any{int64(i)})
		if err != nil || !found {
			t.Fatalf("lookup %d: found=%v err=%v", i, found, err)
		}
		ids = append(ids, id)
		cells = append(cells, CellUpdate{RowID: id, ColIdx: 1, NewVal: fmt.Sprintf("u%d@x", i)})
	}
	if _, _, err := view.UpdateRows(cells, nil); err != nil {
		t.Fatalf("patch: %v", err)
	}

	rowAts = 0 // measure only the deletes

	// Delete each row in its own statement.
	for _, id := range ids {
		if _, _, err := view.DeleteRows([]page.RowID{id}, nil); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}

	if rowAts > 4*rows {
		t.Fatalf("base RowAt called %d times for %d single-row deletes; want O(rows)", rowAts, rows)
	}
}
