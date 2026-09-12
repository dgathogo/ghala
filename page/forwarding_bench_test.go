package page

import (
	"testing"
)

func BenchmarkForwarding_BackPointer(b *testing.B) {
	f := NewForwarding(NewRowID(1, 0), NewRowID(2, 5))

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = f.BackPointer()
	}
}

func BenchmarkForwarding_RedirectTo(b *testing.B) {
	f := NewForwarding(NewRowID(1, 0), NewRowID(2, 5))
	target := NewRowID(3, 9)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f.RedirectTo(target)
	}
}

func BenchmarkForwarding_EncodeRedirect(b *testing.B) {
	target := NewRowID(7, 3)
	buf := make([]byte, RowIDSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeRedirect(buf, target); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkComputeHeaderOffsets(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = ComputeHeaderOffsets(FlagForwardingTarget, 100, 10)
	}
}
