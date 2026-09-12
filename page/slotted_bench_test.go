package page

import (
	"testing"
)

func BenchmarkSlottedPage_Insert(b *testing.B) {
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
		b.StopTimer()
		sp, _ := InitSlottedPage(buf, PageTypeHeap)
		s0, _ := sp.Insert(payload)
		s1, _ := sp.Insert(payload)
		_, _ = sp.Insert(payload)
		_ = sp.Delete(s0)
		_ = sp.Delete(s1)
		b.StartTimer()

		if err := sp.Compact(); err != nil {
			b.Fatal(err)
		}
	}
}
