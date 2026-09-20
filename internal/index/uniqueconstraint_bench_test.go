package index

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkUniqueConstraint_CheckInsert(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	q := NewDeferredIndexQueue(w)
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
