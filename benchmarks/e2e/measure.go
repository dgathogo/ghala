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
// percentiles and per-op allocation counts. When no per-iteration or periodic
// reset runs during the loop, allocations are read once around the whole loop so
// ReadMemStats stop-the-world pauses do not dominate short cases. When
// resetEach or resetEvery runs inside a single-worker measurement loop,
// ReadMemStats brackets only c.run (outside the latency timer) so setup/reset
// work is excluded from both timing and allocs/op.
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
	// resetEach and resetEvery run untimed before/between iterations when
	// concurrency == 1. With concurrency > 1 they would race across workers, so
	// resetEach runs once before the loop and resetEvery is suppressed.
	eachReset := c.resetEach
	resetEvery := c.resetEvery
	if concurrency > 1 {
		if eachReset != nil {
			if err := eachReset(ctx, db, engine); err != nil {
				s.err = err
				return s
			}
			eachReset = nil
		}
		resetEvery = 0
	}

	for g := range concurrency {
		for i := range warmup {
			if eachReset != nil {
				if err := eachReset(ctx, db, engine); err != nil {
					s.err = err
					return s
				}
			} else if resetEvery > 0 && i > 0 && i%resetEvery == 0 && c.reset != nil {
				if err := c.reset(ctx, db, engine); err != nil {
					s.err = err
					return s
				}
			}
			if err := c.run(ctx, db, engine, g*iters+i); err != nil {
				s.err = err
				return s
			}
		}
	}

	// If warmup ran and resetEvery > 0 or eachReset != nil, restore a clean state
	// before timed measurement begins.
	if warmup > 0 && concurrency == 1 {
		if eachReset == nil && resetEvery > 0 && c.reset != nil {
			if err := c.reset(ctx, db, engine); err != nil {
				s.err = err
				return s
			}
		}
	}

	total := concurrency * iters
	durs := make([]time.Duration, total)

	var (
		totalAllocs uint64
		totalBytes  uint64
	)

	if concurrency == 1 && (eachReset != nil || resetEvery > 0) {
		runtime.GC()
		for i := range iters {
			if eachReset != nil {
				if err := eachReset(ctx, db, engine); err != nil {
					s.err = err
					return s
				}
			} else if resetEvery > 0 && i > 0 && i%resetEvery == 0 && c.reset != nil {
				if err := c.reset(ctx, db, engine); err != nil {
					s.err = err
					return s
				}
			}
			var mBefore, mAfter runtime.MemStats
			runtime.ReadMemStats(&mBefore)
			start := time.Now()
			err := c.run(ctx, db, engine, i)
			durs[i] = time.Since(start)
			runtime.ReadMemStats(&mAfter)
			if err != nil {
				s.err = err
				return s
			}
			totalAllocs += mAfter.Mallocs - mBefore.Mallocs
			totalBytes += mAfter.TotalAlloc - mBefore.TotalAlloc
		}
	} else {
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)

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
		totalAllocs = m1.Mallocs - m0.Mallocs
		totalBytes = m1.TotalAlloc - m0.TotalAlloc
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
		s.allocsPerOp = totalAllocs / uint64(total)
		s.bytesPerOp = totalBytes / uint64(total)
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
