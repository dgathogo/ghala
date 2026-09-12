package page

import (
	"path/filepath"
	"testing"
)

func BenchmarkIndexChange_Encode(b *testing.B) {
	ic := IndexChange{Op: IndexOpInsert, Key: []byte("user:benchmark-key"), RowID: NewRowID(1, 0)}
	buf := make([]byte, ic.EncodedSize())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ic.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeferredQueue_Enqueue(b *testing.B) {
	dir := b.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	var q *DeferredIndexQueue
	key := []byte("user:benchmark-key")
	rowID := NewRowID(1, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		q = NewDeferredIndexQueue(wal)
		b.StartTimer()

		for range 100 {
			if err := q.EnqueueInsert(key, rowID); err != nil {
				b.Fatal(err)
			}
		}
	}
}
