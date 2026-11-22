package index

import (
	"bytes"
	"math"
	"testing"
)

// TestEncodeDoubleKey_NegativeZero pins that -0.0 and +0.0 encode to one key:
// they compare equal, so an index probe for one must find rows stored under the
// other.
func TestEncodeDoubleKey_NegativeZero(t *testing.T) {
	neg := EncodeDoubleKey(math.Copysign(0, -1))
	pos := EncodeDoubleKey(0)
	if neg != pos {
		t.Fatalf("-0.0 encoded = %016X, +0.0 = %016X; they must be equal", neg, pos)
	}
}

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
			t.Errorf(
				"encoding not strictly increasing at %d: %016X >= %016X",
				i,
				encoded[i],
				encoded[i+1],
			)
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

func TestEncodeInt64KeyBytes_Ordering(t *testing.T) {
	// Sign-flipped big-endian encoding preserves numeric order for negative,
	// zero, and positive values alike.
	earlier := EncodeInt64KeyBytes(make([]byte, 8), 1000)
	later := EncodeInt64KeyBytes(make([]byte, 8), 2000)
	if bytes.Compare(earlier, later) >= 0 {
		t.Error("1000 should sort before 2000")
	}

	negative := EncodeInt64KeyBytes(make([]byte, 8), -500)
	if bytes.Compare(negative, earlier) >= 0 {
		t.Error("negative epoch should sort before positive")
	}
}

func TestEncodeEnumKeyBytes_Ordering(t *testing.T) {
	enumA := make([]byte, 2)
	enumB := make([]byte, 2)
	_ = EncodeEnumKeyBytes(enumA, 0)
	_ = EncodeEnumKeyBytes(enumB, 1)
	if bytes.Compare(enumA, enumB) >= 0 {
		t.Error("enum index 0 should sort before index 1")
	}
}

func TestEncodeKeyBytes_ShortBuffer(t *testing.T) {
	if err := EncodeDoubleKeyBytes(make([]byte, 7), 1.0); err == nil {
		t.Error("expected error for 7-byte double buffer")
	}
	if err := EncodeEnumKeyBytes(make([]byte, 1), 0); err == nil {
		t.Error("expected error for 1-byte enum buffer")
	}
}
