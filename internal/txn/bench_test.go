package txn

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkTransactionLog_Rollback(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)

	b.ResetTimer()
	for b.Loop() {
		_ = tl.Rollback(1)
	}
}
