package page

import (
	"path/filepath"
	"testing"
)

func BenchmarkReadYourWrites_Lookup(b *testing.B) {
	dir := b.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	q := NewDeferredIndexQueue(wal)
	key := []byte("user:benchmark-key")
	_ = q.EnqueueInsert(key, NewRowID(1, 0))
	_ = q.Commit(1)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = q.Lookup(key, 0, false)
	}
}
