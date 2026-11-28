package encoding

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Contract tests for Row Format v2:
//   - Schema-ordered, tag-free encoding with null bitmap and parent-null bits.
//   - Deterministic golden byte fixture matching the v2 specification.
//   - All primitive and user-defined scalar types supported.
//   - Detection of truncated, malformed, or hostile row bytes.
//   - Enforcing the MaxRowSize row boundary limit.

// TestRowV3_BlobRoundTrip pins the blob column encoding: arbitrary bytes
// (including non-UTF-8) round-trip unchanged, and a NULL blob is owned by the
// null bitmap.
func TestRowV3_BlobRoundTrip(t *testing.T) {
	schema := RowSchema{Columns: []TypeID{TypeInt, TypeBlob, TypeBlob}, ParentCount: 0}

	// A payload that is not valid UTF-8, so a text column could not hold it.
	raw := []byte{0x00, 0xff, 0xfe, 0x80, 0x01, 0x7f}
	values := []any{int64(7), raw, nil}

	buf := make([]byte, 256)
	n, err := EncodeRow(buf, schema, values, nil)
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}
	decoded, _, err := DecodeRow(buf[:n], schema)
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	if decoded[0] != int64(7) {
		t.Errorf("int = %v, want 7", decoded[0])
	}
	got, ok := decoded[1].([]byte)
	if !ok || !bytes.Equal(got, raw) {
		t.Errorf("blob = %v, want %v", decoded[1], raw)
	}
	if decoded[2] != nil {
		t.Errorf("null blob = %v, want nil", decoded[2])
	}
}

func TestRowV3_RoundTripAllTypes(t *testing.T) {
	schema := RowSchema{
		Columns: []TypeID{
			TypeInt,
			TypeBoolean,
			TypeDouble,
			TypeUUID,
			TypeTimestampTZ,
			TypeVarchar,
			TypeJSONB,
			TypeID(100), // user enum
		},
		ParentCount: 0,
	}

	testUUID, err := ParseUUID("a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11")
	if err != nil {
		t.Fatalf("ParseUUID failed: %v", err)
	}

	testTime := TimestampTZFromTime(time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC))

	values := []any{
		int64(42),
		true,
		3.14159,
		testUUID,
		testTime,
		"hello world",
		[]byte(`{"key":"value"}`),
		EnumValue{TypeID: 100, Value: 3},
	}

	buf := make([]byte, 1024)
	n, err := EncodeRow(buf, schema, values, nil)
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}
	if n <= 0 {
		t.Fatalf("invalid encoded size: %d", n)
	}

	decoded, parentNulls, err := DecodeRow(buf[:n], schema)
	if err != nil {
		t.Fatalf("DecodeRow failed: %v", err)
	}
	if len(parentNulls) != 0 {
		t.Errorf("expected 0 parent nulls, got %d", len(parentNulls))
	}
	if len(decoded) != len(values) {
		t.Fatalf("decoded %d values, want %d", len(decoded), len(values))
	}

	if decoded[0] != int64(42) {
		t.Errorf("int mismatch: got %v", decoded[0])
	}
	if decoded[1] != true {
		t.Errorf("bool mismatch: got %v", decoded[1])
	}
	if decoded[2] != 3.14159 {
		t.Errorf("double mismatch: got %v", decoded[2])
	}
	if decoded[3] != testUUID {
		t.Errorf("uuid mismatch: got %v", decoded[3])
	}
	if decoded[4] != testTime {
		t.Errorf("timestamptz mismatch: got %v", decoded[4])
	}
	if decoded[5] != "hello world" {
		t.Errorf("varchar mismatch: got %v", decoded[5])
	}
	if !bytes.Equal(decoded[6].([]byte), []byte(`{"key":"value"}`)) {
		t.Errorf("jsonb mismatch: got %v", decoded[6])
	}
	if decoded[7] != (EnumValue{TypeID: 100, Value: 3}) {
		t.Errorf("enum mismatch: got %v", decoded[7])
	}
}

func TestRowV3_NullBitmapAndParentNulls(t *testing.T) {
	// Schema: id (int), street (varchar), zip (int) with 1 composite parent
	schema := RowSchema{
		Columns:     []TypeID{TypeInt, TypeVarchar, TypeInt},
		ParentCount: 1,
	}

	t.Run("some null leaves, non-null parent", func(t *testing.T) {
		values := []any{
			int64(1),
			nil, // street is NULL
			int64(95110),
		}
		parentNulls := []bool{false}

		buf := make([]byte, 256)
		n, err := EncodeRow(buf, schema, values, parentNulls)
		if err != nil {
			t.Fatalf("EncodeRow failed: %v", err)
		}

		decoded, decParents, err := DecodeRow(buf[:n], schema)
		if err != nil {
			t.Fatalf("DecodeRow failed: %v", err)
		}
		if decParents[0] != false {
			t.Errorf("parent should be non-null")
		}
		if decoded[0] != int64(1) {
			t.Errorf("id: got %v, want 1", decoded[0])
		}
		if decoded[1] != nil {
			t.Errorf("street should be nil, got %v", decoded[1])
		}
		if decoded[2] != int64(95110) {
			t.Errorf("zip: got %v, want 95110", decoded[2])
		}
	})

	t.Run("parent is null", func(t *testing.T) {
		values := []any{
			int64(2),
			nil,
			nil,
		}
		parentNulls := []bool{true}

		buf := make([]byte, 256)
		n, err := EncodeRow(buf, schema, values, parentNulls)
		if err != nil {
			t.Fatalf("EncodeRow failed: %v", err)
		}

		decoded, decParents, err := DecodeRow(buf[:n], schema)
		if err != nil {
			t.Fatalf("DecodeRow failed: %v", err)
		}
		if decParents[0] != true {
			t.Errorf("parent should be marked null")
		}
		if decoded[0] != int64(2) {
			t.Errorf("id: got %v, want 2", decoded[0])
		}
		if decoded[1] != nil || decoded[2] != nil {
			t.Errorf("leaves must be nil when parent is null: %v, %v", decoded[1], decoded[2])
		}
	})
}

func TestRowV3_GoldenByteFixture(t *testing.T) {
	// A pinned row encoding to guarantee wire compatibility:
	// Schema: id: int64, active: bool, tag: varchar
	// Values: id=1, active=true, tag="ok"
	schema := RowSchema{
		Columns:     []TypeID{TypeInt, TypeBoolean, TypeVarchar},
		ParentCount: 0,
	}
	values := []any{
		int64(1),
		true,
		"ok",
	}

	buf := make([]byte, 64)
	n, err := EncodeRow(buf, schema, values, nil)
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}

	// Layout breakdown:
	// Byte 0: 0x03 (RowFormatV3Tag)
	// Byte 1-2: 0x03, 0x00 (3 columns, uint16 LE)
	// Byte 3: 0x00 (0 parents)
	// Byte 4: 0x00 (null bitmap for 3 columns: all present, 0b000)
	// Byte 5-16: column offset table (3 * uint32 LE: 17, 25, 26)
	// Byte 17-24: 1 in uint64 LE
	// Byte 25: true (0x01)
	// Byte 26-29: len("ok") = 2 in uint32 LE
	// Byte 30-31: 'o', 'k': 0x6F, 0x6B
	expected := []byte{
		0x03,       // version tag
		0x03, 0x00, // 3 columns
		0x00,                   // 0 parents
		0x00,                   // null bitmap byte
		0x11, 0x00, 0x00, 0x00, // col 0 offset = 17
		0x19, 0x00, 0x00, 0x00, // col 1 offset = 25
		0x1A, 0x00, 0x00, 0x00, // col 2 offset = 26
		0x01, 0x00, 0x00, 0x00, // int64(1)
		0x00, 0x00, 0x00, 0x00,
		0x01,                   // bool(true)
		0x02, 0x00, 0x00, 0x00, // string length 2 (uint32 LE)
		0x6F, 0x6B, // "ok"
	}

	got := buf[:n]
	if !bytes.Equal(got, expected) {
		t.Fatalf("golden fixture mismatch:\n got:  %X\n want: %X", got, expected)
	}

	// Decode the exact golden bytes
	dec, _, err := DecodeRow(expected, schema)
	if err != nil {
		t.Fatalf("DecodeRow on golden bytes failed: %v", err)
	}
	if dec[0] != int64(1) || dec[1] != true || dec[2] != "ok" {
		t.Errorf("decoded golden mismatch: %v", dec)
	}
}

func TestRowV3_CorruptAndHostileInput(t *testing.T) {
	schema := RowSchema{
		Columns:     []TypeID{TypeInt, TypeVarchar},
		ParentCount: 0,
	}

	// 1. Truncated before header
	for size := range 4 {
		truncated := make([]byte, size)
		if _, _, err := DecodeRow(truncated, schema); !errors.Is(err, ErrCorruptedRow) {
			t.Errorf("size %d: expected ErrCorruptedRow, got %v", size, err)
		}
	}

	// 2. Wrong format version tag
	badTag := []byte{0x01, 0x02, 0x00, 0x00, 0x00}
	if _, _, err := DecodeRow(badTag, schema); !errors.Is(err, ErrUnsupportedRowVersion) {
		t.Errorf("bad tag: expected ErrUnsupportedRowVersion, got %v", err)
	}
	// 3. Schema column count mismatch
	wrongColCount := []byte{0x03, 0x05, 0x00, 0x00, 0x00} // claims 5 cols, schema has 2
	if _, _, err := DecodeRow(wrongColCount, schema); !errors.Is(err, ErrSchemaMismatch) {
		t.Errorf("wrong col count: expected ErrSchemaMismatch, got %v", err)
	}

	// 4. Invalid boolean value (0x02 is neither 0x00 nor 0x01)
	boolSchema := RowSchema{Columns: []TypeID{TypeBoolean}}
	badBool := []byte{0x03, 0x01, 0x00, 0x00, 0x00, 0x02}
	if _, _, err := DecodeRow(badBool, boolSchema); !errors.Is(err, ErrCorruptedRow) {
		t.Errorf("bad bool byte: expected ErrCorruptedRow, got %v", err)
	}

	// No cross-type enum case: the payload carries no type tag (the value
	// itself is the identity), so the version gate is the boundary between
	// layouts.

	// 5. Trailing garbage after a valid row must be rejected
	valid := []byte{
		0x03, 0x01, 0x00, 0x00, 0x00,
		0x05, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // int64(5)
		0xFF, 0xFE, // unexpected extra bytes
	}
	intSchema := RowSchema{Columns: []TypeID{TypeInt}}
	if _, _, err := DecodeRow(valid, intSchema); !errors.Is(err, ErrCorruptedRow) {
		t.Errorf("trailing garbage: expected ErrCorruptedRow, got %v", err)
	}
}

// A row written before a column was added carries fewer physical columns than
// the current schema; the missing trailing columns decode as NULL. A row with
// more columns than the schema is still a mismatch.
func TestRowV3_DecodeShorterThanSchema(t *testing.T) {
	old := RowSchema{Columns: []TypeID{TypeInt, TypeVarchar}}
	buf := make([]byte, 128)
	n, err := EncodeRow(buf, old, []any{int64(7), "x"}, nil)
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}

	grown := RowSchema{Columns: []TypeID{TypeInt, TypeVarchar, TypeBoolean}}
	vals, _, err := DecodeRow(buf[:n], grown)
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	if len(vals) != 3 {
		t.Fatalf("decoded %d values, want 3", len(vals))
	}
	if vals[0] != int64(7) || vals[1] != "x" {
		t.Errorf("leading values = %v, %v", vals[0], vals[1])
	}
	if vals[2] != nil {
		t.Errorf("added column = %v, want nil", vals[2])
	}

	// More columns than the schema is still rejected.
	shrunk := RowSchema{Columns: []TypeID{TypeInt}}
	if _, _, err := DecodeRow(buf[:n], shrunk); !errors.Is(err, ErrSchemaMismatch) {
		t.Errorf("row wider than schema: got %v, want ErrSchemaMismatch", err)
	}
}

func TestRowV3_RowTooLargeLimit(t *testing.T) {
	schema := RowSchema{
		Columns: []TypeID{TypeVarchar},
	}
	hugeString := string(bytes.Repeat([]byte{'a'}, MaxRowSize))
	buf := make([]byte, MaxRowSize+100)

	_, err := EncodeRow(buf, schema, []any{hugeString}, nil)
	if !errors.Is(err, ErrRowTooLarge) {
		t.Errorf("expected ErrRowTooLarge, got %v", err)
	}
}

// TestDecodeRowInto pins the reusable-decode contract: a caller-supplied buffer
// with capacity is reused (the result aliases it), re-decoding into it clears
// stale slots, and a too-small buffer is grown.
func TestDecodeRowInto(t *testing.T) {
	schema := RowSchema{Columns: []TypeID{TypeInt, TypeVarchar, TypeBoolean, TypeInt}}
	values := []any{int64(1), "Alice in Wonderland", true, int64(95110)}
	buf := make([]byte, 256)
	n, err := EncodeRow(buf, schema, values, nil)
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}
	rowBytes := buf[:n]

	// A buffer with capacity is reused: the result aliases it.
	dst := make([]any, 0, len(schema.Columns))
	got, _, err := DecodeRowInto(dst, rowBytes, schema)
	if err != nil {
		t.Fatalf("DecodeRowInto: %v", err)
	}
	if len(got) != len(schema.Columns) {
		t.Fatalf("decoded %d values, want %d", len(got), len(schema.Columns))
	}
	if &got[0] != &dst[:len(schema.Columns)][0] {
		t.Errorf("DecodeRowInto did not reuse the caller's buffer")
	}

	// Re-decoding into the same buffer yields the same values (stale slots are
	// cleared, not carried over).
	again, _, err := DecodeRowInto(got, rowBytes, schema)
	if err != nil {
		t.Fatalf("DecodeRowInto(reuse): %v", err)
	}
	for i := range got {
		if again[i] != got[i] {
			t.Errorf("value %d = %v, want %v", i, again[i], got[i])
		}
	}

	// A nil buffer is grown to the schema width and matches a fresh decode.
	grown, _, err := DecodeRowInto(nil, rowBytes, schema)
	if err != nil {
		t.Fatalf("DecodeRowInto(nil): %v", err)
	}
	for i := range got {
		if grown[i] != got[i] {
			t.Errorf("value %d = %v, want %v", i, grown[i], got[i])
		}
	}
}

// TestDecodeRowIntoProjected pins the projection contract: only the selected
// columns are materialized, every other column is nil, and the full row is still
// walked so trailing-byte and truncation corruption is still detected.
func TestDecodeRowIntoProjected(t *testing.T) {
	schema := RowSchema{Columns: []TypeID{TypeInt, TypeVarchar, TypeBoolean, TypeInt, TypeBlob}}
	values := []any{int64(1), "Alice in Wonderland", true, int64(95110), []byte{0xde, 0xad}}
	buf := make([]byte, 256)
	n, err := EncodeRow(buf, schema, values, nil)
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}
	rowBytes := buf[:n]

	t.Run("subset", func(t *testing.T) {
		got, _, err := DecodeRowIntoProjected(nil, rowBytes, schema, []bool{false, true, false, false, true})
		if err != nil {
			t.Fatalf("DecodeRowIntoProjected: %v", err)
		}
		if len(got) != len(schema.Columns) {
			t.Fatalf("decoded %d values, want %d", len(got), len(schema.Columns))
		}
		if got[0] != nil || got[2] != nil || got[3] != nil {
			t.Errorf("unprojected columns not nil: %v", got)
		}
		if got[1] != "Alice in Wonderland" {
			t.Errorf("col 1 = %v, want the string", got[1])
		}
		if b, ok := got[4].([]byte); !ok || !bytes.Equal(b, []byte{0xde, 0xad}) {
			t.Errorf("col 4 = %v, want the blob", got[4])
		}
	})

	t.Run("none", func(t *testing.T) {
		got, _, err := DecodeRowIntoProjected(nil, rowBytes, schema, make([]bool, len(schema.Columns)))
		if err != nil {
			t.Fatalf("DecodeRowIntoProjected: %v", err)
		}
		for i, v := range got {
			if v != nil {
				t.Errorf("col %d = %v, want nil", i, v)
			}
		}
	})

	t.Run("all", func(t *testing.T) {
		got, _, err := DecodeRowIntoProjected(nil, rowBytes, schema, []bool{true, true, true, true, true})
		if err != nil {
			t.Fatalf("DecodeRowIntoProjected: %v", err)
		}
		want, _, _ := DecodeRowInto(nil, rowBytes, schema)
		for i := range want {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Errorf("col %d = %v, want %v", i, got[i], want[i])
			}
		}
	})

	t.Run("nil project decodes all", func(t *testing.T) {
		got, _, err := DecodeRowIntoProjected(nil, rowBytes, schema, nil)
		if err != nil {
			t.Fatalf("DecodeRowIntoProjected: %v", err)
		}
		if got[1] != "Alice in Wonderland" {
			t.Errorf("col 1 = %v, want the string", got[1])
		}
	})

	t.Run("corrupt column offset rejected", func(t *testing.T) {
		corrupt := append([]byte(nil), rowBytes...)
		// Corrupt column 1's offset table entry to point past end of row.
		corrupt[5+4] = 0xFF
		corrupt[5+5] = 0xFF
		_, _, err := DecodeRowIntoProjected(nil, corrupt, schema, []bool{false, true, false, false, false})
		if !errors.Is(err, ErrCorruptedRow) {
			t.Errorf("expected ErrCorruptedRow, got %v", err)
		}
	})

	t.Run("large >64KiB varchar round-trips via EncodeRowUnbounded", func(t *testing.T) {
		bigSchema := RowSchema{Columns: []TypeID{TypeInt, TypeVarchar, TypeBlob}}
		bigStr := strings.Repeat("x", 70000)
		bigBlob := bytes.Repeat([]byte{0xAB}, 70000)
		raw, err := EncodeRowUnbounded(bigSchema, []any{int64(7), bigStr, bigBlob}, nil)
		if err != nil {
			t.Fatalf("EncodeRowUnbounded(>64KiB): %v", err)
		}
		got, _, err := DecodeRowIntoProjected(nil, raw, bigSchema, []bool{false, false, true})
		if err != nil {
			t.Fatalf("DecodeRowIntoProjected(>64KiB): %v", err)
		}
		if !bytes.Equal(got[2].([]byte), bigBlob) {
			t.Fatalf("projected >64KiB blob mismatch")
		}
	})
}

// TestEncodeRowUnbounded pins the overflow-row encoder: it sizes a buffer to the
// row, round-trips through DecodeRow, and is not subject to the MaxRowSize limit
// that EncodeRow enforces.
func TestEncodeRowUnbounded(t *testing.T) {
	schema := RowSchema{Columns: []TypeID{TypeInt, TypeVarchar, TypeBoolean}}
	values := []any{int64(42), "hello", true}

	row, err := EncodeRowUnbounded(schema, values, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded: %v", err)
	}
	got, _, err := DecodeRow(row, schema)
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	for i := range values {
		if got[i] != values[i] {
			t.Errorf("value %d = %v, want %v", i, got[i], values[i])
		}
	}

	// A row larger than MaxRowSize is accepted (unbounded), unlike EncodeRow.
	big := string(bytes.Repeat([]byte("x"), MaxRowSize+100))
	bigSchema := RowSchema{Columns: []TypeID{TypeVarchar}}
	row, err = EncodeRowUnbounded(bigSchema, []any{big}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded(big): %v", err)
	}
	got, _, err = DecodeRow(row, bigSchema)
	if err != nil {
		t.Fatalf("DecodeRow(big): %v", err)
	}
	if got[0] != big {
		t.Errorf("big round-trip mismatch: got %T, want a %d-byte string", got[0], len(big))
	}
}
