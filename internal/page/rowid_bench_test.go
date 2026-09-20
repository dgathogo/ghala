package page

import (
	"testing"
)

func BenchmarkRowID_Encode(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, RowIDSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := r.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRowID_Decode(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, RowIDSize)
	_ = r.Encode(buf)

	var decoded RowID
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRowID_EncodeBackPointer(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, BackPointerSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := r.EncodeBackPointer(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRowID_DecodeBackPointer(b *testing.B) {
	r := NewRowID(100, 25)
	buf := make([]byte, BackPointerSize)
	_ = r.EncodeBackPointer(buf)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := DecodeBackPointer(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}
