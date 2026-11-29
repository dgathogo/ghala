package table

import (
	"reflect"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// scanRowIDs returns the physical RowIDs of every live row, in scan order.
func scanRowIDs(t *testing.T, tbl *Table) []page.RowID {
	t.Helper()
	iter, err := tbl.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer func() { _ = iter.Close() }()
	ids, _ := drainRows(t, iter)
	return ids
}

// TestRowAtProjectedInto_ReusesBuffer pins the buffer-reuse contract: decoding a
// second row into the slice the first decode returned reuses its backing array,
// so a caller that decodes many rows (an index probe) allocates one slice, not
// one per row.
func TestRowAtProjectedInto_ReusesBuffer(t *testing.T) {
	tbl := newProjectedTable(t)
	ids := scanRowIDs(t, tbl)
	if len(ids) != 2 {
		t.Fatalf("rows = %d, want 2", len(ids))
	}
	project := []bool{false, true, false}

	first, err := tbl.RowAtProjectedInto(nil, ids[0], project)
	if err != nil {
		t.Fatalf("RowAtProjectedInto: %v", err)
	}
	if first[1] != "Alice" {
		t.Fatalf("row 0 name = %v, want Alice", first[1])
	}

	second, err := tbl.RowAtProjectedInto(first, ids[1], project)
	if err != nil {
		t.Fatalf("RowAtProjectedInto: %v", err)
	}
	if &second[0] != &first[0] {
		t.Fatal("RowAtProjectedInto did not reuse the caller's buffer")
	}
	if second[1] != "Bob" {
		t.Fatalf("row 1 name = %v, want Bob", second[1])
	}
}

// TestRowAtProjectedInto_MatchesRowAtProjected pins that the buffer-reusing form
// returns exactly the values the allocating form does, for a projection and for
// the full-row fallback.
func TestRowAtProjectedInto_MatchesRowAtProjected(t *testing.T) {
	tbl := newProjectedTable(t)
	ids := scanRowIDs(t, tbl)

	for _, project := range [][]bool{{false, true, false}, nil} {
		for _, id := range ids {
			want, err := tbl.RowAtProjected(id, project)
			if err != nil {
				t.Fatalf("RowAtProjected: %v", err)
			}
			got, err := tbl.RowAtProjectedInto(nil, id, project)
			if err != nil {
				t.Fatalf("RowAtProjectedInto: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("RowAtProjectedInto = %v, want %v", got, want)
			}
		}
	}
}

// TestRowSchemaCache_StaysInSync pins that the cached decode schema is rebuilt on
// every columnMeta mutation, so a row decode after a DDL change uses the new
// schema rather than a stale one.
func TestRowSchemaCache_StaysInSync(t *testing.T) {
	tbl := newProjectedTable(t)
	if got := len(tbl.rowSchema().Columns); got != 3 {
		t.Fatalf("initial schema columns = %d, want 3", got)
	}

	tbl.AddColumn(ColumnMeta{Name: "extra", TypeID: encoding.TypeVarchar})
	if got := len(tbl.rowSchema().Columns); got != 4 {
		t.Fatalf("after AddColumn: schema columns = %d, want 4", got)
	}

	tbl.DropColumn("extra")
	if got := len(tbl.rowSchema().Columns); got != 3 {
		t.Fatalf("after DropColumn: schema columns = %d, want 3", got)
	}

	tbl.SetColumnMeta([]ColumnMeta{{Name: "only", TypeID: encoding.TypeInt}})
	if got := len(tbl.rowSchema().Columns); got != 1 {
		t.Fatalf("after SetColumnMeta: schema columns = %d, want 1", got)
	}
}

// TestRowAtProjectedIntoBuf_ReusesOverflowBuffer pins that decoding multiple
// overflow rows through RowAtProjectedIntoBuf reuses both the row-value slice
// and the overflow reassembly buffer without per-row reassembly allocations.
func TestRowAtProjectedIntoBuf_ReusesOverflowBuffer(t *testing.T) {
	tbl := overflowTable(t)
	big1 := strings.Repeat("a", 9000)
	big2 := strings.Repeat("b", 6000)

	rowIDs, _, _, err := tbl.InsertRows([][]any{
		{int64(1), big1},
		{int64(2), big2},
	}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	project := []bool{false, true}
	var dst []any
	var overBuf []byte

	row0, overBuf, err := tbl.RowAtProjectedIntoBuf(dst, overBuf, rowIDs[0], project)
	if err != nil {
		t.Fatalf("RowAtProjectedIntoBuf(row 0): %v", err)
	}
	if row0[1] != big1 {
		t.Fatalf("row 0 len = %d, want %d", len(row0[1].(string)), len(big1))
	}
	if cap(overBuf) == 0 {
		t.Fatal("expected non-empty overflow buffer after overflow row")
	}
	overCapPtr := &overBuf[:cap(overBuf)][cap(overBuf)-1]

	row1, overBuf2, err := tbl.RowAtProjectedIntoBuf(row0, overBuf, rowIDs[1], project)
	if err != nil {
		t.Fatalf("RowAtProjectedIntoBuf(row 1): %v", err)
	}
	if &row1[0] != &row0[0] {
		t.Fatal("RowAtProjectedIntoBuf did not reuse row slice")
	}
	if &overBuf2[:cap(overBuf2)][cap(overBuf2)-1] != overCapPtr {
		t.Fatal("RowAtProjectedIntoBuf did not reuse overflow buffer")
	}

	want1, err := tbl.RowAtProjected(rowIDs[1], project)
	if err != nil {
		t.Fatalf("RowAtProjected(row 1): %v", err)
	}
	if !reflect.DeepEqual(row1, want1) {
		t.Fatalf("row 1 mismatch: got len=%d, want len=%d", len(row1[1].(string)), len(want1[1].(string)))
	}
}
