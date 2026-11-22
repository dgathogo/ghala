package index

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for the composite NULL-component sentinel: a NULL component is
// encoded as a distinct marker so the row is still indexed under its leading
// columns — a leading-prefix probe must find a row whose trailing indexed column
// is NULL — while ok stays false so probes and uniqueness checks skip it.

func TestEncodeCompositeIndexKey_NullComponentProducesKey(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	intMeta := KeyMeta{TypeID: encoding.TypeInt}
	cases := []struct {
		name  string
		metas []KeyMeta
		vals  []any
	}{
		{"trailing null", []KeyMeta{text, text}, []any{"a", nil}},
		{"leading null", []KeyMeta{text, text}, []any{nil, "b"}},
		{"middle null", []KeyMeta{text, intMeta, text}, []any{"a", nil, "c"}},
		{"all null", []KeyMeta{text, text}, []any{nil, nil}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, ok, err := EncodeCompositeIndexKey(tc.metas, tc.vals)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if ok {
				t.Fatal("a NULL component must report ok=false")
			}
			if len(key) == 0 {
				t.Fatal("a NULL component must still produce a key")
			}
			got, _, err := DecodeCompositeComponentsInto(nil, tc.metas, key, nil)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !reflect.DeepEqual(got, tc.vals) {
				t.Fatalf("round trip: got %#v want %#v", got, tc.vals)
			}
		})
	}
}

func TestCompositePrefixBounds_IncludesNullTrailing(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	lead, _, err := EncodeIndexKey(text, "a")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	lo, hi := CompositePrefixBounds(lead)
	k, _, err := EncodeCompositeIndexKey([]KeyMeta{text, text}, []any{"a", nil})
	if err != nil {
		t.Fatalf("encode null: %v", err)
	}
	if bytes.Compare(k, lo) < 0 || bytes.Compare(k, hi) >= 0 {
		t.Fatalf("NULL-trailing key %X not in prefix range [%X, %X)", k, lo, hi)
	}
}

func TestEncodeCompositeIndexKey_NullOrdering(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	metas := []KeyMeta{text, text}
	// (leading, trailing) in expected byte order: NULL sorts between the empty
	// string and any non-empty value, and a leading column still dominates.
	tuples := [][]any{
		{"", ""},
		{"a", ""},
		{"a", nil},
		{"a", "b"},
		{"b", nil},
	}
	encoded := make([][]byte, len(tuples))
	for i, tup := range tuples {
		k, _, err := EncodeCompositeIndexKey(metas, tup)
		if err != nil {
			t.Fatalf("encode %v: %v", tup, err)
		}
		encoded[i] = k
	}
	for i := 1; i < len(encoded); i++ {
		if bytes.Compare(encoded[i-1], encoded[i]) >= 0 {
			t.Fatalf(
				"order mismatch: %v (%X) !< %v (%X)",
				tuples[i-1], encoded[i-1], tuples[i], encoded[i],
			)
		}
	}
}
