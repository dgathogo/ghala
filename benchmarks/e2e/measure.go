package main

import (
	"context"
	"database/sql"
	"runtime"
	"slices"
	"sync"
	"time"
)

// stats is one case's measured result for one engine.
type stats struct {
	name        string
	kind        kind
	engine      string
	p50         time.Duration
	p95         time.Duration
	p99         time.Duration
	mean        time.Duration
	allocsPerOp uint64
	bytesPerOp  uint64
	err         error
}

// measure runs a case's warmup and measured iterations and returns its latency
// percentiles and per-op allocation counts. Allocations are read once around the
// whole loop (not per iteration) so the stop-the-world cost of ReadMemStats does
// not dominate a short case.
//
// concurrency > 1 runs that many workers in parallel, each doing iters
// iterations; the reported percentiles are over all concurrency*iters samples
// and the allocation counts are per op across the whole run. Each worker gets a
// disjoint iteration-index range so parameterized cases do not collide.
func measure(
	ctx context.Context, db *sql.DB, engine string, c benchCase, iters, warmup, concurrency int,
) stats {
	s := stats{name: c.name, kind: c.kind, engine: engine}
	if concurrency < 1 {
		concurrency = 1
	}
	if c.reset != nil {
		if err := c.reset(ctx, db, engine); err != nil {
			s.err = err
			return s
		}
	}
	// resetEach runs before every iteration, untimed, so a case that mutates
	// committed state starts each iteration from the same state. With
	// concurrency > 1 it would race across workers, so it runs once before the
	// loop instead.
	eachReset := c.resetEach
	if concurrency > 1 && eachReset != nil {
		if err := eachReset(ctx, db, engine); err != nil {
			s.err = err
			return s
		}
		eachReset = nil
	}
	step := func(i int) error {
		if eachReset != nil {
			if err := eachReset(ctx, db, engine); err != nil {
				return err
			}
		}
		return c.run(ctx, db, engine, i)
	}

	for g := range concurrency {
		for i := range warmup {
			if err := step(g*iters + i); err != nil {
				s.err = err
				return s
			}
		}
	}

	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)

	total := concurrency * iters
	durs := make([]time.Duration, total)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for g := range concurrency {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range iters {
				idx := g*iters + i
				if eachReset != nil {
					if err := eachReset(ctx, db, engine); err != nil {
						mu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						mu.Unlock()
						return
					}
				}
				start := time.Now()
				err := c.run(ctx, db, engine, idx)
				durs[idx] = time.Since(start)
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
			}
		}(g)
	}
	wg.Wait()

	runtime.ReadMemStats(&m1)
	if firstErr != nil {
		s.err = firstErr
		return s
	}

	slices.Sort(durs)
	s.p50 = percentile(durs, 50)
	s.p95 = percentile(durs, 95)
	s.p99 = percentile(durs, 99)
	if total > 0 {
		var sum time.Duration
		for _, d := range durs {
			sum += d
		}
		s.mean = sum / time.Duration(total)
		s.allocsPerOp = (m1.Mallocs - m0.Mallocs) / uint64(total)
		s.bytesPerOp = (m1.TotalAlloc - m0.TotalAlloc) / uint64(total)
	}
	return s
}

// percentile returns the p-th percentile of a sorted duration slice.
func percentile(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := len(sorted) * p / 100
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
