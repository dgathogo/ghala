package page

import (
	"errors"
	"testing"
)

func TestVarTuple_HeaderSize(t *testing.T) {
	tests := []struct {
		varCount int
		expected int
	}{
		{varCount: 0, expected: 0},
		{varCount: 1, expected: 2},
		{varCount: 5, expected: 10},
		{varCount: 10, expected: 20}, // MaxVarFields
	}

	for _, tc := range tests {
		vt := NewVarTuple(tc.varCount)
		if got := vt.HeaderSize(); got != tc.expected {
			t.Errorf("HeaderSize for %d var fields = %d, expected %d", tc.varCount, got, tc.expected)
		}
	}
}

func TestVarTuple_EndOffsetRoundTrip(t *testing.T) {
	vt := NewVarTuple(4)

	vt.SetEndOffset(0, 5)
	vt.SetEndOffset(1, 12)
	vt.SetEndOffset(2, 12) // field 2 is empty (same as previous)
	vt.SetEndOffset(3, 30)

	if vt.EndOffset(0) != 5 {
		t.Errorf("end offset 0 = %d, expected 5", vt.EndOffset(0))
	}
	if vt.EndOffset(1) != 12 {
		t.Errorf("end offset 1 = %d, expected 12", vt.EndOffset(1))
	}
	if vt.EndOffset(2) != 12 {
		t.Errorf("end offset 2 = %d, expected 12", vt.EndOffset(2))
	}
	if vt.EndOffset(3) != 30 {
		t.Errorf("end offset 3 = %d, expected 30", vt.EndOffset(3))
	}
}

func TestVarTuple_FieldBoundaries(t *testing.T) {
	vt := NewVarTuple(4)
	vt.SetEndOffset(0, 5)
	vt.SetEndOffset(1, 12)
	vt.SetEndOffset(2, 12) // empty field
	vt.SetEndOffset(3, 30)

	// Field 0: start = 0, end = 5
	if vt.FieldStart(0) != 0 || vt.FieldEnd(0) != 5 || vt.FieldLength(0) != 5 {
		t.Errorf("field 0 boundaries: start=%d end=%d len=%d",
			vt.FieldStart(0), vt.FieldEnd(0), vt.FieldLength(0))
	}

	// Field 1: start = 5, end = 12
	if vt.FieldStart(1) != 5 || vt.FieldEnd(1) != 12 || vt.FieldLength(1) != 7 {
		t.Errorf("field 1 boundaries: start=%d end=%d len=%d",
			vt.FieldStart(1), vt.FieldEnd(1), vt.FieldLength(1))
	}

	// Field 2: empty, start = 12, end = 12, length = 0
	if vt.FieldStart(2) != 12 || vt.FieldEnd(2) != 12 || vt.FieldLength(2) != 0 {
		t.Errorf("field 2 boundaries: start=%d end=%d len=%d",
			vt.FieldStart(2), vt.FieldEnd(2), vt.FieldLength(2))
	}
	if !vt.IsEmpty(2) {
		t.Error("field 2 should be reported as empty")
	}

	// Field 3: start = 12, end = 30 (self-contained last field boundary)
	if vt.FieldStart(3) != 12 || vt.FieldEnd(3) != 30 || vt.FieldLength(3) != 18 {
		t.Errorf("field 3 boundaries: start=%d end=%d len=%d",
			vt.FieldStart(3), vt.FieldEnd(3), vt.FieldLength(3))
	}
}

func TestVarTuple_EncodeDecode(t *testing.T) {
	vt := NewVarTuple(4)
	vt.SetEndOffset(0, 5)
	vt.SetEndOffset(1, 12)
	vt.SetEndOffset(2, 12)
	vt.SetEndOffset(3, 30)

	buf := make([]byte, vt.HeaderSize())
	if err := vt.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	// Verify Little-Endian uint16 encoding
	if buf[0] != 5 || buf[1] != 0 {
		t.Errorf("end offset 0 bytes mismatch: got %d,%d", buf[0], buf[1])
	}
	if buf[2] != 12 || buf[3] != 0 {
		t.Errorf("end offset 1 bytes mismatch: got %d,%d", buf[2], buf[3])
	}

	var decoded VarTuple
	if err := decoded.Decode(buf, 4); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if decoded.VarCount() != 4 {
		t.Errorf("decoded var count = %d, expected 4", decoded.VarCount())
	}
	for i := range 4 {
		if decoded.EndOffset(i) != vt.EndOffset(i) {
			t.Errorf("decoded end offset %d = %d, expected %d", i, decoded.EndOffset(i), vt.EndOffset(i))
		}
	}
}

func TestVarTuple_EmptyVsNull(t *testing.T) {
	// Foot gun mitigation: empty (length 0) is distinct from NULL.
	// Empty: end_offset[i] == end_offset[i-1] and null bit NOT set.
	// NULL:  end_offset[i] == end_offset[i-1] and null bit IS set.
	vt := NewVarTuple(3)
	vt.SetEndOffset(0, 4)
	vt.SetEndOffset(1, 4) // empty field 1
	vt.SetEndOffset(2, 4) // NULL field 2 (no payload bytes)

	nb := NewNullBitmap(3)
	nb.SetNull(2) // field 2 is NULL

	// Field 1 is empty (zero length, not NULL)
	if !vt.IsEmpty(1) {
		t.Error("field 1 should be empty")
	}
	if nb.IsNull(1) {
		t.Error("field 1 should not be NULL")
	}

	// Field 2 is NULL (zero length, NULL bit set)
	if !vt.IsEmpty(2) {
		t.Error("field 2 should have zero length")
	}
	if !nb.IsNull(2) {
		t.Error("field 2 should be NULL")
	}

	// Distinguish empty from NULL
	if vt.IsEmpty(1) == nb.IsNull(1) {
		t.Error("empty and NULL states for field 1 should differ")
	}
	if vt.IsEmpty(2) != nb.IsNull(2) {
		t.Error("empty and NULL states for field 2 should agree on zero length")
	}
}

func TestVarTuple_Errors(t *testing.T) {
	vt := NewVarTuple(4)
	vt.SetEndOffset(0, 5)

	shortBuf := make([]byte, 2) // only 1 uint16, need 4
	if err := vt.Encode(shortBuf); !errors.Is(err, ErrInvalidVarTupleSize) {
		t.Errorf("expected ErrInvalidVarTupleSize on short encode, got %v", err)
	}

	var decoded VarTuple
	if err := decoded.Decode(shortBuf, 4); !errors.Is(err, ErrInvalidVarTupleSize) {
		t.Errorf("expected ErrInvalidVarTupleSize on short decode, got %v", err)
	}

	// Mismatched var count: buffer has 2 bytes but decode expects 2 fields (4 bytes)
	if err := decoded.Decode(make([]byte, 2), 2); !errors.Is(err, ErrInvalidVarTupleSize) {
		t.Errorf("expected ErrInvalidVarTupleSize on mismatched var count, got %v", err)
	}
}

func TestVarTuple_OutOfRange(t *testing.T) {
	vt := NewVarTuple(2)
	vt.SetEndOffset(0, 3)
	vt.SetEndOffset(1, 7)

	// Out of range reads return 0
	if vt.EndOffset(5) != 0 {
		t.Error("out of range EndOffset should return 0")
	}
	if vt.FieldStart(5) != 0 || vt.FieldEnd(5) != 0 {
		t.Error("out of range field boundaries should return 0")
	}
	if vt.IsEmpty(5) {
		t.Error("out of range IsEmpty should return false")
	}
}
