package index

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkFlushTrigger_FlushIndexes(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		tree := page.NewBTreePage(page.PageTypeBTreeLeaf)
		ft := NewFlushTrigger(q, tree)
		// Rebuild committed queue with 100 inserts
		for i := range 100 {
			key := make([]byte, 4)
			key[3] = byte(i)
			_ = q.EnqueueInsert(key, page.NewRowID(page.ID(i), 0))
		}
		_ = q.Commit(1)
		b.StartTimer()

		if err := ft.FlushIndexes(); err != nil {
			b.Fatal(err)
		}
	}
}
