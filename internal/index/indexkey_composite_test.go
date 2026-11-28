package index

import (
	"bytes"
	"errors"
	"sort"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for multi-column (composite) index key encoding:
//
// - A single-component tuple delegates to EncodeIndexKey, so single-column
//   indexes keep their exact encoding.
// - The escaped, terminated concatenation is unambiguous: distinct tuples never
//   collide, even when components are variable-length or contain NUL bytes.
// - The encoding is order-preserving: encoded tuples sort like the tuples.
// - A NULL component excludes the whole row (ok=false).

func TestEncodeCompositeIndexKey_SingleColumnDelegates(t *testing.T) {
	meta := KeyMeta{Name: "v", TypeID: encoding.TypeInt}
	want, _, err := EncodeIndexKey(meta, int64(7))
	if err != nil {
		t.Fatalf("EncodeIndexKey: %v", err)
	}
	got, ok, err := EncodeCompositeIndexKey([]KeyMeta{meta}, []any{int64(7)})
	if err != nil || !ok {
		t.Fatalf("encode failed: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("single-column composite key %X != single key %X", got, want)
	}
}

func TestEncodeCompositeIndexKey_Unambiguous(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	cases := []struct {
		name string
		a, b []any
	}{
		{"prefix split", []any{"a", "b"}, []any{"ab", ""}},
		{"nul in first", []any{"a\x00", ""}, []any{"a", "\x00"}},
		{"nul in second", []any{"a", "\x00b"}, []any{"a\x00", "b"}},
		{"empty vs nul", []any{"", "\x00"}, []any{"\x00", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ka, oka, err := EncodeCompositeIndexKey([]KeyMeta{text, text}, tc.a)
			if err != nil || !oka {
				t.Fatalf("encode a: ok=%v err=%v", oka, err)
			}
			kb, okb, err := EncodeCompositeIndexKey([]KeyMeta{text, text}, tc.b)
			if err != nil || !okb {
				t.Fatalf("encode b: ok=%v err=%v", okb, err)
			}
			if bytes.Equal(ka, kb) {
				t.Fatalf("distinct tuples collided: %v and %v both -> %X", tc.a, tc.b, ka)
			}
		})
	}
}

func TestEncodeCompositeIndexKey_OrderPreserving(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	intMeta := KeyMeta{TypeID: encoding.TypeInt}
	metas := []KeyMeta{text, intMeta}

	// tuples is already in the expected lexicographic order of (text, int).
	tuples := [][]any{
		{"", int64(0)},
		{"a", int64(1)},
		{"a", int64(2)},
		{"a", int64(10)},
		{"a\x00", int64(0)},
		{"aa", int64(0)},
		{"ab", int64(0)},
		{"b", int64(0)},
	}

	encoded := make([][]byte, len(tuples))
	for i, tup := range tuples {
		k, ok, err := EncodeCompositeIndexKey(metas, tup)
		if err != nil || !ok {
			t.Fatalf("encode %v: ok=%v err=%v", tup, ok, err)
		}
		encoded[i] = k
	}

	order := make([]int, len(tuples))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		return bytes.Compare(encoded[order[i]], encoded[order[j]]) < 0
	})
	for rank, idx := range order {
		if idx != rank {
			t.Fatalf(
				"order mismatch at rank %d: got tuple %v, want %v",
				rank,
				tuples[idx],
				tuples[rank],
			)
		}
	}
}

func TestCompositePrefixBounds(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	lead, _, err := EncodeIndexKey(text, "a")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	lo, hi := CompositePrefixBounds(lead)
	if !bytes.Equal(lo, []byte{0x01, 'a', 0x00, 0x00}) {
		t.Fatalf("lo = %X, want 01 61 00 00", lo)
	}
	if !bytes.Equal(hi, []byte{0x01, 'a', 0x00, 0x01}) {
		t.Fatalf("hi = %X, want 01 61 00 01", hi)
	}

	metas := []KeyMeta{text, text}
	inRange := [][]any{{"a", "x"}, {"a", "y"}, {"a", ""}}
	for _, tup := range inRange {
		k, ok, err := EncodeCompositeIndexKey(metas, tup)
		if err != nil || !ok {
			t.Fatalf("encode %v: ok=%v err=%v", tup, ok, err)
		}
		if bytes.Compare(k, lo) < 0 || bytes.Compare(k, hi) >= 0 {
			t.Fatalf("key %v = %X not in [%X, %X)", tup, k, lo, hi)
		}
	}
	outOfRange := [][]any{{"", "x"}, {"a\x00", "x"}, {"aa", "x"}, {"b", "x"}}
	for _, tup := range outOfRange {
		k, ok, err := EncodeCompositeIndexKey(metas, tup)
		if err != nil || !ok {
			t.Fatalf("encode %v: ok=%v err=%v", tup, ok, err)
		}
		if bytes.Compare(k, lo) >= 0 && bytes.Compare(k, hi) < 0 {
			t.Fatalf("key %v = %X unexpectedly in [%X, %X)", tup, k, lo, hi)
		}
	}
}

func TestEncodeCompositeIndexKey_NullExcludes(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	_, ok, err := EncodeCompositeIndexKey([]KeyMeta{text, text}, []any{"a", nil})
	if err != nil || ok {
		t.Fatalf("NULL component should exclude the row: ok=%v err=%v", ok, err)
	}
}

func TestEncodeCompositeIndexKey_ArityMismatch(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	_, _, err := EncodeCompositeIndexKey([]KeyMeta{text, text}, []any{"a"})
	if !errors.Is(err, ErrUnsupportedIndexType) {
		t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
	}
}
