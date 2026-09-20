package index

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkIndexChange_Encode(b *testing.B) {
	ic := Change{Op: IndexOpInsert, Key: []byte("user:benchmark-key"), RowID: page.NewRowID(1, 0)}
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
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	var q *DeferredIndexQueue
	key := []byte("user:benchmark-key")
	rowID := page.NewRowID(1, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		q = NewDeferredIndexQueue(w)
		b.StartTimer()

		for range 100 {
			if err := q.EnqueueInsert(key, rowID); err != nil {
				b.Fatal(err)
			}
		}
	}
}
