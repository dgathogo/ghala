package txn

import (
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/wal"
)

func BenchmarkSession_StatementError(b *testing.B) {
	dir := b.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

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
	w, err := wal.OpenWriter(filepath.Join(dir, "bench.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	sess := NewTransaction(tl)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = sess.Begin()
		_ = sess.Commit()
	}
}

func BenchmarkTransactionLog_Rollback(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	w, err := wal.OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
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
	w, err := wal.OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	tl := NewTransactionLog(w)
	_ = tl.Begin(1)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = tl.StartOffset(1)
	}
}
