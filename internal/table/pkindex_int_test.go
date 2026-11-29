package table

import (
	"slices"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

func TestWorkspaceSingleInt64PKLifecycle(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "name"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetPool(newTestPool(t))
	tbl.SetRootPageID(1)
	var nextID uint32 = 2
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	})
	baseIDs, _, _, err := tbl.InsertRows([][]any{
		{int64(1), "one"},
		{int64(2), "two"},
	}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	ws := NewWorkspace(nil)
	wv := ws.ViewFor("t", tbl).(*workspaceView)

	sp := ws.Savepoint()
	if _, _, _, err := wv.InsertRows([][]any{{int64(3), "three"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if id, found, err := wv.LookupPrimaryKey([]any{int64(3), "three"}); err != nil || !found || id == 0 {
		t.Fatalf("lookup staged 3 = (%v, %v, %v)", id, found, err)
	}
	if _, _, err := wv.UpdateRows([]CellUpdate{{RowID: baseIDs[0], ColIdx: 0, NewVal: int64(10)}}, nil); err != nil {
		t.Fatalf("update PK 1->10: %v", err)
	}
	if _, found, err := wv.LookupPrimaryKey([]any{int64(1), "one"}); err != nil || found {
		t.Fatalf("stale committed key 1 still found=%v err=%v", found, err)
	}
	if _, found, err := wv.LookupPrimaryKey([]any{int64(10), "one"}); err != nil || !found {
		t.Fatalf("updated key 10 missing: found=%v err=%v", found, err)
	}
	if _, _, err := wv.DeleteRows([]page.RowID{baseIDs[1]}, nil); err != nil {
		t.Fatalf("delete 2: %v", err)
	}
	if _, found, err := wv.LookupPrimaryKey([]any{int64(2), "two"}); err != nil || found {
		t.Fatalf("deleted key 2 still found=%v err=%v", found, err)
	}

	ws.RollbackTo(sp)
	if _, found, err := wv.LookupPrimaryKey([]any{int64(3), "three"}); err != nil || found {
		t.Fatalf("rolled-back key 3 still found=%v err=%v", found, err)
	}
	if id, found, err := wv.LookupPrimaryKey([]any{int64(1), "one"}); err != nil || !found || id != baseIDs[0] {
		t.Fatalf("restored key 1 = (%v, %v, %v)", id, found, err)
	}
}

func TestEncodeInsertPayloadsWideRowsContiguousArena(t *testing.T) {
	meta := []ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "body", TypeID: encoding.TypeVarchar},
	}
	big := strings.Repeat("x", 180)
	rows := [][]any{
		{int64(1), big},
		{int64(2), big},
		{int64(3), big},
	}
	payloads, err := encodeInsertPayloads(meta, rows)
	if err != nil {
		t.Fatalf("encodeInsertPayloads: %v", err)
	}
	if len(payloads) != len(rows) {
		t.Fatalf("len(payloads) = %d, want %d", len(payloads), len(rows))
	}
	schema := rowSchemaFor(meta)
	for i, p := range payloads {
		vals, _, derr := encoding.DecodeRow(p, schema)
		if derr != nil {
			t.Fatalf("DecodeRow(%d): %v", i, derr)
		}
		if !slices.Equal(vals, rows[i]) {
			t.Fatalf("row %d decoded = %v, want %v", i, vals, rows[i])
		}
	}
}

func TestEmptyStringDeleteAndNullableIndexKeyBufferReuse(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "country", "tag"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "country", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "tag", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	tbl.SetPool(newTestPool(t))
	tbl.SetRootPageID(1)
	var nextID uint32 = 2
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	})
	var nextIdx uint32 = 500
	newTree := func() *index.Tree {
		nextIdx += 100
		base := nextIdx
		return index.NewTree(base, func() (uint32, error) {
			nextIdx++
			return nextIdx, nil
		})
	}
	countryTree := newTree()
	tagTree := newTree()
	tbl.RegisterIndex(IndexMeta{Name: "idx_country", Columns: []string{"country"}}, countryTree)
	tbl.RegisterIndex(IndexMeta{Name: "idx_tag", Columns: []string{"tag"}}, tagTree)

	ids, _, _, err := tbl.InsertRows([][]any{
		{int64(1), "US", "t1"},
		{int64(2), "", nil},
	}, nil)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	// Nullable tag == nil for row 2 must NOT leak an empty key into tagTree via reused keyBuf.
	var tags []string
	if err := tagTree.LookupDistinctKeys(false, func(k []byte) error {
		tags = append(tags, string(k))
		return nil
	}); err != nil {
		t.Fatalf("LookupDistinctKeys(tag): %v", err)
	}
	if !slices.Equal(tags, []string{"t1"}) {
		t.Fatalf("tagTree distinct keys = %q, want [\"t1\"]", tags)
	}

	// Deleting row 2 (country == "") must remove "" from countryTree cleanly.
	if _, _, err := tbl.DeleteRows([]page.RowID{ids[1]}, nil); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	var countries []string
	if err := countryTree.LookupDistinctKeys(false, func(k []byte) error {
		countries = append(countries, string(k))
		return nil
	}); err != nil {
		t.Fatalf("LookupDistinctKeys(country): %v", err)
	}
	if !slices.Equal(countries, []string{"US"}) {
		t.Fatalf("countryTree distinct keys after delete = %q, want [\"US\"]", countries)
	}
}
