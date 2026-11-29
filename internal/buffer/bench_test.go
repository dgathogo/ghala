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
	p.SetDurableLSNProvider(func() uint64 { return 0xFFFF_FFFF })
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
	i := 0
	for b.Loop() {
		id := page.ID(i % 64)
		i++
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
	for b.Loop() {
		// Capacity 2 with both frames released dirty: every NewPage evicts a
		// dirty victim and writes it back.
		id, f, err := p.NewPage()
		if err != nil {
			b.Fatal(err)
		}
		f.SetLSN(uint64(i%100) + 1)
		if err := p.UnpinPage(id, true); err != nil {
			b.Fatal(err)
		}
		i++
	}
	_ = i
}

// BenchmarkPool_FetchHitParallel measures concurrent resident lookups across
// goroutines. All 64 hot pages remain pinned/resident in a 128-frame pool,
// isolating lock contention on the page table and replacer under -cpu=1,4,8.
func BenchmarkPool_FetchHitParallel(b *testing.B) {
	const pages = 64
	p, _ := benchPool(b, 128)
	ids := make([]page.ID, pages)
	for i := range pages {
		id, _, err := p.NewPage()
		if err != nil {
			b.Fatal(err)
		}
		ids[i] = id
		if err := p.UnpinPage(id, false); err != nil {
			b.Fatal(err)
		}
	}

	var seq atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			id := ids[seq.Add(1)%pages]
			f, err := p.FetchPage(id)
			if err != nil {
				b.Fatal(err)
			}
			if err := p.UnpinPage(id, false); err != nil {
				b.Fatal(err)
			}
			_ = f
		}
	})
}

// BenchmarkPool_FetchMissParallel measures concurrent cache misses and
// evictions across goroutines (512 backend pages over a 64-frame pool),
// exercising concurrent victim eviction and decoupled FetchPage I/O locking.
func BenchmarkPool_FetchMissParallel(b *testing.B) {
	const (
		poolCap      = 64
		backendPages = 512
	)
	p, fio := benchPool(b, poolCap)
	buf := make([]byte, page.PageSize)
	for i := range backendPages {
		if err := fio.WritePage(page.ID(i), buf); err != nil {
			b.Fatal(err)
		}
	}

	var seq atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			id := page.ID(seq.Add(1) % backendPages)
			f, err := p.FetchPage(id)
			if err != nil {
				b.Fatal(err)
			}
			if err := p.UnpinPage(id, false); err != nil {
				b.Fatal(err)
			}
			_ = f
		}
	})
}
