package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkBufferPool(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		buf := GetBuffer()
		PutBuffer(buf)
	}
}

func BenchmarkFilePageIO_WritePage(b *testing.B) {
	tempDir := b.TempDir()
	filePath := filepath.Join(tempDir, "bench_write.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatalf("open file manager: %v", err)
	}
	defer fio.Close()

	buf := GetBuffer()
	defer PutBuffer(buf)

	b.ReportAllocs()
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if err := fio.WritePage(ID(i%1000), buf[:]); err != nil {
			b.Fatalf("WritePage error: %v", err)
		}
		i++
	}
}

func BenchmarkFilePageIO_ReadPage(b *testing.B) {
	tempDir := b.TempDir()
	filePath := filepath.Join(tempDir, "bench_read.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatalf("open file manager: %v", err)
	}
	defer fio.Close()

	buf := GetBuffer()
	defer PutBuffer(buf)

	// Pre-populate 1000 pages
	for i := range 1000 {
		if err := fio.WritePage(ID(i), buf[:]); err != nil {
			b.Fatalf("pre-populate WritePage error: %v", err)
		}
	}

	readBuf := GetBuffer()
	defer PutBuffer(readBuf)

	b.ReportAllocs()
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if err := fio.ReadPage(ID(i%1000), readBuf[:]); err != nil {
			b.Fatalf("ReadPage error: %v", err)
		}
		i++
	}
}
