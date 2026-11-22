package index

import (
	"errors"
	"reflect"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for the index key decoders that reverse the encoders, so a
// key-covered probe can read a column's value from the index key bytes instead
// of decoding the base row:
//
// - DecodeIndexKey reverses EncodeIndexKey for every supported type.
// - DecodeCompositeComponentsInto reverses the escaped, terminated components
//   EncodeCompositeIndexKey writes, including NUL-containing and empty
//   components.
// - Both treat the key as hostile: a truncated key, a bad escape, a missing
//   terminator, or trailing bytes return a sentinel error, never a panic.

func TestDecodeIndexKey_RoundTrip(t *testing.T) {
	uuidVal := encoding.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	cases := []struct {
		name string
		meta KeyMeta
		val  any
	}{
		{"int", KeyMeta{TypeID: encoding.TypeInt}, int64(-42)},
		{"int zero", KeyMeta{TypeID: encoding.TypeInt}, int64(0)},
		{"double", KeyMeta{TypeID: encoding.TypeDouble}, 1.5},
		{"double negative", KeyMeta{TypeID: encoding.TypeDouble}, -2.25},
		{"varchar", KeyMeta{TypeID: encoding.TypeVarchar}, "hello"},
		{"varchar with nul", KeyMeta{TypeID: encoding.TypeVarchar}, "a\x00b"},
		{"varchar empty", KeyMeta{TypeID: encoding.TypeVarchar}, ""},
		{"bool true", KeyMeta{TypeID: encoding.TypeBoolean}, true},
		{"bool false", KeyMeta{TypeID: encoding.TypeBoolean}, false},
		{"uuid", KeyMeta{TypeID: encoding.TypeUUID}, uuidVal},
		{"timestamptz", KeyMeta{TypeID: encoding.TypeTimestampTZ}, encoding.TimestampTZ{Nanos: 42}},
		{"date", KeyMeta{TypeID: encoding.TypeDate}, encoding.Date{Days: -3}},
		{"time", KeyMeta{TypeID: encoding.TypeTime}, encoding.TimeOfDay{Nanos: 12345}},
		{"jsonb", KeyMeta{TypeID: encoding.TypeJSONB}, []byte{1, 2, 3}},
		{"blob", KeyMeta{TypeID: encoding.TypeBlob}, []byte{0x00, 0xff}},
		{"enum", KeyMeta{TypeID: 100}, encoding.EnumValue{TypeID: 100, Value: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, ok, err := EncodeIndexKey(tc.meta, tc.val)
			if err != nil || !ok {
				t.Fatalf("encode: ok=%v err=%v", ok, err)
			}
			got, err := DecodeIndexKey(tc.meta, key)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !reflect.DeepEqual(got, tc.val) {
				t.Fatalf("round trip: got %#v want %#v", got, tc.val)
			}
		})
	}
}

func TestDecodeIndexKey_ShortKey(t *testing.T) {
	cases := []struct {
		name string
		meta KeyMeta
		key  []byte
	}{
		{"int", KeyMeta{TypeID: encoding.TypeInt}, make([]byte, 7)},
		{"double", KeyMeta{TypeID: encoding.TypeDouble}, make([]byte, 7)},
		{"bool", KeyMeta{TypeID: encoding.TypeBoolean}, nil},
		{"uuid", KeyMeta{TypeID: encoding.TypeUUID}, make([]byte, 15)},
		{"timestamptz", KeyMeta{TypeID: encoding.TypeTimestampTZ}, make([]byte, 7)},
		{"date", KeyMeta{TypeID: encoding.TypeDate}, make([]byte, 3)},
		{"time", KeyMeta{TypeID: encoding.TypeTime}, make([]byte, 7)},
		{"enum", KeyMeta{TypeID: 100}, make([]byte, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeIndexKey(tc.meta, tc.key); !errors.Is(err, ErrInvalidKeySize) {
				t.Fatalf("expected ErrInvalidKeySize, got %v", err)
			}
		})
	}
}

func TestDecodeIndexKey_UnsupportedType(t *testing.T) {
	_, err := DecodeIndexKey(KeyMeta{TypeID: encoding.TypeComposite}, []byte{1, 2})
	if !errors.Is(err, ErrUnsupportedIndexType) {
		t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
	}
}

func TestDecodeCompositeComponentsInto_RoundTrip(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	intMeta := KeyMeta{TypeID: encoding.TypeInt}
	cases := []struct {
		name  string
		metas []KeyMeta
		vals  []any
	}{
		{"text int text", []KeyMeta{text, intMeta, text}, []any{"a\x00b", int64(-7), "z"}},
		{"empty components", []KeyMeta{text, text}, []any{"", ""}},
		{"nul components", []KeyMeta{text, text}, []any{"\x00", "\x00\x00"}},
		{"mixed types", []KeyMeta{intMeta, text, {TypeID: encoding.TypeBoolean}}, []any{int64(1), "x", true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, ok, err := EncodeCompositeIndexKey(tc.metas, tc.vals)
			if err != nil || !ok {
				t.Fatalf("encode: ok=%v err=%v", ok, err)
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

// Contract: a single trailing component — the shape a two-column index leaves
// after a leading-column probe — decodes from its escaped, terminated form.
func TestDecodeCompositeComponentsInto_SingleTrailingComponent(t *testing.T) {
	intMeta := KeyMeta{TypeID: encoding.TypeInt}
	enc, ok, err := EncodeIndexKey(intMeta, int64(9))
	if err != nil || !ok {
		t.Fatalf("encode: ok=%v err=%v", ok, err)
	}
	key := appendEscapedComponent(nil, enc)
	got, _, err := DecodeCompositeComponentsInto(nil, []KeyMeta{intMeta}, key, nil)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []any{int64(9)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip: got %#v want %#v", got, want)
	}
}

func TestDecodeCompositeComponentsInto_Corruption(t *testing.T) {
	text := KeyMeta{TypeID: encoding.TypeVarchar}
	metas := []KeyMeta{text, text}
	key, ok, err := EncodeCompositeIndexKey(metas, []any{"a", "b"})
	if err != nil || !ok {
		t.Fatalf("encode: ok=%v err=%v", ok, err)
	}
	cases := []struct {
		name string
		key  []byte
	}{
		{"truncated terminator", key[:len(key)-1]},
		{"too few components", key[:len(key)-3]},
		{"bad escape", []byte{'a', 0x00, 0x02, 0x00, 0x00, 'b', 0x00, 0x00}},
		{"trailing bytes", append(append([]byte(nil), key...), 0x7f)},
		{"empty key", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := DecodeCompositeComponentsInto(nil, metas, tc.key, nil); !errors.Is(err, ErrInvalidKeySize) {
				t.Fatalf("expected ErrInvalidKeySize, got %v", err)
			}
		})
	}
}

func TestDecodeCompositeComponentsInto_NoMetas(t *testing.T) {
	_, _, err := DecodeCompositeComponentsInto(nil, nil, []byte{0x00, 0x00}, nil)
	if !errors.Is(err, ErrUnsupportedIndexType) {
		t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
	}
}
