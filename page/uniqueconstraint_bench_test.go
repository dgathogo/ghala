package page

import (
	"path/filepath"
	"testing"
)

func BenchmarkUniqueConstraint_CheckInsert(b *testing.B) {
	dir := b.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	q := NewDeferredIndexQueue(wal)
	uc := NewUniqueConstraint(q)
	key := []byte("user:benchmark-key")

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := uc.CheckInsert(key, false, 0, false); err != nil {
			b.Fatal(err)
		}
	}
}
