package page

import (
	"path/filepath"
	"testing"
)

func BenchmarkFlushTrigger_FlushIndexes(b *testing.B) {
	dir := b.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	q := NewDeferredIndexQueue(wal)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		tree := NewBTreePage(PageTypeBTreeLeaf)
		ft := NewFlushTrigger(q, tree)
		// Rebuild committed queue with 100 inserts
		for i := range 100 {
			key := make([]byte, 4)
			key[3] = byte(i)
			_ = q.EnqueueInsert(key, NewRowID(ID(i), 0))
		}
		_ = q.Commit(1)
		b.StartTimer()

		if err := ft.FlushIndexes(); err != nil {
			b.Fatal(err)
		}
	}
}
