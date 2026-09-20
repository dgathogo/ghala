package encoding

import (
	"testing"
)

func BenchmarkEncodeInt(b *testing.B) {
	buf := make([]byte, IntSize)
	val := int64(9876543210123456)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeInt(buf, val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeInt(b *testing.B) {
	buf := make([]byte, IntSize)
	_ = EncodeInt(buf, 9876543210123456)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeInt(buf)
		if err != nil || v != 9876543210123456 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeBoolean(b *testing.B) {
	buf := make([]byte, BooleanSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeBoolean(buf, true); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeBoolean(b *testing.B) {
	buf := make([]byte, BooleanSize)
	_ = EncodeBoolean(buf, true)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeBoolean(buf)
		if err != nil || !v {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeDouble(b *testing.B) {
	buf := make([]byte, DoubleSize)
	val := 3.141592653589793

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeDouble(buf, val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeDouble(b *testing.B) {
	buf := make([]byte, DoubleSize)
	_ = EncodeDouble(buf, 3.141592653589793)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeDouble(buf)
		if err != nil || v != 3.141592653589793 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeUUID(b *testing.B) {
	buf := make([]byte, UUIDSize)
	uuid := UUID([16]byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeUUID(buf, uuid); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeUUID(b *testing.B) {
	buf := make([]byte, UUIDSize)
	uuid := UUID([16]byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
	})
	_ = EncodeUUID(buf, uuid)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeUUID(buf)
		if err != nil || v != uuid {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeTimestampTZ(b *testing.B) {
	buf := make([]byte, TimestampTZSize)
	tz := TimestampTZ{Nanos: 1726000000123456789, OffsetMinutes: -240}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeTimestampTZ(buf, tz); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeTimestampTZ(b *testing.B) {
	buf := make([]byte, TimestampTZSize)
	tz := TimestampTZ{Nanos: 1726000000123456789, OffsetMinutes: -240}
	_ = EncodeTimestampTZ(buf, tz)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeTimestampTZ(buf)
		if err != nil || v != tz {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeDecimal(b *testing.B) {
	buf := make([]byte, DecimalSize)
	dec := Decimal{Unscaled: 1234567890, Scale: 4}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeDecimal(buf, dec); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeDecimal(b *testing.B) {
	buf := make([]byte, DecimalSize)
	dec := Decimal{Unscaled: 1234567890, Scale: 4}
	_ = EncodeDecimal(buf, dec)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeDecimal(buf)
		if err != nil || v != dec {
			b.Fatal(err)
		}
	}
}
