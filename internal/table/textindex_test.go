package table

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract: TextTrigrams lowercases, emits every distinct 3-byte window, and
// yields nothing for a string shorter than 3 bytes. The trigram key embeds the
// RowID so entries are unique and deletable surgically.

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

func TestTextIndexKey_EmbedsRowID(t *testing.T) {
	tri := [3]byte{'a', 'b', 'c'}
	k1 := textIndexKey(tri, page.NewRowID(7, 1))
	k2 := textIndexKey(tri, page.NewRowID(7, 2))
	if len(k1) != 3+page.RowIDSize {
		t.Fatalf("key length = %d, want %d", len(k1), 3+page.RowIDSize)
	}
	if string(k1[:3]) != "abc" {
		t.Fatalf("key prefix = %q, want abc", k1[:3])
	}
	if string(k1) == string(k2) {
		t.Fatal("keys for distinct RowIDs must differ")
	}
}
