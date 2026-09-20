package page

import (
	"errors"
	"testing"
)

func TestNullBitmap_ByteCount(t *testing.T) {
	tests := []struct {
		leafFields int
		expected   int
	}{
		{leafFields: 0, expected: 0},
		{leafFields: 1, expected: 1},
		{leafFields: 7, expected: 1},
		{leafFields: 8, expected: 1},
		{leafFields: 9, expected: 2},
		{leafFields: 16, expected: 2},
		{leafFields: 17, expected: 3},
		{leafFields: 100, expected: 13}, // ceil(100/8)
	}

	for _, tc := range tests {
		if got := NullBitmapByteCount(tc.leafFields); got != tc.expected {
			t.Errorf("NullBitmapByteCount(%d) = %d, expected %d", tc.leafFields, got, tc.expected)
		}
	}
}

func TestNullBitmap_SetClearIsNull(t *testing.T) {
	nb := NewNullBitmap(16)

	// Initially no fields are NULL
	for i := range 16 {
		if nb.IsNull(i) {
			t.Errorf("field %d should not be NULL initially", i)
		}
	}

	// Set specific fields NULL
	nb.SetNull(0)
	nb.SetNull(7)
	nb.SetNull(8)
	nb.SetNull(15)

	for i := range 16 {
		expectedNull := i == 0 || i == 7 || i == 8 || i == 15
		if nb.IsNull(i) != expectedNull {
			t.Errorf("field %d IsNull = %v, expected %v", i, nb.IsNull(i), expectedNull)
		}
	}

	// Clear one and verify
	nb.ClearNull(7)
	if nb.IsNull(7) {
		t.Error("field 7 should be cleared")
	}
	if !nb.IsNull(0) || !nb.IsNull(8) || !nb.IsNull(15) {
		t.Error("other fields should remain NULL")
	}
}

func TestNullBitmap_Reset(t *testing.T) {
	nb := NewNullBitmap(24)
	nb.SetNull(0)
	nb.SetNull(23)
	nb.SetParentNull(0)

	nb.Reset()

	for i := range 24 {
		if nb.IsNull(i) {
			t.Errorf("field %d should be cleared after Reset", i)
		}
	}
	if nb.IsParentNull(0) {
		t.Error("parent null flag should be cleared after Reset")
	}
}

func TestNullBitmap_EncodeDecode(t *testing.T) {
	nb := NewNullBitmap(20)
	nb.SetNull(1)
	nb.SetNull(9)
	nb.SetNull(19)

	buf := make([]byte, nb.ByteCount())
	if err := nb.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	var decoded NullBitmap
	if err := decoded.Decode(buf, 20, 0); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	for i := range 20 {
		expectedNull := i == 1 || i == 9 || i == 19
		if decoded.IsNull(i) != expectedNull {
			t.Errorf("decoded field %d IsNull = %v, expected %v", i, decoded.IsNull(i), expectedNull)
		}
	}
}

func TestNullBitmap_ParentNullFlags(t *testing.T) {
	// Foot gun mitigation: distinguish NULL composite vs all-children-NULL
	nb := NewNullBitmap(8)
	nb.SetParentCount(1)

	// Initially no parent is NULL
	if nb.IsParentNull(0) {
		t.Error("parent 0 should not be NULL initially")
	}

	nb.SetParentNull(0)
	if !nb.IsParentNull(0) {
		t.Error("parent 0 should be NULL after SetParentNull")
	}

	// Parent null flag is independent of child null bits
	if nb.IsNull(0) {
		t.Error("child null bit should be independent of parent null flag")
	}

	nb.ClearParentNull(0)
	if nb.IsParentNull(0) {
		t.Error("parent 0 should be cleared after ClearParentNull")
	}
}

func TestNullBitmap_ParentNullEncodeDecodeRoundTrip(t *testing.T) {
	nb := NewNullBitmap(12)
	nb.SetParentCount(2)

	nb.SetNull(0)
	nb.SetNull(5)
	nb.SetNull(11)
	nb.SetParentNull(1) // parent 0 is NOT null, parent 1 IS null

	if nb.TotalByteCount() != 3 { // ceil(12/8) = 2 leaf bytes + ceil(2/8) = 1 parent byte
		t.Fatalf("expected TotalByteCount 3, got %d", nb.TotalByteCount())
	}

	buf := make([]byte, nb.TotalByteCount())
	if err := nb.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	var decoded NullBitmap
	if err := decoded.Decode(buf, 12, 2); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if decoded.LeafFields() != 12 {
		t.Errorf("decoded leaf fields = %d, expected 12", decoded.LeafFields())
	}
	if decoded.ParentCount() != 2 {
		t.Errorf("decoded parent count = %d, expected 2", decoded.ParentCount())
	}

	// Verify leaf null states
	for i := range 12 {
		expected := i == 0 || i == 5 || i == 11
		if decoded.IsNull(i) != expected {
			t.Errorf("field %d IsNull = %v, expected %v", i, decoded.IsNull(i), expected)
		}
	}

	// Verify parent null states
	if decoded.IsParentNull(0) {
		t.Error("parent 0 should NOT be null")
	}
	if !decoded.IsParentNull(1) {
		t.Error("parent 1 should be null")
	}
}

func TestNullBitmap_Errors(t *testing.T) {
	nb := NewNullBitmap(8)

	// Short buffer encode
	shortBuf := make([]byte, nb.ByteCount()-1)
	if err := nb.Encode(shortBuf); !errors.Is(err, ErrInvalidNullBitmapSize) {
		t.Errorf("expected ErrInvalidNullBitmapSize on short encode, got %v", err)
	}

	// Short buffer decode
	var decoded NullBitmap
	if err := decoded.Decode(shortBuf, 8, 0); !errors.Is(err, ErrInvalidNullBitmapSize) {
		t.Errorf("expected ErrInvalidNullBitmapSize on short decode, got %v", err)
	}

	// Decode with mismatched leaf field count
	if err := decoded.Decode(make([]byte, 1), 16, 0); !errors.Is(err, ErrInvalidNullBitmapSize) {
		t.Errorf("expected ErrInvalidNullBitmapSize on mismatched leaf count, got %v", err)
	}

	// Out of range field access
	if nb.IsNull(8) {
		t.Error("out of range IsNull should return false")
	}
	if nb.IsParentNull(8) {
		t.Error("out of range IsParentNull should return false")
	}
}

func TestNullBitmap_ZeroLeafFields(t *testing.T) {
	nb := NewNullBitmap(0)
	if nb.ByteCount() != 0 {
		t.Errorf("expected 0 byte count for 0 leaf fields, got %d", nb.ByteCount())
	}
	if nb.IsNull(0) {
		t.Error("IsNull on empty bitmap should return false")
	}
}
