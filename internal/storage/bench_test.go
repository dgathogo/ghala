package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func BenchmarkHeader0_Encode(b *testing.B) {
	h := NewDefaultHeader0()
	buf := make([]byte, page.PageSize)

	b.ReportAllocs()
	for b.Loop() {
		if err := h.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHeader0_Decode(b *testing.B) {
	h := NewDefaultHeader0()
	buf := make([]byte, page.PageSize)
	if err := h.Encode(buf); err != nil {
		b.Fatal(err)
	}

	var decoded Header0
	b.ReportAllocs()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPageBufferSyncPool measures the page.GetBuffer/PutBuffer sync.Pool
// recycling path. (The buffer pool manager lives in internal/buffer; its
// benchmarks are internal/buffer/bench_test.go.)
func BenchmarkPageBufferSyncPool(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		buf := page.GetBuffer()
		page.PutBuffer(buf)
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

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		if err := fio.WritePage(page.ID(i%1000), buf[:]); err != nil {
			b.Fatalf("WritePage error: %v", err)
		}
		i++
	}
	b.ReportMetric(float64(page.PageSize*b.N)/b.Elapsed().Seconds()/(1024*1024), "MB/s")
}

func BenchmarkFilePageIO_ReadPage(b *testing.B) {
	tempDir := b.TempDir()
	filePath := filepath.Join(tempDir, "bench_read.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatalf("open file manager: %v", err)
	}
	defer fio.Close()

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	// Pre-populate 1000 pages
	for i := range 1000 {
		if err := fio.WritePage(page.ID(i), buf[:]); err != nil {
			b.Fatalf("pre-populate WritePage error: %v", err)
		}
	}

	readBuf := page.GetBuffer()
	defer page.PutBuffer(readBuf)

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		if err := fio.ReadPage(page.ID(i%1000), readBuf[:]); err != nil {
			b.Fatalf("ReadPage error: %v", err)
		}
		i++
	}
	b.ReportMetric(float64(page.PageSize*b.N)/b.Elapsed().Seconds()/(1024*1024), "MB/s")
}
