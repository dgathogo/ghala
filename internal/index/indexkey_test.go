package index

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for typed index key encoding:
//
// - EncodeIndexKey produces byte-comparable typed keys; NULL values are
//   excluded (ok=false); unsupported types fail loudly.
// - Memcomparable order: encoded keys sort like the values they encode.

func TestEncodeIndexKey_TypedOrdering(t *testing.T) {
	intMeta := KeyMeta{Name: "v", TypeID: encoding.TypeInt}
	doubleMeta := KeyMeta{Name: "v", TypeID: encoding.TypeDouble}
	varcharMeta := KeyMeta{Name: "v", TypeID: encoding.TypeVarchar}
	boolMeta := KeyMeta{Name: "v", TypeID: encoding.TypeBoolean}

	t.Run("int keys sort numerically", func(t *testing.T) {
		neg, _, err := EncodeIndexKey(intMeta, int64(-5))
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		zero, _, err := EncodeIndexKey(intMeta, int64(0))
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		pos, _, err := EncodeIndexKey(intMeta, int64(5))
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		if string(neg) >= string(zero) || string(zero) >= string(pos) {
			t.Fatalf("int key ordering broken: %X %X %X", neg, zero, pos)
		}
	})

	t.Run("double keys sort numerically", func(t *testing.T) {
		neg, _, err := EncodeIndexKey(doubleMeta, -2.5)
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		pos, _, err := EncodeIndexKey(doubleMeta, 2.5)
		if err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		if string(neg) >= string(pos) {
			t.Fatalf("double key ordering broken: %X %X", neg, pos)
		}
	})

	t.Run("varchar keys are raw bytes", func(t *testing.T) {
		key, ok, err := EncodeIndexKey(varcharMeta, "abc")
		if err != nil || !ok || string(key) != "abc" {
			t.Fatalf("varchar key mismatch: %q %v %v", key, ok, err)
		}
	})

	t.Run("bool keys are single bytes", func(t *testing.T) {
		f, _, _ := EncodeIndexKey(boolMeta, false)
		tr, _, _ := EncodeIndexKey(boolMeta, true)
		if len(f) != 1 || len(tr) != 1 || f[0] >= tr[0] {
			t.Fatalf("bool key ordering broken: %X %X", f, tr)
		}
	})

	t.Run("NULL values are excluded", func(t *testing.T) {
		_, ok, err := EncodeIndexKey(intMeta, nil)
		if err != nil || ok {
			t.Fatalf("NULL should be excluded (ok=false), got ok=%v err=%v", ok, err)
		}
	})

	t.Run("unsupported type fails loudly", func(t *testing.T) {
		_, _, err := EncodeIndexKey(KeyMeta{Name: "v", TypeID: encoding.TypeID(250)}, "x")
		if !errors.Is(err, ErrUnsupportedIndexType) {
			t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
		}
	})
}

func TestEncodeIndexKey_AllTypes(t *testing.T) {
	uuidVal := encoding.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	cases := []struct {
		name string
		meta KeyMeta
		val  any
		want []byte
	}{
		{
			"int",
			KeyMeta{TypeID: encoding.TypeInt},
			int64(1),
			page.EncodeInt64KeyBytes(make([]byte, 8), 1),
		},
		{"double", KeyMeta{TypeID: encoding.TypeDouble}, 1.5, mustDoubleKey(t, 1.5)},
		{"varchar", KeyMeta{TypeID: encoding.TypeVarchar}, "k", []byte("k")},
		{"bool true", KeyMeta{TypeID: encoding.TypeBoolean}, true, []byte{0x01}},
		{"bool false", KeyMeta{TypeID: encoding.TypeBoolean}, false, []byte{0x00}},
		{"uuid", KeyMeta{TypeID: encoding.TypeUUID}, uuidVal, uuidVal[:]},
		{
			"timestamptz",
			KeyMeta{TypeID: encoding.TypeTimestampTZ},
			encoding.TimestampTZ{Nanos: 42},
			page.EncodeInt64KeyBytes(make([]byte, 8), 42),
		},
		{
			"decimal",
			KeyMeta{TypeID: encoding.TypeDecimal},
			encoding.Decimal{Unscaled: 7, Scale: 2},
			page.EncodeInt64KeyBytes(make([]byte, 8), 7),
		},
		{"blob", KeyMeta{TypeID: encoding.TypeBlob}, []byte{9, 9}, []byte{9, 9}},
		{"jsonb", KeyMeta{TypeID: encoding.TypeJSONB}, []byte{1}, []byte{1}},
		{
			"enum",
			KeyMeta{TypeID: 100, EnumValues: []string{"low", "high"}},
			encoding.EnumValue{TypeID: 100, Index: 1},
			[]byte{0x00, 0x01},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, ok, err := EncodeIndexKey(tc.meta, tc.val)
			if err != nil || !ok {
				t.Fatalf("encode failed: ok=%v err=%v", ok, err)
			}
			if string(key) != string(tc.want) {
				t.Fatalf("key mismatch: got %X want %X", key, tc.want)
			}
		})
	}

	errCases := []struct {
		name string
		meta KeyMeta
		val  any
	}{
		{"int from string", KeyMeta{TypeID: encoding.TypeInt}, "x"},
		{"double from string", KeyMeta{TypeID: encoding.TypeDouble}, "x"},
		{"varchar from int", KeyMeta{TypeID: encoding.TypeVarchar}, int64(1)},
		{"bool from int", KeyMeta{TypeID: encoding.TypeBoolean}, int64(1)},
		{"uuid from string", KeyMeta{TypeID: encoding.TypeUUID}, "x"},
		{"timestamptz from int", KeyMeta{TypeID: encoding.TypeTimestampTZ}, int64(1)},
		{"decimal from int", KeyMeta{TypeID: encoding.TypeDecimal}, int64(1)},
		{"blob from string", KeyMeta{TypeID: encoding.TypeBlob}, "x"},
		{"enum raw string", KeyMeta{TypeID: 100, EnumValues: []string{"a"}}, "a"},
		{
			"enum index out of range",
			KeyMeta{TypeID: 100, EnumValues: []string{"a"}},
			encoding.EnumValue{TypeID: 100, Index: 5},
		},
	}
	for _, tc := range errCases {
		t.Run("error/"+tc.name, func(t *testing.T) {
			_, _, err := EncodeIndexKey(tc.meta, tc.val)
			if !errors.Is(err, ErrUnsupportedIndexType) {
				t.Fatalf("expected ErrUnsupportedIndexType, got %v", err)
			}
		})
	}
}

func mustDoubleKey(t *testing.T, val float64) []byte {
	t.Helper()
	key := make([]byte, 8)
	if err := page.EncodeDoubleKeyBytes(key, val); err != nil {
		t.Fatalf("EncodeDoubleKeyBytes failed: %v", err)
	}
	return key
}
