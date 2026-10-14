package table

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
)

// Contract tests for physical row mutation and secondary index maintenance:
//
// - ResolveIndexedValue resolves a direct column or a dotted composite leaf to
//   its value and typed leaf metadata; a NULL parent excludes the leaf.
// - InsertRows appends rows to the heap, assigns each row its 1-based position,
//   and inserts one index entry per non-NULL indexed value. A value that would
//   collide with an existing entry in a unique index is rejected with
//   ErrConstraintViolation before any mutation.
// - UpdateRows applies cell updates in place, rewrites the heap, and moves
//   index entries surgically (old key out, new key in). A partial composite
//   assignment preserves the leaves it does not name.
// - DeleteRows compacts the surviving rows and rebuilds index trees so their
//   row positions match the compacted layout.
// - DeleteAll clears every row and resets each index tree to an empty chain
//   that keeps its head page and allocator.

// newIndexedTable builds a two-column table with a unique index on email and a
// live index tree keyed by the index name.
func newIndexedTable(t *testing.T) (*Table, *index.Tree) {
	t.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.Indexes = []IndexMeta{{Name: "idx_email", Column: "email", IsUnique: true}}
	tree := index.NewTree(1, func() (uint32, error) { return 2, nil })
	tbl.IndexTrees = map[string]*index.Tree{"idx_email": tree}
	return tbl, tree
}

func emailKey(t *testing.T, email string) []byte {
	t.Helper()
	key, ok, err := index.EncodeIndexKey(ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(), email)
	if err != nil || !ok {
		t.Fatalf("encode email key %q: ok=%v err=%v", email, ok, err)
	}
	return key
}

func TestResolveIndexedValue(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}
	tbl := NewTableWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "location", TypeID: addrType.TypeID, IsNullable: true, CompositeFields: addrType.Fields},
		},
	)
	populated := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: "Main St", addrType.Fields[1].ID: int64(95110)},
	}

	t.Run("direct column resolves value and meta", func(t *testing.T) {
		val, meta, err := ResolveIndexedValue(tbl, []any{int64(7), nil}, "id", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != int64(7) || meta.TypeID != encoding.TypeInt {
			t.Fatalf("got val=%v meta=%+v, want 7/int", val, meta)
		}
	})

	t.Run("dotted leaf resolves value and typed leaf meta", func(t *testing.T) {
		val, meta, err := ResolveIndexedValue(tbl, []any{int64(1), populated}, "location.zip", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != int64(95110) || meta.TypeID != encoding.TypeInt {
			t.Fatalf("got val=%v meta=%+v, want 95110/int", val, meta)
		}
	})

	t.Run("null parent excludes the leaf", func(t *testing.T) {
		val, _, err := ResolveIndexedValue(tbl, []any{int64(1), nil}, "location.zip", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != nil {
			t.Fatalf("expected nil leaf for null parent, got %v", val)
		}
	})

	t.Run("unknown column fails", func(t *testing.T) {
		if _, _, err := ResolveIndexedValue(tbl, []any{int64(1), nil}, "missing", cat); err == nil {
			t.Fatal("expected error for unknown column")
		}
	})

	t.Run("dotted path into non-composite fails", func(t *testing.T) {
		if _, _, err := ResolveIndexedValue(tbl, []any{int64(1), nil}, "id.zip", cat); err == nil {
			t.Fatal("expected error for dotted path into non-composite column")
		}
	})

	t.Run("unknown leaf fails", func(t *testing.T) {
		if _, _, err := ResolveIndexedValue(tbl, []any{int64(1), populated}, "location.missing", cat); err == nil {
			t.Fatal("expected error for unknown composite leaf")
		}
	})
}

func TestInsertRows_AppendsAndIndexes(t *testing.T) {
	tbl, tree := newIndexedTable(t)

	touched, err := InsertRows(tbl, [][]any{{int64(1), "a@x.com"}, {int64(2), "b@x.com"}}, nil)
	if err != nil {
		t.Fatalf("InsertRows failed: %v", err)
	}
	if len(tbl.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(tbl.Rows))
	}
	if len(touched) == 0 {
		t.Fatal("expected at least one touched heap position")
	}
	for i, email := range []string{"a@x.com", "b@x.com"} {
		ids, err := tree.LookupAll(emailKey(t, email))
		if err != nil {
			t.Fatalf("lookup %q: %v", email, err)
		}
		if len(ids) != 1 || ids[0].Uint64() != uint64(i+1) {
			t.Fatalf("email %q maps to %v, want row position %d", email, ids, i+1)
		}
	}
}

func TestInsertRows_UniqueConflict(t *testing.T) {
	tbl, _ := newIndexedTable(t)
	if _, err := InsertRows(tbl, [][]any{{int64(1), "dup@x.com"}}, nil); err != nil {
		t.Fatalf("first insert failed: %v", err)
	}

	_, err := InsertRows(tbl, [][]any{{int64(2), "dup@x.com"}}, nil)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation, got %v", err)
	}
	if len(tbl.Rows) != 1 {
		t.Fatalf("rows = %d after rejected insert, want 1 (no partial mutation)", len(tbl.Rows))
	}
}

func TestUpdateRows_MovesIndexKeys(t *testing.T) {
	tbl, tree := newIndexedTable(t)
	if _, err := InsertRows(tbl, [][]any{{int64(1), "old@x.com"}, {int64(2), "keep@x.com"}}, nil); err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	err := UpdateRows(tbl, []CellUpdate{{RowIdx: 0, ColIdx: 1, NewVal: "new@x.com"}}, nil)
	if err != nil {
		t.Fatalf("UpdateRows failed: %v", err)
	}
	if got := tbl.Rows[0][1]; got != "new@x.com" {
		t.Fatalf("row 0 email = %v, want new@x.com", got)
	}
	if ids, _ := tree.LookupAll(emailKey(t, "old@x.com")); len(ids) != 0 {
		t.Fatalf("stale key old@x.com still present: %v", ids)
	}
	ids, err := tree.LookupAll(emailKey(t, "new@x.com"))
	if err != nil {
		t.Fatalf("lookup new key: %v", err)
	}
	if len(ids) != 1 || ids[0].Uint64() != 1 {
		t.Fatalf("new@x.com maps to %v, want row position 1", ids)
	}
}

func TestUpdateRows_UniqueConflict(t *testing.T) {
	tbl, _ := newIndexedTable(t)
	if _, err := InsertRows(tbl, [][]any{{int64(1), "a@x.com"}, {int64(2), "b@x.com"}}, nil); err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	err := UpdateRows(tbl, []CellUpdate{{RowIdx: 0, ColIdx: 1, NewVal: "b@x.com"}}, nil)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation, got %v", err)
	}
	if got := tbl.Rows[0][1]; got != "a@x.com" {
		t.Fatalf("row 0 email = %v after rejected update, want a@x.com (no partial mutation)", got)
	}
}

func TestUpdateRows_PartialCompositeMerge(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}
	tbl := NewTableWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "location", TypeID: addrType.TypeID, IsNullable: true, CompositeFields: addrType.Fields},
		},
	)
	original := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: "Main St", addrType.Fields[1].ID: int64(95110)},
	}
	tbl.Rows = [][]any{{int64(1), original}}

	// Update only the street leaf; the zip leaf must survive the merge.
	partial := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: "Second St"},
	}
	if err := UpdateRows(tbl, []CellUpdate{{RowIdx: 0, ColIdx: 1, NewVal: partial}}, nil); err != nil {
		t.Fatalf("UpdateRows failed: %v", err)
	}
	merged, ok := tbl.Rows[0][1].(*composite.Record)
	if !ok {
		t.Fatalf("row 0 location = %T, want *composite.Record", tbl.Rows[0][1])
	}
	if merged.Fields[addrType.Fields[0].ID] != "Second St" {
		t.Fatalf("street = %v, want Second St", merged.Fields[addrType.Fields[0].ID])
	}
	if merged.Fields[addrType.Fields[1].ID] != int64(95110) {
		t.Fatalf("zip = %v, want preserved 95110", merged.Fields[addrType.Fields[1].ID])
	}
}

func TestDeleteRows_CompactsAndRebuildsIndexes(t *testing.T) {
	tbl, tree := newIndexedTable(t)
	if _, err := InsertRows(tbl, [][]any{
		{int64(1), "a@x.com"},
		{int64(2), "b@x.com"},
		{int64(3), "c@x.com"},
	}, nil); err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	if err := DeleteRows(tbl, map[int]bool{1: true}, nil); err != nil {
		t.Fatalf("DeleteRows failed: %v", err)
	}
	if len(tbl.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(tbl.Rows))
	}
	if ids, _ := tree.LookupAll(emailKey(t, "b@x.com")); len(ids) != 0 {
		t.Fatalf("deleted key b@x.com still present: %v", ids)
	}
	// Compaction shifts c@x.com from position 3 to position 2.
	ids, err := tree.LookupAll(emailKey(t, "c@x.com"))
	if err != nil {
		t.Fatalf("lookup c@x.com: %v", err)
	}
	if len(ids) != 1 || ids[0].Uint64() != 2 {
		t.Fatalf("c@x.com maps to %v, want compacted row position 2", ids)
	}
}

func TestDeleteAll_ClearsRowsAndResetsIndexes(t *testing.T) {
	tbl, _ := newIndexedTable(t)
	if _, err := InsertRows(tbl, [][]any{{int64(1), "a@x.com"}}, nil); err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	if err := DeleteAll(tbl); err != nil {
		t.Fatalf("DeleteAll failed: %v", err)
	}
	if len(tbl.Rows) != 0 {
		t.Fatalf("rows = %d after DeleteAll, want 0", len(tbl.Rows))
	}
	// DeleteAll swaps in a fresh tree, so the reset must be observed through
	// the table's current tree rather than the pre-reset reference.
	tree := tbl.IndexTrees["idx_email"]
	if tree == nil {
		t.Fatal("index tree must remain live after DeleteAll")
	}
	if ids, _ := tree.LookupAll(emailKey(t, "a@x.com")); len(ids) != 0 {
		t.Fatalf("key a@x.com still present after DeleteAll: %v", ids)
	}
}
