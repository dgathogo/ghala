package index

import (
	"bytes"
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for CompositePrefixBoundsValues, the multi-component
// generalisation of CompositePrefixBounds: the range [lo, hi) selects exactly
// the composite keys whose leading components encode to the given values, for
// one or more leading components.

func TestCompositePrefixBoundsValues_SingleComponentMatchesLegacy(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	lead, _, err := EncodeIndexKey(text, "a")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	wantLo, wantHi := CompositePrefixBounds(lead)
	lo, hi, ok, err := CompositePrefixBoundsValues([]KeyMeta{text}, []any{"a"})
	if err != nil || !ok {
		t.Fatalf("bounds: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(lo, wantLo) || !bytes.Equal(hi, wantHi) {
		t.Fatalf("single-component bounds [%X,%X) != legacy [%X,%X)", lo, hi, wantLo, wantHi)
	}
}

func TestCompositePrefixBoundsValues_MultiComponent(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	metas := []KeyMeta{text, text}

	lo, hi, ok, err := CompositePrefixBoundsValues(metas, []any{"a", "b"})
	if err != nil || !ok {
		t.Fatalf("bounds: ok=%v err=%v", ok, err)
	}
	// Prefix "\x01a\0\0" + "\x01b\0\0"; hi is the same with the final 0x00 bumped to 0x01.
	wantLo := []byte{0x01, 'a', 0x00, 0x00, 0x01, 'b', 0x00, 0x00}
	wantHi := []byte{0x01, 'a', 0x00, 0x00, 0x01, 'b', 0x00, 0x01}
	if !bytes.Equal(lo, wantLo) || !bytes.Equal(hi, wantHi) {
		t.Fatalf("bounds [%X,%X) want [%X,%X)", lo, hi, wantLo, wantHi)
	}

	// Keys with the prefix (plus any third component) are in range; keys with a
	// different first or second component are out.
	triple := []KeyMeta{text, text, text}
	inRange := [][]any{{"a", "b", "x"}, {"a", "b", ""}, {"a", "b", "\x00"}}
	for _, tup := range inRange {
		k, ok, err := EncodeCompositeIndexKey(triple, tup)
		if err != nil || !ok {
			t.Fatalf("encode %v: ok=%v err=%v", tup, ok, err)
		}
		if bytes.Compare(k, lo) < 0 || bytes.Compare(k, hi) >= 0 {
			t.Fatalf("key %v = %X not in [%X, %X)", tup, k, lo, hi)
		}
	}
	outOfRange := [][]any{
		{"a", "c", "x"},
		{"a\x00", "b", "x"},
		{"ab", "b", "x"},
		{"b", "b", "x"},
		{"a", "b\x00", "x"},
	}
	for _, tup := range outOfRange {
		k, ok, err := EncodeCompositeIndexKey(triple, tup)
		if err != nil || !ok {
			t.Fatalf("encode %v: ok=%v err=%v", tup, ok, err)
		}
		if bytes.Compare(k, lo) >= 0 && bytes.Compare(k, hi) < 0 {
			t.Fatalf("key %v = %X unexpectedly in [%X, %X)", tup, k, lo, hi)
		}
	}
}

func TestCompositePrefixBoundsValues_NullExcludes(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	_, _, ok, err := CompositePrefixBoundsValues([]KeyMeta{text, text}, []any{"a", nil})
	if err != nil || ok {
		t.Fatalf("NULL component: ok=%v err=%v, want ok=false err=nil", ok, err)
	}
}

func TestCompositePrefixBoundsValues_ArityMismatch(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	_, _, _, err := CompositePrefixBoundsValues([]KeyMeta{text, text}, []any{"a"})
	if !errors.Is(err, ErrUnsupportedIndexType) {
		t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
	}
	if _, _, _, err := CompositePrefixBoundsValues(nil, nil); !errors.Is(err, ErrUnsupportedIndexType) {
		t.Fatalf("empty metas: expected ErrUnsupportedIndexType, got %v", err)
	}
}
