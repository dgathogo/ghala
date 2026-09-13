package page

import (
	"testing"
)

func BenchmarkNullBitmap_IsNull(b *testing.B) {
	nb := NewNullBitmap(100)
	nb.SetNull(50)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = nb.IsNull(50)
	}
}

func BenchmarkNullBitmap_Encode(b *testing.B) {
	nb := NewNullBitmap(100)
	nb.SetNull(10)
	nb.SetNull(99)
	buf := make([]byte, nb.ByteCount())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := nb.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNullBitmap_Decode(b *testing.B) {
	nb := NewNullBitmap(100)
	nb.SetNull(10)
	nb.SetNull(99)
	buf := make([]byte, nb.ByteCount())
	_ = nb.Encode(buf)

	var decoded NullBitmap
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf, 100, 0); err != nil {
			b.Fatal(err)
		}
	}
}
