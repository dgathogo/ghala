package page

import (
	"fmt"
	"testing"
)

func BenchmarkBTreePage_LeafInsert(b *testing.B) {
	const numKeys = 100
	keys := make([][]byte, numKeys)
	for i := range numKeys {
		keys[i] = fmt.Appendf(nil, "benchmark-key-%04d-payload", i)
	}
	rowID := NewRowID(1, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		bp := NewBTreePage(PageTypeBTreeLeaf)
		b.StartTimer()

		for i := range numKeys {
			_, err := bp.InsertLeaf(keys[i], rowID)
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkBTreePage_LeafLookup(b *testing.B) {
	bp := NewBTreePage(PageTypeBTreeLeaf)
	for i := range 100 {
		key := make([]byte, 4)
		key[0] = 0
		key[1] = 0
		key[2] = 0
		key[3] = byte(i)
		_, _ = bp.InsertLeaf(key, NewRowID(ID(i), 0))
	}
	target := make([]byte, 4)
	target[3] = 50

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, err := bp.LookupLeaf(target)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBTreePage_Split(b *testing.B) {
	bpTemplate := NewBTreePage(PageTypeBTreeLeaf)
	for i := range 60 {
		key := fmt.Appendf(nil, "key-%04d", i)
		_, _ = bpTemplate.InsertLeaf(key, NewRowID(ID(i), 0))
	}
	buf := make([]byte, PageSize)
	_ = bpTemplate.Encode(buf)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		bp := NewBTreePage(PageTypeBTreeLeaf)
		_ = bp.Decode(buf)
		right := NewBTreePage(PageTypeBTreeLeaf)
		b.StartTimer()

		_, err := bp.Split(right)
		if err != nil {
			b.Fatal(err)
		}
	}
}
