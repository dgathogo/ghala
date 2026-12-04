package table

import (
	"bytes"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
)

// Contract: TextTrigrams lowercases, emits every distinct 3-byte window, and
// yields nothing for a string shorter than 3 bytes. The trigram key embeds the
// column's ordinal and the RowID so entries are unique, scoped to a column, and
// deletable surgically.

func TestTextTrigrams(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want [][3]byte
	}{
		{"empty", "", nil},
		{"short", "ab", nil},
		{"exactly three", "abc", [][3]byte{{'a', 'b', 'c'}}},
		{"lowercases", "ABC", [][3]byte{{'a', 'b', 'c'}}},
		{"windows", "abcd", [][3]byte{{'a', 'b', 'c'}, {'b', 'c', 'd'}}},
		{"dedupes", "aaaa", [][3]byte{{'a', 'a', 'a'}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TextTrigrams(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("TextTrigrams(%q) = %v, want %v", tt.in, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("TextTrigrams(%q)[%d] = %v, want %v", tt.in, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestTextIndexKey_EmbedsOrdinalAndRowID(t *testing.T) {
	tri := [3]byte{'a', 'b', 'c'}
	k1 := textIndexKey(0, tri, page.NewRowID(7, 1))
	k2 := textIndexKey(0, tri, page.NewRowID(7, 2))
	if len(k1) != 1+3+page.RowIDSize {
		t.Fatalf("key length = %d, want %d", len(k1), 1+3+page.RowIDSize)
	}
	if k1[0] != 0 {
		t.Fatalf("ordinal prefix = %d, want 0", k1[0])
	}
	if string(k1[1:4]) != "abc" {
		t.Fatalf("trigram = %q, want abc", k1[1:4])
	}
	if string(k1) == string(k2) {
		t.Fatal("keys for distinct RowIDs must differ")
	}
}

// The column ordinal scopes a trigram to its column: the same trigram in two
// indexed columns yields distinct keys, so a query on one column never matches
// another column's trigrams.
func TestTextIndexKey_ScopesByColumnOrdinal(t *testing.T) {
	tri := [3]byte{'a', 'b', 'c'}
	k0 := textIndexKey(0, tri, page.NewRowID(7, 1))
	k1 := textIndexKey(1, tri, page.NewRowID(7, 1))
	if k0[0] != 0 || k1[0] != 1 {
		t.Fatalf("ordinal prefixes = %d, %d; want 0, 1", k0[0], k1[0])
	}
	if string(k0) == string(k1) {
		t.Fatal("keys for distinct column ordinals must differ")
	}
}

// TextIndexKeysForRow tags each column's trigrams with that column's ordinal,
// so a multi-column index keeps the columns' candidate sets disjoint.
func TestTextIndexKeysForRow_MultiColumn(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "title", "body"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "body", TypeID: encoding.TypeVarchar},
		},
	)
	idx := IndexMeta{Name: "idx", Columns: []string{"title", "body"}, IsText: true}
	keys, err := TextIndexKeysForRow(tbl, idx, []any{int64(1), "jazz", "blues"}, page.NewRowID(7, 1))
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	// title "jazz" -> ordinal 0; body "blues" -> ordinal 1.
	var sawTitle, sawBody bool
	for _, k := range keys {
		switch {
		case k[0] == 0 && string(k[1:4]) == "jaz":
			sawTitle = true
		case k[0] == 1 && string(k[1:4]) == "blu":
			sawBody = true
		}
	}
	if !sawTitle || !sawBody {
		t.Fatalf("keys = %v, want a title(ordinal 0) and a body(ordinal 1) trigram", keys)
	}
}

// A non-text (or NULL) column contributes no keys, so it is excluded from the
// index by contract while its siblings are still indexed.
func TestTextIndexKeysForRow_SkipsNonText(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "title", "n"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "n", TypeID: encoding.TypeInt},
		},
	)
	idx := IndexMeta{Name: "idx", Columns: []string{"title", "n"}, IsText: true}
	keys, err := TextIndexKeysForRow(tbl, idx, []any{int64(1), "jazz", int64(9)}, page.NewRowID(7, 1))
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	for _, k := range keys {
		if k[0] != 0 {
			t.Fatalf("key %v has ordinal %d, want only ordinal 0 (the text column)", k, k[0])
		}
	}
	if len(keys) == 0 {
		t.Fatal("no keys for the text column")
	}
}

func TestVisitTextIndexKeysForRow_ZeroAllocASCIIAndParity(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "title", "body"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "body", TypeID: encoding.TypeVarchar},
		},
	)
	idx := IndexMeta{Name: "idx", Columns: []string{"title", "body"}, IsText: true}
	row := []any{int64(1), "Smooth Jazz FM Radio", "classic jazz blues"}
	rowID := page.NewRowID(7, 1)

	want, err := TextIndexKeysForRow(tbl, idx, row, rowID)
	if err != nil {
		t.Fatalf("TextIndexKeysForRow: %v", err)
	}
	var got [][]byte
	if err := VisitTextIndexKeysForRow(tbl, idx, row, rowID, func(key []byte) error {
		got = append(got, append([]byte(nil), key...))
		return nil
	}); err != nil {
		t.Fatalf("VisitTextIndexKeysForRow: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("key[%d] = %x, want %x", i, got[i], want[i])
		}
	}

	allocs := testing.AllocsPerRun(200, func() {
		if verr := VisitTextIndexKeysForRow(tbl, idx, row, rowID, func([]byte) error {
			return nil
		}); verr != nil {
			t.Fatalf("VisitTextIndexKeysForRow: %v", verr)
		}
	})
	if allocs > 1 {
		t.Fatalf("VisitTextIndexKeysForRow ASCII allocs = %.1f, want <= 1", allocs)
	}
}

func TestTextIndexDiffForRow(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "title", "body"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "body", TypeID: encoding.TypeVarchar},
		},
	)
	idx := IndexMeta{Name: "idx", Columns: []string{"title", "body"}, IsText: true}
	rowID := page.NewRowID(7, 1)

	t.Run("unchanged columns return nil diff", func(t *testing.T) {
		row := []any{int64(1), "Smooth Jazz", "classic blues"}
		delK, insK, err := TextIndexDiffForRow(tbl, idx, row, row, rowID)
		if err != nil {
			t.Fatalf("diff: %v", err)
		}
		if len(delK) != 0 || len(insK) != 0 {
			t.Fatalf("got del=%d ins=%d, want 0/0", len(delK), len(insK))
		}
	})

	t.Run("case-only change yields empty trigram diff", func(t *testing.T) {
		oldRow := []any{int64(1), "Hello", "World"}
		newRow := []any{int64(1), "hello", "world"}
		delK, insK, err := TextIndexDiffForRow(tbl, idx, oldRow, newRow, rowID)
		if err != nil {
			t.Fatalf("diff: %v", err)
		}
		if len(delK) != 0 || len(insK) != 0 {
			t.Fatalf("got del=%d ins=%d, want 0/0", len(delK), len(insK))
		}
	})

	t.Run("one changed column skips unchanged sibling and diffs trigrams", func(t *testing.T) {
		oldRow := []any{int64(1), "jazz band", "smooth"}
		newRow := []any{int64(1), "jazz club", "smooth"}
		delK, insK, err := TextIndexDiffForRow(tbl, idx, oldRow, newRow, rowID)
		if err != nil {
			t.Fatalf("diff: %v", err)
		}
		// "jazz band" -> "jazz club": shared {"jaz","azz","zz "}; removed "z b"," ba","ban","and";
		// added "z c"," cl","clu","lub" (all ordinal 0).
		if len(delK) != 4 || len(insK) != 4 {
			t.Fatalf("got del=%d ins=%d, want 4/4", len(delK), len(insK))
		}
		for _, k := range delK {
			if k[0] != 0 {
				t.Fatalf("unexpected ordinal %d in delK", k[0])
			}
		}
		for _, k := range insK {
			if k[0] != 0 {
				t.Fatalf("unexpected ordinal %d in insK", k[0])
			}
		}
	})

	t.Run("null and short string transitions", func(t *testing.T) {
		// NULL -> text on col 0, text -> NULL on col 1.
		oldRow := []any{int64(1), nil, "jazz"}
		newRow := []any{int64(1), "rock", nil}
		delK, insK, err := TextIndexDiffForRow(tbl, idx, oldRow, newRow, rowID)
		if err != nil {
			t.Fatalf("diff: %v", err)
		}
		if len(delK) != 2 || len(insK) != 2 {
			t.Fatalf("got del=%d ins=%d, want 2/2", len(delK), len(insK))
		}
		if delK[0][0] != 1 || insK[0][0] != 0 {
			t.Fatalf("unexpected ordinals: del=%d ins=%d", delK[0][0], insK[0][0])
		}

		// Short string (<3 bytes) -> normal string.
		delK2, insK2, err := TextIndexDiffForRow(
			tbl, idx,
			[]any{int64(1), "ab", "ok"},
			[]any{int64(1), "abcd", "ok"},
			rowID,
		)
		if err != nil {
			t.Fatalf("short diff: %v", err)
		}
		if len(delK2) != 0 || len(insK2) != 2 {
			t.Fatalf("short diff got del=%d ins=%d, want 0/2", len(delK2), len(insK2))
		}
	})
	t.Run("long >64 trigram spill, multi-column, and Unicode key-set parity", func(t *testing.T) {
		makeUniqueText := func(prefix byte, n int) string {
			b := make([]byte, 0, n*4)
			for i := range n {
				b = append(b, prefix, byte('a'+i%26), byte('a'+(i/26)%26), '_')
			}
			return string(b)
		}
		cases := []struct {
			name           string
			oldRow, newRow []any
		}{
			{
				name:   "long >64 trigrams",
				oldRow: []any{int64(1), makeUniqueText('x', 80), makeUniqueText('y', 75)},
				newRow: []any{int64(1), makeUniqueText('x', 70) + "tail_extra", makeUniqueText('z', 72)},
			},
			{
				name:   "unicode byte-length fold Kelvin and Latin",
				oldRow: []any{int64(1), "\u212aabc_CAFÉ", "İa_world"},
				newRow: []any{int64(1), "kabc_café_plus", "i\u0307a_world"},
			},
			{
				name:   "unicode identical lower empty diff",
				oldRow: []any{int64(1), "\u212aabc CAFÉ", "HELLO"},
				newRow: []any{int64(1), "kabc café", "hello"},
			},
		}

		keySet := func(keys [][]byte) map[string]struct{} {
			m := make(map[string]struct{}, len(keys))
			for _, k := range keys {
				m[string(k)] = struct{}{}
			}
			return m
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				delK, insK, err := TextIndexDiffForRow(tbl, idx, tc.oldRow, tc.newRow, rowID)
				if err != nil {
					t.Fatalf("TextIndexDiffForRow: %v", err)
				}
				oldFull, err := TextIndexKeysForRow(tbl, idx, tc.oldRow, rowID)
				if err != nil {
					t.Fatalf("TextIndexKeysForRow old: %v", err)
				}
				newFull, err := TextIndexKeysForRow(tbl, idx, tc.newRow, rowID)
				if err != nil {
					t.Fatalf("TextIndexKeysForRow new: %v", err)
				}
				oldSet := keySet(oldFull)
				newSet := keySet(newFull)
				gotDel := keySet(delK)
				gotIns := keySet(insK)

				if len(gotDel) != len(delK) || len(gotIns) != len(insK) {
					t.Fatalf("duplicate keys emitted in diff: del=%d/%d ins=%d/%d",
						len(gotDel), len(delK), len(gotIns), len(insK))
				}
				wantDel := make(map[string]struct{})
				for k := range oldSet {
					if _, ok := newSet[k]; !ok {
						wantDel[k] = struct{}{}
					}
				}
				wantIns := make(map[string]struct{})
				for k := range newSet {
					if _, ok := oldSet[k]; !ok {
						wantIns[k] = struct{}{}
					}
				}
				if len(gotDel) != len(wantDel) || len(gotIns) != len(wantIns) {
					t.Fatalf("diff size mismatch: del=%d/%d ins=%d/%d",
						len(gotDel), len(wantDel), len(gotIns), len(wantIns))
				}
				for k := range wantDel {
					if _, ok := gotDel[k]; !ok {
						t.Fatalf("missing delete key %x", k)
					}
				}
				for k := range wantIns {
					if _, ok := gotIns[k]; !ok {
						t.Fatalf("missing insert key %x", k)
					}
				}
			})
		}
	})
}

func TestUpdateRows_TextIndexDiffingPreservesIndexIntegrity(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "title", "body", "count"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "body", TypeID: encoding.TypeVarchar},
			{Name: "count", TypeID: encoding.TypeInt},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(11)
	alloc := func() (uint32, error) {
		id := next
		next++
		return id, nil
	}
	tbl.SetHeapAllocator(alloc)
	tree := index.NewTree(1, alloc)
	tbl.RegisterIndex(IndexMeta{Name: "fts", Columns: []string{"title", "body"}, IsText: true}, tree)

	cat := catalog.NewCatalog()
	rowIDs, _, _, err := tbl.InsertRows([][]any{
		{int64(1), "midnight jazz", "radio stream", int64(10)},
		{int64(2), "morning news", "world headlines", int64(20)},
	}, cat)
	if err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	// 1. Non-text column update -> text tree untouched (clear dirty first).
	tree.ClearDirty()
	if _, _, err := tbl.UpdateRows([]CellUpdate{
		{RowID: rowIDs[0], ColIdx: 3, NewVal: int64(11)},
	}, cat); err != nil {
		t.Fatalf("UpdateRows non-text: %v", err)
	}
	if dirty := tree.DirtyPageIDs(); len(dirty) != 0 {
		t.Fatalf("non-text update dirtied text tree pages: %v", dirty)
	}

	// 2. Same-value text update WITH changed int column -> enters TextIndexDiffForRow
	// on non-noop path while leaving text tree completely untouched.
	touched, _, err := tbl.UpdateRows([]CellUpdate{
		{RowID: rowIDs[0], ColIdx: 1, NewVal: "midnight jazz"},
		{RowID: rowIDs[0], ColIdx: 3, NewVal: int64(12)},
	}, cat)
	if err != nil {
		t.Fatalf("UpdateRows identical text: %v", err)
	}
	if len(touched) == 0 {
		t.Fatal("expected non-noop update when int column changed")
	}
	if dirty := tree.DirtyPageIDs(); len(dirty) != 0 {
		t.Fatalf("identical text update dirtied text tree pages: %v", dirty)
	}

	// 3. Standalone case-only edit -> non-noop heap write with empty text diff (0 dirty pages).
	touched, _, err = tbl.UpdateRows([]CellUpdate{
		{RowID: rowIDs[1], ColIdx: 2, NewVal: "World Headlines"},
	}, cat)
	if err != nil {
		t.Fatalf("UpdateRows case-only: %v", err)
	}
	if len(touched) == 0 {
		t.Fatal("expected non-noop update on case-only edit")
	}
	if dirty := tree.DirtyPageIDs(); len(dirty) != 0 {
		t.Fatalf("case-only text update dirtied text tree pages: %v", dirty)
	}

	// 4. Partial text edit on row 1.
	if _, _, err := tbl.UpdateRows([]CellUpdate{
		{RowID: rowIDs[0], ColIdx: 1, NewVal: "midnight blues"},
	}, cat); err != nil {
		t.Fatalf("UpdateRows partial text: %v", err)
	}

	if err := tbl.VerifyIndexes(cat); err != nil {
		t.Fatalf("VerifyIndexes after diffed updates: %v", err)
	}
}

func TestTextIndexKey_BigEndianRowIDOrder(t *testing.T) {
	tri := [3]byte{'a', 'b', 'c'}
	rids := []page.RowID{
		page.NewRowID(1, 0),
		page.NewRowID(1, 255),
		page.NewRowID(1, 256),
		page.NewRowID(2, 0),
		page.NewRowID(255, 65535),
		page.NewRowID(256, 0),
	}
	for i := 1; i < len(rids); i++ {
		if rids[i-1] >= rids[i] {
			t.Fatalf("test fixture RowIDs not strictly ascending at %d: %v >= %v", i, rids[i-1], rids[i])
		}
		kPrev := textIndexKey(0, tri, rids[i-1])
		kCurr := textIndexKey(0, tri, rids[i])
		if bytes.Compare(kPrev, kCurr) >= 0 {
			t.Fatalf(
				"expected bytes.Compare(key(%v), key(%v)) < 0 for big-endian RowID suffix",
				rids[i-1], rids[i],
			)
		}
	}
}
