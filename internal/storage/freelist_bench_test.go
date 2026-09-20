package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkFreelistPage_Encode(b *testing.B) {
	var fp FreelistPage
	fp.Init(0)
	for i := range 500 {
		fp.Push(ID(i + 1))
	}
	buf := make([]byte, PageSize)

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
		fp.Push(ID(i + 1))
	}
	buf := make([]byte, PageSize)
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
