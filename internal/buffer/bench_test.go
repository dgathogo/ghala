package buffer

import (
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

// Benchmarks for the buffer pool manager. The pool sits on every page access
// in the engine; these isolate its costs from the storage layer beneath it.
// All cases run against an in-memory FaultIO so the numbers measure pool
// machinery (page table, replacer, pin accounting), not file I/O.

// benchPool builds a pool over a fresh in-memory backend with durableLSN
// effectively unbounded, so flushes are never refused.
func benchPool(b *testing.B, capacity int) (*Pool, *iotest.FaultIO) {
	b.Helper()
	fio := iotest.NewFaultIO()
	p, err := NewPool(fio, capacity)
	if err != nil {
		b.Fatalf("new pool: %v", err)
	}
	p.SetDurableLSNProvider(func() uint32 { return 0xFFFF_FFFF })
	return p, fio
}

// BenchmarkPool_FetchHit measures the resident fast path: page table lookup,
// replacer pin, frame pin. This is the cost every buffer-pool hit adds to a
// page access.
func BenchmarkPool_FetchHit(b *testing.B) {
	p, _ := benchPool(b, 8)
	id, _, err := p.NewPage()
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f, err := p.FetchPage(id)
		if err != nil {
			b.Fatal(err)
		}
		if err := p.UnpinPage(id, false); err != nil {
			b.Fatal(err)
		}
		_ = f
	}
}

// BenchmarkPool_FetchMiss measures the miss path: eviction of an unpinned
// victim, storage read into the frame, replacer registration. The backend is
// in-memory, so this isolates pool machinery from real I/O.
func BenchmarkPool_FetchMiss(b *testing.B) {
	p, fio := benchPool(b, 8)
	// Seed 64 backend pages far beyond capacity so every fetch misses and
	// evicts.
	for i := range 64 {
		buf := make([]byte, page.PageSize)
		if err := fio.WritePage(page.ID(i), buf); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		id := page.ID(bLoopCounter() % 64)
		if _, err := p.FetchPage(id); err != nil {
			b.Fatal(err)
		}
		if err := p.UnpinPage(id, false); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPool_NewPage measures the allocation path: free-frame pop (or
// eviction when exhausted), replacer registration, monotonic ID issue.
func BenchmarkPool_NewPage(b *testing.B) {
	p, _ := benchPool(b, 8)

	i := 0
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		id, f, err := p.NewPage()
		if err != nil {
			b.Fatal(err)
		}
		// Stamp the LSN: NewPage frames are dirty with LSN 0, and the tripwire
		// refuses to write back an unstamped frame even with unbounded durable
		// LSN — the measured cost here is the allocation path, not the refusal.
		f.SetLSN(1)
		// Release immediately so the fixed capacity is never exhausted; the
		// measured cost is the allocation path, not eviction pressure.
		if err := p.UnpinPage(id, false); err != nil {
			b.Fatal(err)
		}
		i++
	}
	_ = i
}

// BenchmarkPool_EvictDirty measures the write-back path: a dirty victim
// flushed to storage before its frame is reused. The durable-LSN provider is
// armed, so each eviction also exercises the tripwire check.
func BenchmarkPool_EvictDirty(b *testing.B) {
	p, _ := benchPool(b, 2)

	i := 0
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// Capacity 2 with both frames released dirty: every NewPage evicts a
		// dirty victim and writes it back.
		id, f, err := p.NewPage()
		if err != nil {
			b.Fatal(err)
		}
		f.SetLSN(uint32(i%100) + 1)
		if err := p.UnpinPage(id, true); err != nil {
			b.Fatal(err)
		}
		i++
	}
	_ = i
}

// bLoopCounter is a trivial modulo source for the miss benchmark; a plain
// counter avoids importing anything beyond the test's needs.
var benchCounter atomic.Uint64

func bLoopCounter() uint64 { return benchCounter.Add(1) }
