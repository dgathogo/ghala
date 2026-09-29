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
	b.ResetTimer()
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
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBufferPool(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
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
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if err := fio.WritePage(page.ID(i%1000), buf[:]); err != nil {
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
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if err := fio.ReadPage(page.ID(i%1000), readBuf[:]); err != nil {
			b.Fatalf("ReadPage error: %v", err)
		}
		i++
	}
}

func BenchmarkFreelistPage_Encode(b *testing.B) {
	var fp FreelistPage
	fp.Init(0)
	for i := range 500 {
		fp.Push(page.ID(i + 1))
	}
	buf := make([]byte, page.PageSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := fp.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFreelistPage_Decode(b *testing.B) {
	var fp FreelistPage
	fp.Init(0)
	for i := range 500 {
		fp.Push(page.ID(i + 1))
	}
	buf := make([]byte, page.PageSize)
	if err := fp.Encode(buf); err != nil {
		b.Fatal(err)
	}

	var decoded FreelistPage
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAllocator_AllocateFree(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_alloc.db")
	fm, err := OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		b.Fatal(err)
	}
	defer fm.Close()

	alloc, err := NewAllocator(fm)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		p, err := alloc.Allocate()
		if err != nil {
			b.Fatal(err)
		}
		if err := alloc.Free(p); err != nil {
			b.Fatal(err)
		}
	}
}
