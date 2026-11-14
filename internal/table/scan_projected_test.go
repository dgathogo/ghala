package table

import (
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// newProjectedTable builds a three-column table (int id, varchar name, int age)
// over a RAM-backed pool, seeded with two rows.
func newProjectedTable(t *testing.T) *Table {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "name", "age"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "age", TypeID: encoding.TypeInt},
		},
	)
	tbl.SetRootPageID(1)
	p, err := buffer.NewPool(storage.NewMemIO(), 64)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	tbl.SetPool(p)
	next := uint32(2)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	rows := [][]any{
		{int64(1), "Alice", int64(30)},
		{int64(2), "Bob", int64(17)},
	}
	if _, _, _, err := tbl.InsertRows(rows, catalog.NewCatalog()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return tbl
}

// drainProjected collects every row an iterator yields.
func drainProjected(t *testing.T, iter RowIterator) [][]any {
	t.Helper()
	var out [][]any
	for {
		row, err := iter.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		out = append(out, row.Clone().Values)
	}
}

// TestScanProjected_DecodesOnlySelectedColumns pins the projection contract: a
// projected scan materializes only the selected columns and leaves the rest nil.
func TestScanProjected_DecodesOnlySelectedColumns(t *testing.T) {
	tbl := newProjectedTable(t)

	iter, err := tbl.ScanProjected([]bool{false, true, false})
	if err != nil {
		t.Fatalf("ScanProjected: %v", err)
	}
	defer func() { _ = iter.Close() }()

	rows := drainProjected(t, iter)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	for i, row := range rows {
		if row[0] != nil || row[2] != nil {
			t.Errorf("row %d: unprojected columns not nil: %v", i, row)
		}
	}
	if rows[0][1] != "Alice" || rows[1][1] != "Bob" {
		t.Errorf("projected column wrong: %v", rows)
	}
}

// TestScanProjected_FallbacksDecodeEveryColumn pins the cases that must fall
// back to a full scan: a nil projection, a length mismatch, and a table with a
// composite column (whose logical columns do not map one-to-one to leaves).
func TestScanProjected_FallbacksDecodeEveryColumn(t *testing.T) {
	cases := []struct {
		name    string
		project []bool
	}{
		{"nil", nil},
		{"length mismatch", []bool{true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbl := newProjectedTable(t)
			iter, err := tbl.ScanProjected(tc.project)
			if err != nil {
				t.Fatalf("ScanProjected: %v", err)
			}
			defer func() { _ = iter.Close() }()
			rows := drainProjected(t, iter)
			if len(rows) != 2 {
				t.Fatalf("rows = %d, want 2", len(rows))
			}
			if rows[0][0] != int64(1) || rows[0][1] != "Alice" || rows[0][2] != int64(30) {
				t.Errorf("row 0 = %v, want every column decoded", rows[0])
			}
		})
	}

	t.Run("composite column", func(t *testing.T) {
		cat := catalog.NewCatalog()
		addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
			{Name: "street", TypeID: encoding.TypeVarchar},
			{Name: "zip", TypeID: encoding.TypeInt},
		})
		if err != nil {
			t.Fatalf("AddCompositeType: %v", err)
		}
		tbl := NewTableWithMeta(
			[]string{"id", "location"},
			[]ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "location", TypeID: addrType.TypeID, CompositeFields: addrType.Fields},
			},
		)
		tbl.SetRootPageID(1)
		p, err := buffer.NewPool(storage.NewMemIO(), 64)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		tbl.SetPool(p)
		next := uint32(2)
		tbl.SetHeapAllocator(func() (uint32, error) {
			id := next
			next++
			return id, nil
		})

		// A composite projection is ambiguous, so ScanProjected must fall back
		// to a full scan rather than nil the composite column.
		iter, err := tbl.ScanProjected([]bool{false, true})
		if err != nil {
			t.Fatalf("ScanProjected: %v", err)
		}
		defer func() { _ = iter.Close() }()
		cur, ok := iter.(*Cursor)
		if !ok || cur.project != nil {
			t.Errorf("composite table did not fall back to a full scan")
		}
	})
}

// TestScanProjected_WorkspaceViewProjectsStagedRows pins that a projected scan
// of a workspace view projects the transaction's staged rows to match its
// committed rows.
func TestScanProjected_WorkspaceViewProjectsStagedRows(t *testing.T) {
	tbl := newProjectedTable(t)
	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", tbl)

	if _, _, _, err := view.InsertRows([][]any{{int64(3), "Carol", int64(40)}}, nil); err != nil {
		t.Fatalf("stage insert: %v", err)
	}

	iter, err := view.ScanProjected([]bool{false, true, false})
	if err != nil {
		t.Fatalf("ScanProjected: %v", err)
	}
	defer func() { _ = iter.Close() }()

	rows := drainProjected(t, iter)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for i, row := range rows {
		if row[0] != nil || row[2] != nil {
			t.Errorf("row %d: unprojected columns not nil: %v", i, row)
		}
	}
	if rows[2][1] != "Carol" {
		t.Errorf("staged row projected column = %v, want Carol", rows[2][1])
	}
}

// TestScanProjected_WorkspaceCompositeFallsBackConsistently pins that a
// workspace view drops a projection its composite base cannot apply, so the
// staged rows are not projected while the committed rows decode every column.
func TestScanProjected_WorkspaceCompositeFallsBackConsistently(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}
	tbl := NewTableWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{
				Name:            "location",
				TypeID:          addrType.TypeID,
				IsNullable:      true,
				CompositeFields: addrType.Fields,
			},
		},
	)
	tbl.SetRootPageID(1)
	p, err := buffer.NewPool(storage.NewMemIO(), 64)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	tbl.SetPool(p)
	next := uint32(2)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})

	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", tbl)
	if _, _, _, err := view.InsertRows([][]any{{int64(7), nil}}, nil); err != nil {
		t.Fatalf("stage insert: %v", err)
	}

	iter, err := view.ScanProjected([]bool{false, true})
	if err != nil {
		t.Fatalf("ScanProjected: %v", err)
	}
	defer func() { _ = iter.Close() }()
	rows := drainProjected(t, iter)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	// The projection must have been dropped: the staged row keeps its id.
	if rows[0][0] != int64(7) {
		t.Errorf("staged row id = %v, want 7 (projection must be dropped)", rows[0][0])
	}
}
