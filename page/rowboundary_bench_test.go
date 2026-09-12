package page

import (
	"testing"
)

func BenchmarkValidateRowSize_WithinLimit(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ValidateRowSize(100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateRowSize_AtLimit(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ValidateRowSize(MaxRowSize); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateRowSize_OverLimit(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ValidateRowSize(MaxRowSize + 1); err == nil {
			b.Fatal("expected ErrRowTooLarge")
		}
	}
}
