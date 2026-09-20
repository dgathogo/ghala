package storage

import (
	"testing"
)

func BenchmarkHeader0_Encode(b *testing.B) {
	h := NewDefaultHeader0()
	buf := make([]byte, PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := h.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHeader0_Decode(b *testing.B) {
	h := NewDefaultHeader0()
	buf := make([]byte, PageSize)
	if err := h.Encode(buf); err != nil {
		b.Fatal(err)
	}

	var decoded Header0
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}
