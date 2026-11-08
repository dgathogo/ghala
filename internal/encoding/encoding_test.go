package encoding

import (
	"bytes"
	"errors"
	"math"
	"testing"
	"time"
)

// Tests in this file validate the following requirements:
//
// "3. Type System & Binary Encoding
//  Primitive Types & Endianness Rules
//  All numbers are serialized in Little-Endian on disk and in memory, except where
//  explicitly noted for index sorting.
//
//  Type                     | On-Disk Binary Format                                      | Notes
//  INT / BIGINT             | Int64 (8 bytes, Little-Endian)                             | Signed 64-bit integer.
//  BOOLEAN                  | Uint8 (1 byte)                                             | 0x00 = false, 0x01 = true.
//  DOUBLE                   | Float64 (8 bytes, IEEE 754 Little-Endian)                  | Heap Payload: Stored as Little-Endian IEEE 754 binary.
//  UUID                     | Raw 16-byte binary array                                   | Storage: Raw 16 bytes. Index Comparison: Byte-wise lexicographical comparison.
//  TIMESTAMP WITH TIMEZONE  | Int64 Epoch Nanos + Int16 Minute Offset (10 bytes total)   | Epoch Nanos: Int64 UTC nanoseconds since Unix Epoch (Valid Go time.Time range: years 1–2262). Offset: Int16 offset in minutes (range -1439 to 1439).
//  DECIMAL                  | Int64 Unscaled Value + Int8 Scale Exponent (9 bytes total) | Unscaled: Int64 integer. Scale: Int8 exponent (0 to 38). Value = Unscaled * 10^(-Scale)."

func TestPrimitiveEncoding_IntRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		val  int64
	}{
		{"zero", 0},
		{"positive one", 1},
		{"negative one", -1},
		{"max int64", math.MaxInt64},
		{"min int64", math.MinInt64},
		{"arbitrary positive", 1234567890123456},
		{"arbitrary negative", -9876543210987654},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, IntSize)
			if err := EncodeInt(buf, tc.val); err != nil {
				t.Fatalf("EncodeInt failed: %v", err)
			}

			decoded, err := DecodeInt(buf)
			if err != nil {
				t.Fatalf("DecodeInt failed: %v", err)
			}

			if decoded != tc.val {
				t.Errorf("decoded = %d, expected %d", decoded, tc.val)
			}
		})
	}
}

func TestPrimitiveEncoding_BooleanRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		val      bool
		expected byte
	}{
		{"false", false, 0x00},
		{"true", true, 0x01},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, BooleanSize)
			if err := EncodeBoolean(buf, tc.val); err != nil {
				t.Fatalf("EncodeBoolean failed: %v", err)
			}
			if buf[0] != tc.expected {
				t.Errorf("buf[0] = 0x%02x, expected 0x%02x", buf[0], tc.expected)
			}

			decoded, err := DecodeBoolean(buf)
			if err != nil {
				t.Fatalf("DecodeBoolean failed: %v", err)
			}
			if decoded != tc.val {
				t.Errorf("decoded = %v, expected %v", decoded, tc.val)
			}
		})
	}
}

func TestPrimitiveEncoding_BooleanValidation(t *testing.T) {
	invalidBytes := []byte{0x02, 0x03, 0x10, 0x80, 0xFF}
	for _, b := range invalidBytes {
		buf := []byte{b}
		_, err := DecodeBoolean(buf)
		if !errors.Is(err, ErrInvalidBoolean) {
			t.Errorf("expected ErrInvalidBoolean for byte 0x%02x, got %v", b, err)
		}
	}
}

func TestPrimitiveEncoding_DoubleRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		val  float64
	}{
		{"zero", 0.0},
		{"negative zero", math.Copysign(0.0, -1.0)},
		{"one", 1.0},
		{"negative one", -1.0},
		{"pi", math.Pi},
		{"smallest non-zero", math.SmallestNonzeroFloat64},
		{"max float64", math.MaxFloat64},
		{"positive infinity", math.Inf(1)},
		{"negative infinity", math.Inf(-1)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, DoubleSize)
			if err := EncodeDouble(buf, tc.val); err != nil {
				t.Fatalf("EncodeDouble failed: %v", err)
			}

			decoded, err := DecodeDouble(buf)
			if err != nil {
				t.Fatalf("DecodeDouble failed: %v", err)
			}

			if math.IsInf(tc.val, 1) {
				if !math.IsInf(decoded, 1) {
					t.Errorf("expected +Inf, got %v", decoded)
				}
			} else if math.IsInf(tc.val, -1) {
				if !math.IsInf(decoded, -1) {
					t.Errorf("expected -Inf, got %v", decoded)
				}
			} else if math.Float64bits(decoded) != math.Float64bits(tc.val) {
				t.Errorf(
					"decoded bits = %x, expected %x",
					math.Float64bits(decoded),
					math.Float64bits(tc.val),
				)
			}
		})
	}

	// Test NaN
	t.Run("NaN", func(t *testing.T) {
		buf := make([]byte, DoubleSize)
		if err := EncodeDouble(buf, math.NaN()); err != nil {
			t.Fatalf("EncodeDouble(NaN) failed: %v", err)
		}
		decoded, err := DecodeDouble(buf)
		if err != nil {
			t.Fatalf("DecodeDouble failed: %v", err)
		}
		if !math.IsNaN(decoded) {
			t.Errorf("expected NaN, got %v", decoded)
		}
	})
}

func TestPrimitiveEncoding_UUIDRoundTrip(t *testing.T) {
	raw := [16]byte{
		0x01,
		0x23,
		0x45,
		0x67,
		0x89,
		0xab,
		0xcd,
		0xef,
		0xfe,
		0xdc,
		0xba,
		0x98,
		0x76,
		0x54,
		0x32,
		0x10,
	}
	uuid := UUID(raw)

	buf := make([]byte, UUIDSize)
	if err := EncodeUUID(buf, uuid); err != nil {
		t.Fatalf("EncodeUUID failed: %v", err)
	}

	if !bytes.Equal(buf, raw[:]) {
		t.Fatalf("raw bytes do not match")
	}

	decoded, err := DecodeUUID(buf)
	if err != nil {
		t.Fatalf("DecodeUUID failed: %v", err)
	}
	if decoded != uuid {
		t.Errorf("decoded = %v, expected %v", decoded, uuid)
	}

	// String parsing & formatting
	str := uuid.String()
	expectedStr := "01234567-89ab-cdef-fedc-ba9876543210"
	if str != expectedStr {
		t.Errorf("String() = %q, expected %q", str, expectedStr)
	}

	parsed, err := ParseUUID(str)
	if err != nil {
		t.Fatalf("ParseUUID failed: %v", err)
	}
	if parsed != uuid {
		t.Errorf("parsed = %v, expected %v", parsed, uuid)
	}

	// Invalid UUID strings
	invalidStrings := []string{
		"",
		"not-a-uuid",
		"01234567-89ab-cdef-fedc-ba987654321",   // too short
		"01234567-89ab-cdef-fedc-ba98765432100", // too long
		"01234567_89ab_cdef_fedc_ba9876543210",  // wrong separator
		"0123456g-89ab-cdef-fedc-ba9876543210",  // invalid hex character
	}
	for _, inv := range invalidStrings {
		if _, err := ParseUUID(inv); !errors.Is(err, ErrInvalidUUIDString) {
			t.Errorf("expected ErrInvalidUUIDString for %q, got %v", inv, err)
		}
	}
}

func TestPrimitiveEncoding_TimestampTZRoundTrip(t *testing.T) {
	tests := []struct {
		name          string
		nanos         int64
		offsetMinutes int16
	}{
		{"epoch UTC", 0, 0},
		{"positive offset", 1726000000123456789, 120},  // UTC+2
		{"negative offset", 1726000000123456789, -300}, // UTC-5 (EST)
		{"max offset", 1726000000123456789, 1439},      // +1439 minutes
		{"min offset", 1726000000123456789, -1439},     // -1439 minutes
		{"year 1", -6213559680000000000, 0},
		{"year 2262 max nanoseconds", math.MaxInt64, 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tz := TimestampTZ{
				Nanos:         tc.nanos,
				OffsetMinutes: tc.offsetMinutes,
			}

			buf := make([]byte, TimestampTZSize)
			if err := EncodeTimestampTZ(buf, tz); err != nil {
				t.Fatalf("EncodeTimestampTZ failed: %v", err)
			}

			decoded, err := DecodeTimestampTZ(buf)
			if err != nil {
				t.Fatalf("DecodeTimestampTZ failed: %v", err)
			}

			if decoded.Nanos != tc.nanos || decoded.OffsetMinutes != tc.offsetMinutes {
				t.Errorf("decoded = %+v, expected %+v", decoded, tz)
			}
		})
	}
}

func TestPrimitiveEncoding_TimestampTZValidation(t *testing.T) {
	buf := make([]byte, TimestampTZSize)

	// Offset > 1439
	tzOver := TimestampTZ{Nanos: 1000, OffsetMinutes: 1440}
	if err := EncodeTimestampTZ(buf, tzOver); !errors.Is(err, ErrInvalidTimestampOffset) {
		t.Errorf("expected ErrInvalidTimestampOffset, got %v", err)
	}

	// Offset < -1439
	tzUnder := TimestampTZ{Nanos: 1000, OffsetMinutes: -1440}
	if err := EncodeTimestampTZ(buf, tzUnder); !errors.Is(err, ErrInvalidTimestampOffset) {
		t.Errorf("expected ErrInvalidTimestampOffset, got %v", err)
	}

	// Decoding invalid offset in buffer
	_ = EncodeInt(buf[:8], 1000)
	buf[8] = 0xA1
	buf[9] = 0x05 // 1441 in little-endian uint16
	if _, err := DecodeTimestampTZ(buf); !errors.Is(err, ErrInvalidTimestampOffset) {
		t.Errorf("expected ErrInvalidTimestampOffset on decode, got %v", err)
	}
}

// A timestamp literal whose offset is outside the encodable range (±23:59) is
// rejected at parse time, so a parsed value is always writable. Go's RFC 3339
// reader accepts ±24:00; the on-disk encoding does not.
func TestPrimitiveEncoding_ParseTimestampTZRejectsOutOfRangeOffset(t *testing.T) {
	for _, s := range []string{
		"2026-09-15T12:00:00+24:00",
		"2026-09-15T12:00:00-24:00",
	} {
		if _, err := ParseTimestampTZ(s); !errors.Is(err, ErrInvalidTimestampFormat) {
			t.Errorf("ParseTimestampTZ(%q) = %v, want ErrInvalidTimestampFormat", s, err)
		}
	}

	// The boundary offset is accepted and encodable.
	ts, err := ParseTimestampTZ("2026-09-15T12:00:00+23:59")
	if err != nil {
		t.Fatalf("ParseTimestampTZ(+23:59): %v", err)
	}
	if ts.OffsetMinutes != 1439 {
		t.Errorf("OffsetMinutes = %d, want 1439", ts.OffsetMinutes)
	}
	if err := EncodeTimestampTZ(make([]byte, TimestampTZSize), ts); err != nil {
		t.Errorf("EncodeTimestampTZ(boundary): %v", err)
	}
}

func TestPrimitiveEncoding_TimestampTZTimeConversion(t *testing.T) {
	loc := time.FixedZone("EDT", -4*3600)
	now := time.Date(2026, 9, 14, 12, 34, 56, 789123456, loc)

	tz := TimestampTZFromTime(now)
	if tz.OffsetMinutes != -240 {
		t.Errorf("OffsetMinutes = %d, expected -240", tz.OffsetMinutes)
	}

	converted := tz.ToTime()
	if !converted.Equal(now) {
		t.Errorf("converted %v != original %v", converted, now)
	}
	_, offsetSec := converted.Zone()
	if offsetSec != -4*3600 {
		t.Errorf("offset = %d sec, expected %d", offsetSec, -4*3600)
	}
}

// Torn / Truncated / Corrupted buffer tests with cap == len
func TestPrimitiveEncoding_TruncatedBuffers(t *testing.T) {
	// 1. Encode into undersized buffers
	t.Run("Encode Undersized Destination", func(t *testing.T) {
		for i := range IntSize {
			buf := make([]byte, i)
			if err := EncodeInt(buf, 1); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("EncodeInt with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range BooleanSize {
			buf := make([]byte, i)
			if err := EncodeBoolean(buf, true); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("EncodeBoolean with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range DoubleSize {
			buf := make([]byte, i)
			if err := EncodeDouble(buf, 1.0); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("EncodeDouble with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range UUIDSize {
			buf := make([]byte, i)
			if err := EncodeUUID(buf, UUID{}); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("EncodeUUID with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range TimestampTZSize {
			buf := make([]byte, i)
			if err := EncodeTimestampTZ(buf, TimestampTZ{}); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf(
					"EncodeTimestampTZ with size %d: expected ErrBufferTooSmall, got %v",
					i,
					err,
				)
			}
		}
	})

	// 2. Decode from undersized buffers with cap == len (ensures out-of-bounds slicing panics if unchecked)
	t.Run("Decode Undersized Source", func(t *testing.T) {
		for i := range IntSize {
			buf := make([]byte, i)
			if _, err := DecodeInt(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeInt with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range BooleanSize {
			buf := make([]byte, i)
			if _, err := DecodeBoolean(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeBoolean with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range DoubleSize {
			buf := make([]byte, i)
			if _, err := DecodeDouble(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeDouble with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range UUIDSize {
			buf := make([]byte, i)
			if _, err := DecodeUUID(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeUUID with size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}

		for i := range TimestampTZSize {
			buf := make([]byte, i)
			if _, err := DecodeTimestampTZ(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf(
					"DecodeTimestampTZ with size %d: expected ErrBufferTooSmall, got %v",
					i,
					err,
				)
			}
		}
	})
}

func TestPrimitiveEncoding_FixedTypeSize(t *testing.T) {
	tests := []struct {
		typeID       TypeID
		expectedSize int
		isFixed      bool
	}{
		{TypeInt, 8, true},
		{TypeBoolean, 1, true},
		{TypeDouble, 8, true},
		{TypeUUID, 16, true},
		{TypeTimestampTZ, 10, true},
		{TypeEnum, 2, true},
		{TypeVarchar, 0, false},
		{TypeJSONB, 0, false},
		{TypeComposite, 0, false},
	}

	for _, tc := range tests {
		sz, ok := FixedTypeSize(tc.typeID)
		if ok != tc.isFixed {
			t.Errorf("FixedTypeSize(%v) ok = %v, expected %v", tc.typeID, ok, tc.isFixed)
		}
		if sz != tc.expectedSize {
			t.Errorf("FixedTypeSize(%v) size = %d, expected %d", tc.typeID, sz, tc.expectedSize)
		}
	}
}
