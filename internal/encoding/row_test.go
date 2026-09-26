package encoding

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// Contract tests for Row Format v2:
//   - Schema-ordered, tag-free encoding with null bitmap and parent-null bits.
//   - Deterministic golden byte fixture matching the v2 specification.
//   - All primitive and user-defined scalar types supported.
//   - Detection of truncated, malformed, or hostile row bytes.
//   - Enforcing the 8100-byte row boundary limit.

func TestRowV2_RoundTripAllTypes(t *testing.T) {
	schema := RowSchema{
		Columns: []TypeID{
			TypeInt,
			TypeBoolean,
			TypeDouble,
			TypeUUID,
			TypeTimestampTZ,
			TypeDecimal,
			TypeVarchar,
			TypeBlob,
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
	testDecimal := Decimal{Unscaled: 12345, Scale: 2} // 123.45

	values := []any{
		int64(42),
		true,
		3.14159,
		testUUID,
		testTime,
		testDecimal,
		"hello world",
		[]byte{0xDE, 0xAD, 0xBE, 0xEF},
		[]byte(`{"key":"value"}`),
		EnumValue{TypeID: 100, Index: 3},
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
	if decoded[5] != testDecimal {
		t.Errorf("decimal mismatch: got %v", decoded[5])
	}
	if decoded[6] != "hello world" {
		t.Errorf("varchar mismatch: got %v", decoded[6])
	}
	if !bytes.Equal(decoded[7].([]byte), []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Errorf("blob mismatch: got %v", decoded[7])
	}
	if !bytes.Equal(decoded[8].([]byte), []byte(`{"key":"value"}`)) {
		t.Errorf("jsonb mismatch: got %v", decoded[8])
	}
	if decoded[9] != (EnumValue{TypeID: 100, Index: 3}) {
		t.Errorf("enum mismatch: got %v", decoded[9])
	}
}

func TestRowV2_NullBitmapAndParentNulls(t *testing.T) {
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

func TestRowV2_GoldenByteFixture(t *testing.T) {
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
	// Byte 0: 0x02 (FormatVersionTag)
	// Byte 1-2: 0x03, 0x00 (3 columns, uint16 LE)
	// Byte 3: 0x00 (0 parents)
	// Byte 4: 0x00 (null bitmap for 3 columns: all present, 0b000)
	// Byte 5-12: 1 in uint64 LE: 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00
	// Byte 13: true (0x01)
	// Byte 14-15: len("ok") = 2 in uint16 LE: 0x02, 0x00
	// Byte 16-17: 'o', 'k': 0x6F, 0x6B
	expected := []byte{
		0x02,       // version tag
		0x03, 0x00, // 3 columns
		0x00,                   // 0 parents
		0x00,                   // null bitmap byte
		0x01, 0x00, 0x00, 0x00, // int64(1)
		0x00, 0x00, 0x00, 0x00,
		0x01,       // bool(true)
		0x02, 0x00, // string length 2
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

func TestRowV2_CorruptAndHostileInput(t *testing.T) {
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
	wrongColCount := []byte{0x02, 0x05, 0x00, 0x00, 0x00} // claims 5 cols, schema has 2
	if _, _, err := DecodeRow(wrongColCount, schema); !errors.Is(err, ErrSchemaMismatch) {
		t.Errorf("wrong col count: expected ErrSchemaMismatch, got %v", err)
	}

	// 4. Invalid boolean value (0x02 is neither 0x00 nor 0x01)
	boolSchema := RowSchema{Columns: []TypeID{TypeBoolean}}
	badBool := []byte{0x02, 0x01, 0x00, 0x00, 0x00, 0x02}
	if _, _, err := DecodeRow(badBool, boolSchema); !errors.Is(err, ErrCorruptedRow) {
		t.Errorf("bad bool byte: expected ErrCorruptedRow, got %v", err)
	}

	// 5. Enum TypeID consistency tag mismatch
	enumSchema := RowSchema{Columns: []TypeID{TypeID(100)}}
	// Payload has TypeID 101 instead of 100
	badEnum := []byte{0x02, 0x01, 0x00, 0x00, 0x00, 0x65, 0x00, 0x01, 0x00} // TypeID 101, idx 1
	if _, _, err := DecodeRow(badEnum, enumSchema); !errors.Is(err, ErrCorruptedRow) {
		t.Errorf("mismatched enum TypeID: expected ErrCorruptedRow, got %v", err)
	}

	// 6. Trailing garbage bytes
	valid := []byte{
		0x02, 0x01, 0x00, 0x00, 0x00,
		0x05, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // int64(5)
		0xFF, 0xFE, // unexpected extra bytes
	}
	intSchema := RowSchema{Columns: []TypeID{TypeInt}}
	if _, _, err := DecodeRow(valid, intSchema); !errors.Is(err, ErrCorruptedRow) {
		t.Errorf("trailing garbage: expected ErrCorruptedRow, got %v", err)
	}
}

func TestRowV2_RowTooLargeLimit(t *testing.T) {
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
