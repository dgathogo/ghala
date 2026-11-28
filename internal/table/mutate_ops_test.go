package table

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for physical row mutation and secondary index maintenance:
//
// - ResolveIndexedValue resolves a direct column or a dotted composite leaf to
//   its value and typed leaf metadata; a NULL parent excludes the leaf.
// - InsertRows appends rows to the heap, returns each row's stable physical
//   RowID, and inserts one index entry per non-NULL indexed value. A value that
//   would collide with an existing entry in a unique index is rejected with
//   ErrConstraintViolation before any mutation.
// - UpdateRows applies cell updates in place and moves index entries surgically
//   (old key out, new key in). A partial composite assignment preserves the
//   leaves it does not name.
// - DeleteRows marks the given rows' slots dead and rebuilds index trees.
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
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	tbl.RegisterIndex(IndexMeta{Name: "idx_email", Columns: []string{"email"}, IsUnique: true},
		index.NewTree(1, func() (uint32, error) { return 2, nil }))
	tree := tbl.IndexTree("idx_email")
	return tbl, tree
}

func emailKey(t *testing.T, email string) []byte {
	t.Helper()
	key, ok, err := index.EncodeIndexKey(
		ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(),
		email,
	)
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
			{
				Name:            "location",
				TypeID:          addrType.TypeID,
				IsNullable:      true,
				CompositeFields: addrType.Fields,
			},
		},
	)
	populated := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			addrType.Fields[0].ID: "Main St",
			addrType.Fields[1].ID: int64(95110),
		},
	}

	t.Run("direct column resolves value and meta", func(t *testing.T) {
		val, meta, err := tbl.ResolveIndexedValue([]any{int64(7), nil}, "id", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != int64(7) || meta.TypeID != encoding.TypeInt {
			t.Fatalf("got val=%v meta=%+v, want 7/int", val, meta)
		}
	})

	t.Run("dotted leaf resolves value and typed leaf meta", func(t *testing.T) {
		val, meta, err := tbl.ResolveIndexedValue([]any{int64(1), populated}, "location.zip", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != int64(95110) || meta.TypeID != encoding.TypeInt {
			t.Fatalf("got val=%v meta=%+v, want 95110/int", val, meta)
		}
	})

	t.Run("null parent excludes the leaf", func(t *testing.T) {
		val, _, err := tbl.ResolveIndexedValue([]any{int64(1), nil}, "location.zip", cat)
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if val != nil {
			t.Fatalf("expected nil leaf for null parent, got %v", val)
		}
	})

	t.Run("unknown column fails", func(t *testing.T) {
		if _, _, err := tbl.ResolveIndexedValue([]any{int64(1), nil}, "missing", cat); err == nil {
			t.Fatal("expected error for unknown column")
		}
	})

	t.Run("dotted path into non-composite fails", func(t *testing.T) {
		if _, _, err := tbl.ResolveIndexedValue([]any{int64(1), nil}, "id.zip", cat); err == nil {
			t.Fatal("expected error for dotted path into non-composite column")
		}
	})

	t.Run("unknown leaf fails", func(t *testing.T) {
		if _, _, err := tbl.ResolveIndexedValue(
			[]any{int64(1), populated},
			"location.missing",
			cat,
		); err == nil {
			t.Fatal("expected error for unknown composite leaf")
		}
	})
}

func TestInsertRows_AppendsAndIndexes(t *testing.T) {
	tbl, tree := newIndexedTable(t)

	rowIDs, touched, _, err := tbl.InsertRows(
		[][]any{{int64(1), "a@x.com"}, {int64(2), "b@x.com"}},
		nil,
	)
	if err != nil {
		t.Fatalf("InsertRows failed: %v", err)
	}
	if tbl.RowCount() != 2 {
		t.Fatalf("rows = %d, want 2", tbl.RowCount())
	}
	if len(touched) == 0 {
		t.Fatal("expected at least one touched heap page")
	}
	for i, email := range []string{"a@x.com", "b@x.com"} {
		ids, err := tree.LookupAll(emailKey(t, email))
		if err != nil {
			t.Fatalf("lookup %q: %v", email, err)
		}
		if len(ids) != 1 || ids[0] != rowIDs[i] {
			t.Fatalf("email %q maps to %v, want %v", email, ids, rowIDs[i])
		}
	}
}

func TestInsertRows_UniqueConflict(t *testing.T) {
	tbl, _ := newIndexedTable(t)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1), "dup@x.com"}}, nil); err != nil {
		t.Fatalf("first insert failed: %v", err)
	}

	_, _, _, err := tbl.InsertRows([][]any{{int64(2), "dup@x.com"}}, nil)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation, got %v", err)
	}
	if tbl.RowCount() != 1 {
		t.Fatalf("rows = %d after rejected insert, want 1 (no partial mutation)", tbl.RowCount())
	}
}

func TestUpdateRows_MovesIndexKeys(t *testing.T) {
	tbl, tree := newIndexedTable(t)
	rowIDs, _, _, err := tbl.InsertRows(
		[][]any{{int64(1), "old@x.com"}, {int64(2), "keep@x.com"}},
		nil,
	)
	if err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	if _, _, err := tbl.UpdateRows(
		[]CellUpdate{{RowID: rowIDs[0], ColIdx: 1, NewVal: "new@x.com"}},
		nil,
	); err != nil {
		t.Fatalf("UpdateRows failed: %v", err)
	}
	row, err := tbl.RowAt(rowIDs[0])
	if err != nil {
		t.Fatalf("RowAt failed: %v", err)
	}
	if row[1] != "new@x.com" {
		t.Fatalf("row 0 email = %v, want new@x.com", row[1])
	}
	if ids, _ := tree.LookupAll(emailKey(t, "old@x.com")); len(ids) != 0 {
		t.Fatalf("stale key old@x.com still present: %v", ids)
	}
	ids, err := tree.LookupAll(emailKey(t, "new@x.com"))
	if err != nil {
		t.Fatalf("lookup new key: %v", err)
	}
	if len(ids) != 1 || ids[0] != rowIDs[0] {
		t.Fatalf("new@x.com maps to %v, want %v", ids, rowIDs[0])
	}
}

func TestUpdateRows_UniqueConflict(t *testing.T) {
	tbl, _ := newIndexedTable(t)
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1), "a@x.com"}, {int64(2), "b@x.com"}}, nil)
	if err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	_, _, err = tbl.UpdateRows([]CellUpdate{{RowID: rowIDs[0], ColIdx: 1, NewVal: "b@x.com"}}, nil)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation, got %v", err)
	}
	row, err := tbl.RowAt(rowIDs[0])
	if err != nil {
		t.Fatalf("RowAt failed: %v", err)
	}
	if row[1] != "a@x.com" {
		t.Fatalf(
			"row 0 email = %v after rejected update, want a@x.com (no partial mutation)",
			row[1],
		)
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
			{
				Name:            "location",
				TypeID:          addrType.TypeID,
				IsNullable:      true,
				CompositeFields: addrType.Fields,
			},
		},
	)
	tbl.SetRootPageID(1)
	tbl.SetPool(newTestPool(t))
	original := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			addrType.Fields[0].ID: "Main St",
			addrType.Fields[1].ID: int64(95110),
		},
	}
	rowIDs, _, _, err := tbl.InsertRows([][]any{{int64(1), original}}, nil)
	if err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	// Update only the street leaf; the zip leaf must survive the merge.
	partial := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: "Second St"},
	}
	if _, _, err := tbl.UpdateRows(
		[]CellUpdate{{RowID: rowIDs[0], ColIdx: 1, NewVal: partial}},
		nil,
	); err != nil {
		t.Fatalf("UpdateRows failed: %v", err)
	}
	row, err := tbl.RowAt(rowIDs[0])
	if err != nil {
		t.Fatalf("RowAt failed: %v", err)
	}
	merged, ok := row[1].(*composite.Record)
	if !ok {
		t.Fatalf("row 0 location = %T, want *composite.Record", row[1])
	}
	if merged.Fields[addrType.Fields[0].ID] != "Second St" {
		t.Fatalf("street = %v, want Second St", merged.Fields[addrType.Fields[0].ID])
	}
	if merged.Fields[addrType.Fields[1].ID] != int64(95110) {
		t.Fatalf("zip = %v, want preserved 95110", merged.Fields[addrType.Fields[1].ID])
	}
}

func TestDeleteRows_MarksSlotsDeadAndRebuildsIndexes(t *testing.T) {
	tbl, tree := newIndexedTable(t)
	rowIDs, _, _, err := tbl.InsertRows([][]any{
		{int64(1), "a@x.com"},
		{int64(2), "b@x.com"},
		{int64(3), "c@x.com"},
	}, nil)
	if err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	if _, _, err := tbl.DeleteRows([]page.RowID{rowIDs[1]}, nil); err != nil {
		t.Fatalf("DeleteRows failed: %v", err)
	}
	if tbl.RowCount() != 2 {
		t.Fatalf("rows = %d, want 2", tbl.RowCount())
	}
	if ids, _ := tree.LookupAll(emailKey(t, "b@x.com")); len(ids) != 0 {
		t.Fatalf("deleted key b@x.com still present: %v", ids)
	}
	// Slots are stable under delete, so c@x.com keeps its original RowID.
	ids, err := tree.LookupAll(emailKey(t, "c@x.com"))
	if err != nil {
		t.Fatalf("lookup c@x.com: %v", err)
	}
	if len(ids) != 1 || ids[0] != rowIDs[2] {
		t.Fatalf("c@x.com maps to %v, want %v", ids, rowIDs[2])
	}
}

func TestDeleteAll_ClearsRowsAndResetsIndexes(t *testing.T) {
	tbl, _ := newIndexedTable(t)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(1), "a@x.com"}}, nil); err != nil {
		t.Fatalf("seed insert failed: %v", err)
	}

	if _, _, err := tbl.DeleteAll(); err != nil {
		t.Fatalf("DeleteAll failed: %v", err)
	}
	if tbl.RowCount() != 0 {
		t.Fatalf("rows = %d after DeleteAll, want 0", tbl.RowCount())
	}
	// DeleteAll swaps in a fresh tree, so the reset must be observed through
	// the table's current tree rather than the pre-reset reference.
	tree := tbl.IndexTree("idx_email")
	if tree == nil {
		t.Fatal("index tree must remain live after DeleteAll")
	}
	if ids, _ := tree.LookupAll(emailKey(t, "a@x.com")); len(ids) != 0 {
		t.Fatalf("key a@x.com still present after DeleteAll: %v", ids)
	}
	if len(tree.DirtyPageIDs()) == 0 {
		t.Fatal("DeleteAll left cleared index tree with no dirty pages; WAL replay would resurrect old entries")
	}
}

// Contract: updating a row on a non-unique secondary index removes
// ONLY that row's (oldKey, rowID) entry — never another row's entry and never
// multiple entries across split leaf pages.
func TestUpdateRows_NonUniqueIndexDeletesExactRowID(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "tag"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "tag", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	nextHeap := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := nextHeap
		nextHeap++
		return id, nil
	})
	nextIdx := uint32(101)
	tbl.RegisterIndex(
		IndexMeta{Name: "idx_tag", Columns: []string{"tag"}, IsUnique: false},
		index.NewTree(100, func() (uint32, error) {
			id := nextIdx
			nextIdx++
			return id, nil
		}),
	)

	// Insert enough duplicate keys to span multiple leaf pages.
	const n = 60
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i), "dup_tag_value_0123456789"}
	}
	rowIDs, _, _, err := tbl.InsertRows(rows, nil)
	if err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	// Update a middle row to a different tag.
	target := rowIDs[n/2]
	if _, _, err := tbl.UpdateRows([]CellUpdate{{RowID: target, ColIdx: 1, NewVal: "moved"}}, nil); err != nil {
		t.Fatalf("update: %v", err)
	}

	tree := tbl.IndexTree("idx_tag")
	dupKey, ok, err := index.EncodeIndexKey(tbl.ColumnMeta()[1].KeyMeta(), "dup_tag_value_0123456789")
	if err != nil || !ok {
		t.Fatalf("encode dup key: ok=%v err=%v", ok, err)
	}
	remaining, err := tree.LookupAll(dupKey)
	if err != nil {
		t.Fatalf("LookupAll dup: %v", err)
	}
	if len(remaining) != n-1 {
		t.Fatalf("LookupAll(dup) returned %d entries, want %d", len(remaining), n-1)
	}
	for _, id := range remaining {
		if id == target {
			t.Fatalf("updated RowID %v still present under old key", target)
		}
	}
}

func TestUpdateTouchesIndex_CompositeLeafPath(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "location", TypeID: encoding.TypeVarchar},
		},
	)
	idx := IndexMeta{Name: "idx_loc_zip", Columns: []string{"location.zip"}}
	if !updateTouchesIndex(tbl, idx, []CellUpdate{{ColIdx: 1, NewVal: "x"}}) {
		t.Fatal("updateTouchesIndex missed composite leaf index location.zip")
	}
	if updateTouchesIndex(tbl, idx, []CellUpdate{{ColIdx: 0, NewVal: int64(1)}}) {
		t.Fatal("updateTouchesIndex matched unrelated column id")
	}
}

func TestDeleteRows_NilTreeNoPanicAndIncrementalDuplicateDelete(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "tag"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "tag", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	nextHeap := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := nextHeap
		nextHeap++
		return id, nil
	})
	nextIdx := uint32(101)
	tbl.RegisterIndex(
		IndexMeta{Name: "idx_tag", Columns: []string{"tag"}},
		index.NewTree(100, func() (uint32, error) {
			id := nextIdx
			nextIdx++
			return id, nil
		}),
	)
	// Also register a nil-tree index to verify DeleteRows does not panic.
	tbl.RegisterIndex(IndexMeta{Name: "idx_unloaded", Columns: []string{"id"}}, nil)

	ids, _, _, err := tbl.InsertRows([][]any{
		{int64(1), "same"},
		{int64(2), "same"},
		{int64(3), "same"},
	}, nil)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, _, err := tbl.DeleteRows([]page.RowID{ids[1]}, nil); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	key, _, _ := index.EncodeIndexKey(tbl.ColumnMeta()[1].KeyMeta(), "same")
	got, err := tbl.IndexTree("idx_tag").LookupAll(key)
	if err != nil {
		t.Fatalf("LookupAll: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("LookupAll = %v, want 2 remaining entries", got)
	}
	for _, id := range got {
		if id == ids[1] {
			t.Fatalf("deleted RowID %v still present in index", ids[1])
		}
	}
}
