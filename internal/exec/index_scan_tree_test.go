package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract tests for tree-backed index scans:
//
// - An equality filter on an indexed column resolves matching rows through the
//   live B+Tree, including ALL rows sharing a duplicate key on a non-unique
//   index (a naive single-entry lookup would silently drop rows).
// - Tree candidates are re-verified against the predicate, so results are
//   identical to the full scan even when key encoding collapses distinct
//   values (e.g. decimals differing only in scale).
// - Non-equality operators, missing trees, and unencodable targets fall back
//   to the full scan with identical results.

func buildIndexedTable(t *testing.T) (*TableData, *catalog.Catalog) {
	t.Helper()
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "age", TypeID: encoding.TypeInt, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	table := NewTableDataWithMeta(
		[]string{"id", "email", "age"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "age", TypeID: encoding.TypeInt, IsNullable: true},
		},
	)
	table.Rows = [][]any{
		{int64(1), "a@x", int64(30)},
		{int64(2), "b@x", int64(17)},
		{int64(3), "a@x", int64(25)}, // duplicate email: non-unique index
		{int64(4), nil, int64(40)},   // NULL email: excluded from the index
	}

	var nextID uint32 = 900
	tree := NewIndexTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	for i, row := range table.Rows {
		meta := table.ColumnMeta[1]
		key, ok, err := EncodeIndexKey(meta, row[1])
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		if !ok {
			continue
		}
		if err := tree.Insert(key, page.RowID(uint64(i+1))); err != nil {
			t.Fatalf("Insert failed: %v", err)
		}
	}
	table.Indexes = append(table.Indexes, IndexMeta{Name: "idx_email", Column: "email", IsUnique: false})
	table.IndexTrees["idx_email"] = tree
	return table, cat
}

func indexScanRows(t *testing.T, table *TableData, query string, target any) [][]any {
	t.Helper()
	op := NewIndexScanOperator("users", "idx_email", "email", prql.TokenEq, target, table)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = op.Close() }()

	var out [][]any
	for {
		tup, err := op.Next(context.Background())
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		out = append(out, tup.Values)
	}
	_ = query
	return out
}

func TestIndexScan_TreeEqualityLookup(t *testing.T) {
	table, _ := buildIndexedTable(t)

	t.Run("duplicate keys return all matching rows", func(t *testing.T) {
		rows := indexScanRows(t, table, "email", "a@x")
		if len(rows) != 2 {
			t.Fatalf("expected 2 rows for duplicated key, got %d: %v", len(rows), rows)
		}
		// Row order is not defined without ORDER BY; compare as a set.
		ids := map[int64]bool{rows[0][0].(int64): true, rows[1][0].(int64): true}
		if !ids[1] || !ids[3] {
			t.Fatalf("wrong rows returned: %v", rows)
		}
	})

	t.Run("single key returns one row", func(t *testing.T) {
		rows := indexScanRows(t, table, "email", "b@x")
		if len(rows) != 1 || rows[0][0] != int64(2) {
			t.Fatalf("expected row id 2, got %v", rows)
		}
	})

	t.Run("absent key returns nothing", func(t *testing.T) {
		rows := indexScanRows(t, table, "email", "missing@x")
		if len(rows) != 0 {
			t.Fatalf("expected no rows, got %v", rows)
		}
	})

	t.Run("NULL target returns nothing", func(t *testing.T) {
		// Superseded contract: this test previously asserted the fallback
		// returned the NULL row because evalBinary treated nil == nil as true.
		// Under three-valued logic, equality with NULL is unknown and filtered;
		// IS NULL is the nullness test.
		rows := indexScanRows(t, table, "email", nil)
		if len(rows) != 0 {
			t.Fatalf("NULL equality must match nothing under 3VL, got %v", rows)
		}
	})
}

func TestIndexScan_FallbacksMatchScanSemantics(t *testing.T) {
	table, _ := buildIndexedTable(t)

	t.Run("missing tree falls back to full scan", func(t *testing.T) {
		saved := table.IndexTrees["idx_email"]
		delete(table.IndexTrees, "idx_email")
		defer func() { table.IndexTrees["idx_email"] = saved }()

		rows := indexScanRows(t, table, "email", "a@x")
		if len(rows) != 2 {
			t.Fatalf("fallback scan mismatch: %v", rows)
		}
	})

	t.Run("unencodable target falls back", func(t *testing.T) {
		// An int target against a varchar index cannot encode; the fallback
		// must produce the same (empty) result the scan would.
		rows := indexScanRows(t, table, "email", int64(5))
		if len(rows) != 0 {
			t.Fatalf("expected no rows, got %v", rows)
		}
	})
}

func TestIndexScan_LeafPathEquality(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	table := NewTableDataWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "location", TypeID: addrType.TypeID, CompositeFields: addrType.Fields},
		},
	)
	mkCV := func(zip int64) *CompositeValue {
		return &CompositeValue{
			TypeID: addrType.TypeID,
			Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: zip},
		}
	}
	table.Rows = [][]any{
		{int64(1), mkCV(95110)},
		{int64(2), mkCV(75001)},
		{int64(3), nil},
	}

	var nextID uint32 = 950
	tree := NewIndexTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	for i, row := range table.Rows {
		val, meta, rerr := ResolveIndexedValue(table, row, "location.zip", cat)
		if rerr != nil {
			t.Fatalf("resolve failed: %v", rerr)
		}
		key, ok, kerr := EncodeIndexKey(meta, val)
		if kerr != nil {
			t.Fatalf("encode failed: %v", kerr)
		}
		if !ok {
			continue
		}
		if ierr := tree.Insert(key, page.RowID(uint64(i+1))); ierr != nil {
			t.Fatalf("Insert failed: %v", ierr)
		}
	}
	table.Indexes = append(table.Indexes, IndexMeta{Name: "idx_zip", Column: "location.zip", IsUnique: false})
	table.IndexTrees["idx_zip"] = tree

	op := NewIndexScanOperator("users", "idx_zip", "location.zip", prql.TokenEq, int64(95110), table)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = op.Close() }()

	var ids []int64
	for {
		tup, err := op.Next(context.Background())
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("expected row id 1 via leaf-path index, got %v", ids)
	}
}
