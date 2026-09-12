package page

import (
	"path/filepath"
	"testing"
)

func BenchmarkTransactionLog_Rollback(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	wal, err := OpenWALWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	_ = tl.Begin(1)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := tl.Rollback(1); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTransactionLog_StartOffset(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	wal, err := OpenWALWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	_ = tl.Begin(1)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = tl.StartOffset(1)
	}
}
