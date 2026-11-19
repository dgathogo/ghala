package index

import (
	"bytes"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the buffer-appending encoder and lookup variants: each
// produces exactly the bytes/rows its allocating sibling does, and appends to
// (rather than overwrites) the caller's buffer so a repeated caller reuses one
// slice.

// TestEncodeIndexKeyInto_MatchesEncodeIndexKey pins that the buffer-appending
// encoder produces exactly the bytes the allocating encoder does, for every
// supported type and for the NULL case.
func TestEncodeIndexKeyInto_MatchesEncodeIndexKey(t *testing.T) {
	uuidVal := encoding.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	cases := []struct {
		name string
		meta KeyMeta
		val  any
	}{
		{"int", KeyMeta{TypeID: encoding.TypeInt}, int64(-7)},
		{"double", KeyMeta{TypeID: encoding.TypeDouble}, 1.5},
		{"varchar", KeyMeta{TypeID: encoding.TypeVarchar}, "hello"},
		{"bool true", KeyMeta{TypeID: encoding.TypeBoolean}, true},
		{"bool false", KeyMeta{TypeID: encoding.TypeBoolean}, false},
		{"uuid", KeyMeta{TypeID: encoding.TypeUUID}, uuidVal},
		{"timestamptz", KeyMeta{TypeID: encoding.TypeTimestampTZ}, encoding.TimestampTZ{Nanos: 42}},
		{"jsonb", KeyMeta{TypeID: encoding.TypeJSONB}, []byte{1, 2}},
		{"blob", KeyMeta{TypeID: encoding.TypeBlob}, []byte{0x00, 0xff}},
		{"enum", KeyMeta{TypeID: 100}, encoding.EnumValue{TypeID: 100, Value: 1}},
		{"null", KeyMeta{TypeID: encoding.TypeInt}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantOK, wantErr := EncodeIndexKey(tc.meta, tc.val)
			got, gotOK, gotErr := EncodeIndexKeyInto(nil, tc.meta, tc.val)
			if (wantErr != nil) != (gotErr != nil) {
				t.Fatalf("error mismatch: got %v want %v", gotErr, wantErr)
			}
			if gotOK != wantOK {
				t.Fatalf("ok mismatch: got %v want %v", gotOK, wantOK)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("key mismatch: got %X want %X", got, want)
			}
		})
	}
}

// TestEncodeIndexKeyInto_AppendsToDst pins that the encoder appends rather than
// overwrites, so a caller can accumulate keys in one buffer.
func TestEncodeIndexKeyInto_AppendsToDst(t *testing.T) {
	meta := KeyMeta{TypeID: encoding.TypeInt}
	first, _, _ := EncodeIndexKey(meta, int64(1))
	second, _, _ := EncodeIndexKey(meta, int64(2))

	buf, _, err := EncodeIndexKeyInto(nil, meta, int64(1))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	buf, _, err = EncodeIndexKeyInto(buf, meta, int64(2))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	want := append(append([]byte(nil), first...), second...)
	if !bytes.Equal(buf, want) {
		t.Fatalf("appended key = %X, want %X", buf, want)
	}
}

// TestEncodeCompositeIndexKeyInto_MatchesEncodeCompositeIndexKey pins the
// composite encoder's buffer-appending form against the allocating form.
func TestEncodeCompositeIndexKeyInto_MatchesEncodeCompositeIndexKey(t *testing.T) {
	metas := []KeyMeta{
		{TypeID: encoding.TypeInt},
		{TypeID: encoding.TypeVarchar},
	}
	vals := []any{int64(7), "abc"}

	want, wantOK, wantErr := EncodeCompositeIndexKey(metas, vals)
	got, gotOK, gotErr := EncodeCompositeIndexKeyInto(nil, metas, vals)
	if wantErr != nil || gotErr != nil {
		t.Fatalf("errors: got %v want %v", gotErr, wantErr)
	}
	if gotOK != wantOK || !bytes.Equal(got, want) {
		t.Fatalf("composite key mismatch: got %X ok=%v want %X ok=%v", got, gotOK, want, wantOK)
	}
}

// TestCompositePrefixBoundsValuesInto_MatchesCompositePrefixBoundsValues pins
// the buffer-writing prefix bounds against the allocating form.
func TestCompositePrefixBoundsValuesInto_MatchesCompositePrefixBoundsValues(t *testing.T) {
	metas := []KeyMeta{
		{TypeID: encoding.TypeInt},
		{TypeID: encoding.TypeVarchar},
	}
	vals := []any{int64(7), "abc"}

	wantLo, wantHi, wantOK, wantErr := CompositePrefixBoundsValues(metas, vals)
	gotLo, gotHi, gotOK, gotErr := CompositePrefixBoundsValuesInto(nil, nil, metas, vals)
	if wantErr != nil || gotErr != nil {
		t.Fatalf("errors: got %v want %v", gotErr, wantErr)
	}
	if gotOK != wantOK || !bytes.Equal(gotLo, wantLo) || !bytes.Equal(gotHi, wantHi) {
		t.Fatalf("prefix bounds mismatch: got (%X, %X) ok=%v want (%X, %X) ok=%v",
			gotLo, gotHi, gotOK, wantLo, wantHi, wantOK)
	}
}

// TestLookupRangeInto_ReusesBuffer pins that a repeated range probe reuses the
// caller's slice rather than allocating per probe.
func TestLookupRangeInto_ReusesBuffer(t *testing.T) {
	var nextID uint32 = 4000
	tree := newTestIndexTree(t, &nextID)
	for i := range int64(100) {
		if err := tree.Insert(wideKey(i), page.RowID(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	first, err := tree.LookupRangeInto(nil, wideKey(10), wideKey(20), true, true)
	if err != nil {
		t.Fatalf("LookupRangeInto: %v", err)
	}
	if len(first) != 11 {
		t.Fatalf("rows = %d, want 11", len(first))
	}

	second, err := tree.LookupRangeInto(first, wideKey(30), wideKey(35), true, true)
	if err != nil {
		t.Fatalf("LookupRangeInto: %v", err)
	}
	if &second[0] != &first[0] {
		t.Fatal("LookupRangeInto did not reuse the caller's buffer")
	}
	if len(second) != 6 {
		t.Fatalf("rows = %d, want 6", len(second))
	}
}
