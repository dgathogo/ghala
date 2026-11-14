package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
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

func buildIndexedTable(t *testing.T) (*table.Table, *catalog.Catalog) {
	t.Helper()
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "age", TypeID: encoding.TypeInt, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	tbl := newSeededTable(t,
		[]string{"id", "email", "age"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "age", TypeID: encoding.TypeInt, IsNullable: true},
		},
		[][]any{
			{int64(1), "a@x", int64(30)},
			{int64(2), "b@x", int64(17)},
			{int64(3), "a@x", int64(25)}, // duplicate email: non-unique index
			{int64(4), nil, int64(40)},   // NULL email: excluded from the index
		},
	)

	var nextID uint32 = 900
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	for _, row := range rows {
		meta := tbl.ColumnMeta()[1]
		key, ok, err := index.EncodeIndexKey(meta.KeyMeta(), row.Values[1])
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		if !ok {
			continue
		}
		if err := tree.Insert(key, row.RowID); err != nil {
			t.Fatalf("Insert failed: %v", err)
		}
	}
	tbl.RegisterIndex(
		table.IndexMeta{Name: "idx_email", Columns: []string{"email"}, IsUnique: false},
		tree,
	)
	return tbl, cat
}

func indexScanRows(t *testing.T, tbl *table.Table, query string, target any) [][]any {
	t.Helper()
	op := NewIndexScanOperator(
		"users", "idx_email",
		&prql.ColumnRef{Index: 1, Name: "email", Type: prql.TypeText},
		token.TokenEq, target, tbl,
	)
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
		out = append(out, tup.Clone().Values)
	}
	_ = query
	return out
}

func TestIndexScan_TreeEqualityLookup(t *testing.T) {
	tbl, _ := buildIndexedTable(t)

	t.Run("duplicate keys return all matching rows", func(t *testing.T) {
		rows := indexScanRows(t, tbl, "email", "a@x")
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
		rows := indexScanRows(t, tbl, "email", "b@x")
		if len(rows) != 1 || rows[0][0] != int64(2) {
			t.Fatalf("expected row id 2, got %v", rows)
		}
	})

	t.Run("absent key returns nothing", func(t *testing.T) {
		rows := indexScanRows(t, tbl, "email", "missing@x")
		if len(rows) != 0 {
			t.Fatalf("expected no rows, got %v", rows)
		}
	})

	t.Run("NULL target returns nothing", func(t *testing.T) {
		// SQL semantics: equality with NULL is unknown and filtered. IS NULL is
		// the nullness test.
		rows := indexScanRows(t, tbl, "email", nil)
		if len(rows) != 0 {
			t.Fatalf("NULL equality must match nothing, got %v", rows)
		}
	})
}

func TestIndexScan_FallbacksMatchScanSemantics(t *testing.T) {
	tbl, _ := buildIndexedTable(t)

	t.Run("missing tree falls back to full scan", func(t *testing.T) {
		saved := tbl.IndexTree("idx_email")
		// Declared but not loaded: lookups miss the tree and fall back.
		meta := table.IndexMeta{Name: "idx_email", Columns: []string{"email"}, IsUnique: false}
		tbl.RegisterIndex(meta, nil)
		defer func() { tbl.RegisterIndex(meta, saved) }()

		rows := indexScanRows(t, tbl, "email", "a@x")
		if len(rows) != 2 {
			t.Fatalf("fallback scan mismatch: %v", rows)
		}
	})

	t.Run("unencodable target falls back", func(t *testing.T) {
		// An int target against a varchar index cannot encode; the fallback
		// must produce the same (empty) result the scan would.
		rows := indexScanRows(t, tbl, "email", int64(5))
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

	mkCV := func(zip int64) *composite.Record {
		return &composite.Record{
			TypeID: addrType.TypeID,
			Fields: map[catalog.FieldID]any{addrType.Fields[0].ID: zip},
		}
	}
	tbl := newSeededTable(t,
		[]string{"id", "location"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "location", TypeID: addrType.TypeID, CompositeFields: addrType.Fields},
		},
		[][]any{
			{int64(1), mkCV(95110)},
			{int64(2), mkCV(75001)},
			{int64(3), nil},
		},
	)

	var nextID uint32 = 950
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	for _, row := range rows {
		val, meta, rerr := tbl.ResolveIndexedValue(row.Values, "location.zip", cat)
		if rerr != nil {
			t.Fatalf("resolve failed: %v", rerr)
		}
		key, ok, kerr := index.EncodeIndexKey(meta.KeyMeta(), val)
		if kerr != nil {
			t.Fatalf("encode failed: %v", kerr)
		}
		if !ok {
			continue
		}
		if ierr := tree.Insert(key, row.RowID); ierr != nil {
			t.Fatalf("Insert failed: %v", ierr)
		}
	}
	tbl.RegisterIndex(
		table.IndexMeta{Name: "idx_zip", Columns: []string{"location.zip"}, IsUnique: false},
		tree,
	)

	op := NewIndexScanOperator(
		"users",
		"idx_zip",
		&prql.ColumnRef{
			Index: 1,
			Name:  "location.zip",
			Path:  []int{int(addrType.Fields[0].ID)},
			Type:  prql.TypeInt,
		},
		token.TokenEq,
		int64(95110),
		tbl,
	)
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

// Contract: rows inserted while an index already exists are maintained in the
// tree under the row's stable physical RowID, so an equality filter resolves the
// inserted row through the tree — not just rows present at index build time.
func TestIndexScan_ResolveRowsInsertedAfterIndexCreation(t *testing.T) {
	tbl := newTestTable(t,
		[]string{"tag"},
		[]table.ColumnMeta{{Name: "tag", TypeID: encoding.TypeVarchar}},
	)
	tbl.RegisterIndex(
		table.IndexMeta{Name: "idx_tag", Columns: []string{"tag"}, IsUnique: false},
		index.NewTree(0, nil),
	)

	seed := make([][]any, 3)
	for i := range seed {
		seed[i] = []any{fmt.Sprintf("v%d", i+1)}
	}
	if _, _, _, err := tbl.InsertRows(seed, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	// The tree must hold every inserted key under the row's physical RowID.
	tree := tbl.IndexTree("idx_tag")
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	for i, row := range rows {
		key, _, err := index.EncodeIndexKey(
			tbl.ColumnMeta()[0].KeyMeta(),
			"v"+string(rune('0'+i+1)),
		)
		if err != nil {
			t.Fatalf("encode key %d failed: %v", i, err)
		}
		ids, err := tree.LookupAll(key)
		if err != nil {
			t.Fatalf("lookup key %d failed: %v", i, err)
		}
		if len(ids) != 1 || ids[0] != row.RowID {
			t.Fatalf("key v%d maps to %v, want %v", i+1, ids, row.RowID)
		}
	}

	// And the tree-backed equality scan must return the inserted row.
	op := NewIndexScanOperator(
		"t", "idx_tag",
		&prql.ColumnRef{Index: 0, Name: "tag", Type: prql.TypeText},
		token.TokenEq, "v2", tbl,
	)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = op.Close() }()
	tup, err := op.Next(context.Background())
	if err != nil {
		t.Fatalf("tree lookup lost the inserted row: %v", err)
	}
	if tup.Values[0] != "v2" {
		t.Fatalf("tree lookup returned %v, want [v2]", tup.Values)
	}
	if _, err := op.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after single match, got %v", err)
	}
}

// Contract: range predicates on an indexed column resolve through the tree —
// the operator dispatches >, >=, <, <= to range scans over the encoded key
// with the matching bound inclusivity, and candidates are re-verified against
// the original predicate. Non-range, non-equality operators still fall back
// to the full scan.
func TestIndexScan_RangeOpsResolveThroughTree(t *testing.T) {
	tbl := newTestTable(t,
		[]string{"age"},
		[]table.ColumnMeta{{Name: "age", TypeID: encoding.TypeInt}},
	)
	tbl.RegisterIndex(
		table.IndexMeta{Name: "idx_age", Columns: []string{"age"}, IsUnique: false},
		index.NewTree(0, nil),
	)

	ages := []int64{10, 20, 30, 30, 40, 50}
	rows := make([][]any, len(ages))
	for i, age := range ages {
		rows[i] = []any{age}
	}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	cases := []struct {
		name string
		op   token.Type
		want []int64 // expected ages in row order
	}{
		{"strictly above", token.TokenGt, []int64{40, 50}},
		{"at or above", token.TokenGte, []int64{30, 30, 40, 50}},
		{"strictly below", token.TokenLt, []int64{10, 20}},
		{"at or below", token.TokenLte, []int64{10, 20, 30, 30}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := NewIndexScanOperator(
				"t", "idx_age",
				&prql.ColumnRef{Index: 0, Name: "age", Type: prql.TypeInt},
				tc.op, int64(30), tbl,
			)
			op.resolveMeta()
			handled, err := op.tryTreeLookup()
			if err != nil {
				t.Fatalf("tryTreeLookup failed: %v", err)
			}
			if !handled {
				t.Fatalf("%s on an indexed column fell back to the full scan", tc.name)
			}
			// The tree proposes candidates; the operator decodes them lazily.
			// Decode here so the test can compare the matching set.
			got := make([]int64, 0, len(op.rowIDs))
			for _, rowID := range op.rowIDs {
				row, rerr := tbl.RowAt(rowID)
				if rerr != nil {
					t.Fatalf("RowAt failed: %v", rerr)
				}
				got = append(got, row[0].(int64))
			}
			if len(got) != len(tc.want) {
				t.Fatalf("%s returned %v, want %v", tc.name, got, tc.want)
			}
			for j := range tc.want {
				if got[j] != tc.want[j] {
					t.Fatalf("%s returned %v, want %v", tc.name, got, tc.want)
				}
			}
		})
	}

	// Operators the tree cannot serve still fall back.
	for _, tok := range []token.Type{token.TokenNeq} {
		op := NewIndexScanOperator(
			"t", "idx_age",
			&prql.ColumnRef{Index: 0, Name: "age", Type: prql.TypeInt},
			tok, int64(30), tbl,
		)
		op.resolveMeta()
		handled, err := op.tryTreeLookup()
		if err != nil {
			t.Fatalf("tryTreeLookup failed: %v", err)
		}
		if handled {
			t.Fatalf("token %v was served by the tree", tok)
		}
	}
}
