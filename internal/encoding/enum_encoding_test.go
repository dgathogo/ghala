package encoding

import (
	"errors"
	"testing"
)

// Contract tests for the 2-byte physical enum encoding:
//
//   - An enum occupies two bytes of row payload carrying its declared 16-bit
//     member value (little-endian); the row's null bitmap owns NULL, so the
//     encoding needs no in-payload null sentinel and boundary values
//     [-32768, 32767] round-trip losslessly.
//   - Row payloads from the previous layout (4-byte type-tagged enum, version
//     tag 0x02) are rejected loudly by the version gate, never reinterpreted.

const testEnumTypeID TypeID = 4000

func enumSchema() RowSchema {
	return RowSchema{Columns: []TypeID{testEnumTypeID}, ParentCount: 0}
}

func TestEnumRowEncodingIsTwoBytes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value int16
	}{
		{"zero", 0},
		{"negative boundary", -32768},
		{"negative", -2},
		{"positive", 300},
		{"positive boundary", 32767},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, 256)
			n, err := EncodeRow(
				buf,
				enumSchema(),
				[]any{EnumValue{TypeID: testEnumTypeID, Value: tc.value}},
				nil,
			)
			if err != nil {
				t.Fatalf("EncodeRow: %v", err)
			}
			const wantLen = 5 + 4 + 2 // 4-byte header + 1 bitmap byte + 4-byte offset table + 2-byte enum
			if n != wantLen {
				t.Fatalf("encoded length = %d, want %d", n, wantLen)
			}

			vals, _, err := DecodeRow(buf[:n], enumSchema())
			if err != nil {
				t.Fatalf("DecodeRow: %v", err)
			}
			ev, ok := vals[0].(EnumValue)
			if !ok {
				t.Fatalf("decoded %T, want EnumValue", vals[0])
			}
			if ev.Value != tc.value || ev.TypeID != testEnumTypeID {
				t.Fatalf(
					"decoded EnumValue = %+v, want {TypeID: %d, Value: %d}",
					ev,
					testEnumTypeID,
					tc.value,
				)
			}
		})
	}
}

func TestEnumRowNullLivesInTheBitmap(t *testing.T) {
	buf := make([]byte, 256)
	n, err := EncodeRow(buf, enumSchema(), []any{nil}, nil)
	if err != nil {
		t.Fatalf("EncodeRow(nil): %v", err)
	}
	if n != 9 { // header (4) + one leaf-null bitmap byte + 4-byte offset table entry
		t.Fatalf("null row length = %d, want 9 (no payload bytes)", n)
	}
	vals, _, err := DecodeRow(buf[:n], enumSchema())
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	if vals[0] != nil {
		t.Fatalf("null column decoded as %+v, want nil", vals[0])
	}
}

func TestEnumRowTypeMismatchStillRefused(t *testing.T) {
	buf := make([]byte, 256)
	other := TypeID(401)
	_, err := EncodeRow(buf, enumSchema(), []any{EnumValue{TypeID: other, Value: 1}}, nil)
	if !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("cross-type enum encode = %v, want ErrTypeMismatch", err)
	}
}

func TestEnumRowRejectsPreviousLayout(t *testing.T) {
	// A 0x02-tagged row carrying the old 4-byte type-tagged enum layout must
	// fail loudly at the version gate instead of misparsing 2-byte values.
	old := []byte{
		0x02,       // previous row format tag
		0x01, 0x00, // column count 1
		0x00,       // parent count 0
		0x01,       // leaf-null bitmap: not null
		0x90, 0x01, // embedded TypeID 400 (old layout)
		0x02, 0x00, // embedded value index 2 (old layout)
	}
	_, _, err := DecodeRow(old, enumSchema())
	if !errors.Is(err, ErrUnsupportedRowVersion) {
		t.Fatalf("decoding previous layout = %v, want ErrUnsupportedRowVersion", err)
	}
}
