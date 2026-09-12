package wal

import (
	"path/filepath"
	"testing"
)

func BenchmarkWALWriter_AppendFrame(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	w, err := OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	payload := make([]byte, 512)
	frame := NewFrame(0, 1, 1, FrameTypePageWrite, len(payload))

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := w.AppendFrame(frame, payload)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALWriter_Commit(b *testing.B) {
	dir := b.TempDir()
	walPath := filepath.Join(dir, "bench.wal")
	w, err := OpenWriter(walPath)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := w.Commit(1); err != nil {
			b.Fatal(err)
		}
	}
}
