package page

import (
	"bytes"
	"math"
	"testing"
)

func TestEncodeDoubleKey_Ordering(t *testing.T) {
	// Memcomparable encoding must preserve float64 ordering via bytes.Compare
	values := []float64{
		-1.0e300,
		-100.5,
		-1.0,
		-0.5,
		0.0,
		1.0,
		100.5,
		1.0e300,
	}

	encoded := make([]uint64, len(values))
	for i, v := range values {
		encoded[i] = EncodeDoubleKey(v)
	}

	for i := range len(values) - 1 {
		if encoded[i] >= encoded[i+1] {
			t.Errorf("encoding not strictly increasing at %d: %016X >= %016X", i, encoded[i], encoded[i+1])
		}
	}
}

func TestEncodeDoubleKey_NaN(t *testing.T) {
	nan := math.NaN()
	encoded := EncodeDoubleKey(nan)
	if encoded != 0xFFFFFFFFFFFFFFFF {
		t.Errorf("NaN encoded = %016X, expected FFFFFFFFFFFFFFFF", encoded)
	}

	// NaN must sort greater than all non-NaN values
	maxPos := EncodeDoubleKey(1.0e300)
	if encoded <= maxPos {
		t.Error("NaN should sort greater than all non-NaN values")
	}
}

func TestEncodeDoubleKey_RoundTrip(t *testing.T) {
	values := []float64{-1.0e300, -100.5, -1.0, 0.0, 1.0, 100.5, 1.0e300}
	for _, v := range values {
		encoded := EncodeDoubleKey(v)
		decoded := DecodeDoubleKey(encoded)
		if decoded != v {
			t.Errorf("round trip mismatch: %v -> %016X -> %v", v, encoded, decoded)
		}
	}
}

func TestEncodeDoubleKey_Bytes(t *testing.T) {
	// The byte encoding must be big-endian and sort correctly via bytes.Compare
	bufA := make([]byte, 8)
	bufB := make([]byte, 8)
	_ = EncodeDoubleKeyBytes(bufA, 1.0)
	_ = EncodeDoubleKeyBytes(bufB, 2.0)

	if bytes.Compare(bufA, bufB) >= 0 {
		t.Error("1.0 encoded bytes should sort before 2.0")
	}
}

func TestCompareUUID(t *testing.T) {
	// Byte-wise lexicographical comparison (RFC 4122)
	a := []byte{0x00, 0x01, 0x02, 0x03}
	b := []byte{0x00, 0x01, 0x02, 0x04}
	c := []byte{0x00, 0x01, 0x02, 0x03}

	if CompareUUID(a, b) >= 0 {
		t.Error("a should sort before b")
	}
	if CompareUUID(b, a) <= 0 {
		t.Error("b should sort after a")
	}
	if CompareUUID(a, c) != 0 {
		t.Error("equal UUIDs should compare as 0")
	}
}

func TestCompareTimestamp(t *testing.T) {
	// Epoch nanos comparison
	earlier := EncodeInt64KeyBytes(make([]byte, 8), 1000)
	later := EncodeInt64KeyBytes(make([]byte, 8), 2000)

	if CompareTimestamp(earlier, later) >= 0 {
		t.Error("earlier timestamp should sort before later")
	}
	if CompareTimestamp(later, earlier) <= 0 {
		t.Error("later timestamp should sort after earlier")
	}

	// Negative epoch (pre-1970) sorts before positive
	negative := EncodeInt64KeyBytes(make([]byte, 8), -500)
	if CompareTimestamp(negative, earlier) >= 0 {
		t.Error("negative epoch should sort before positive")
	}
}

func TestCompareDecimal(t *testing.T) {
	// Unscaled value comparison
	small := EncodeInt64KeyBytes(make([]byte, 8), 10)
	large := EncodeInt64KeyBytes(make([]byte, 8), 100)

	if CompareDecimal(small, large) >= 0 {
		t.Error("small decimal should sort before large")
	}
	if CompareDecimal(large, small) <= 0 {
		t.Error("large decimal should sort after small")
	}
}

func TestCompareDouble(t *testing.T) {
	// Memcomparable double comparison
	neg := make([]byte, 8)
	pos := make([]byte, 8)
	_ = EncodeDoubleKeyBytes(neg, -1.0)
	_ = EncodeDoubleKeyBytes(pos, 1.0)

	if CompareDouble(neg, pos) >= 0 {
		t.Error("negative should sort before positive")
	}
}

func TestCompareKeys_Dispatch(t *testing.T) {
	// Generic dispatcher by key type
	uuidA := []byte{0x00, 0x01}
	uuidB := []byte{0x00, 0x02}

	if CompareKeys(KeyTypeUUID, uuidA, uuidB) >= 0 {
		t.Error("UUID dispatch should order a before b")
	}

	tsA := EncodeInt64KeyBytes(make([]byte, 8), 5)
	tsB := EncodeInt64KeyBytes(make([]byte, 8), 6)
	if CompareKeys(KeyTypeTimestamp, tsA, tsB) >= 0 {
		t.Error("Timestamp dispatch should order a before b")
	}

	dblA := make([]byte, 8)
	dblB := make([]byte, 8)
	_ = EncodeDoubleKeyBytes(dblA, 1.0)
	_ = EncodeDoubleKeyBytes(dblB, 2.0)
	if CompareKeys(KeyTypeDouble, dblA, dblB) >= 0 {
		t.Error("Double dispatch should order a before b")
	}

	enumA := make([]byte, 2)
	enumB := make([]byte, 2)
	_ = EncodeEnumKeyBytes(enumA, 0)
	_ = EncodeEnumKeyBytes(enumB, 1)
	if CompareKeys(KeyTypeEnum, enumA, enumB) >= 0 {
		t.Error("Enum dispatch should order index 0 before index 1")
	}
	if CompareKeys(KeyTypeDouble, dblA, dblB) >= 0 {
		t.Error("DOUBLE dispatch should order a before b")
	}

	decA := EncodeInt64KeyBytes(make([]byte, 8), 1)
	decB := EncodeInt64KeyBytes(make([]byte, 8), 2)
	if CompareKeys(KeyTypeDecimal, decA, decB) >= 0 {
		t.Error("Decimal dispatch should order a before b")
	}
}
