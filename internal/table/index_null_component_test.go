package table

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
)

// TestInsertRows_CompositeIndexIndexesNullComponent pins the write path: a row
// whose trailing indexed column is NULL is still inserted into a composite index
// under its leading columns (a NULL component is a sentinel, not an exclusion),
// so a leading-column prefix probe finds it.
func TestInsertRows_CompositeIndexIndexesNullComponent(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"user_id", "region"},
		[]ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "region", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	tree := index.NewTree(1, func() (uint32, error) { return 2, nil })
	tbl.RegisterIndex(
		IndexMeta{Name: "idx_user_region", Columns: []string{"user_id", "region"}},
		tree,
	)

	if _, _, _, err := tbl.InsertRows([][]any{
		{int64(1), nil},
		{int64(1), "us"},
		{int64(2), "eu"},
	}, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	lead, _, err := index.EncodeIndexKey(ColumnMeta{TypeID: encoding.TypeInt}.KeyMeta(), int64(1))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	lo, hi := index.CompositePrefixBounds(lead)
	ids, err := tree.LookupRange(lo, hi, true, false)
	if err != nil {
		t.Fatalf("LookupRange: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("index holds %d rows for user_id == 1, want 2 (including the NULL-region row)", len(ids))
	}
}
