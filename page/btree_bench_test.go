package page

import (
	"testing"
)

func BenchmarkBTreePage_LeafInsert(b *testing.B) {
	key := []byte("benchmark-key-0001")
	rowID := NewRowID(1, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		bp := NewBTreePage(PageTypeBTreeLeaf)
		b.StartTimer()

		for range 100 {
			_, err := bp.InsertLeaf(key, rowID)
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
