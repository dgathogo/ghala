package page

import (
	"path/filepath"
	"testing"
)

func BenchmarkSession_StatementError(b *testing.B) {
	dir := b.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		_ = sess.Begin()
		b.StartTimer()

		if err := sess.StatementError(); err != nil {
			b.Fatal(err)
		}
		_ = sess.Rollback()
	}
}

func BenchmarkSession_StateTransition(b *testing.B) {
	dir := b.TempDir()
	wal, err := OpenWALWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	tl := NewTransactionLog(wal)
	sess := NewSession(tl)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = sess.Begin()
		_ = sess.Commit()
	}
}
