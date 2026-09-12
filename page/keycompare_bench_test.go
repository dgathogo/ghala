package page

import (
	"testing"
)

func BenchmarkEncodeDoubleKey(b *testing.B) {
	val := 123.456

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = EncodeDoubleKey(val)
	}
}

func BenchmarkCompareKeys_Double(b *testing.B) {
	a := make([]byte, 8)
	buf := make([]byte, 8)
	_ = EncodeDoubleKeyBytes(a, 1.0)
	_ = EncodeDoubleKeyBytes(buf, 2.0)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = CompareKeys(KeyTypeDouble, a, buf)
	}
}

func BenchmarkCompareUUID(b *testing.B) {
	a := []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F}
	buf := []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x10}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = CompareUUID(a, buf)
	}
}
