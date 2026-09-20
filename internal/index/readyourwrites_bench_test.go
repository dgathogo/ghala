package index

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkReadYourWrites_Lookup(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)
	key := []byte("user:benchmark-key")
	_ = q.EnqueueInsert(key, page.NewRowID(1, 0))
	_ = q.Commit(1)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = q.Lookup(key, 0, false)
	}
}
