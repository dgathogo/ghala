package table

import (
	"bytes"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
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
