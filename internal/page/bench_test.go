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

// BenchmarkSlottedPage_InsertBatch measures a fresh page init plus ten inserts
// per iteration, not a single insert.
func BenchmarkSlottedPage_InsertBatch(b *testing.B) {
	payload := []byte("zenithdb benchmark row payload of reasonable length")
	buf := make([]byte, PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sp, _ := InitSlottedPage(buf, PageTypeHeap)
		for range 10 {
			_, _ = sp.Insert(payload)
		}
	}
}

func BenchmarkSlottedPage_Get(b *testing.B) {
	sp := NewSlottedPage(PageTypeHeap)
	payload := []byte("zenithdb benchmark row payload for zero allocation reads")
	slot, _ := sp.Insert(payload)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := sp.Get(slot)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSlottedPage_Compact(b *testing.B) {
	payload := []byte("zenithdb benchmark compact payload")
	buf := make([]byte, PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sp, _ := InitSlottedPage(buf, PageTypeHeap)
		s0, _ := sp.Insert(payload)
		s1, _ := sp.Insert(payload)
		_, _ = sp.Insert(payload)
		_ = sp.Delete(s0)
		_ = sp.Delete(s1)

		if err := sp.Compact(); err != nil {
			b.Fatal(err)
		}
	}
}
