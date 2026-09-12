package page

import (
	"path/filepath"
	"testing"
)

func BenchmarkWALWriter_AppendFrame(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	wal, err := OpenWALWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	payload := make([]byte, 512)
	frame := NewWALFrame(0, 1, 1, FrameTypePageWrite, len(payload))

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := wal.AppendFrame(frame, payload)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALWriter_Commit(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	wal, err := OpenWALWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer wal.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := wal.Commit(1); err != nil {
			b.Fatal(err)
		}
	}
}
