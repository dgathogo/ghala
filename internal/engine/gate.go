package engine

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/table"
)

// defaultBusyTimeout bounds how long a writer waits for the exclusive write
// gate before failing with ErrDatabaseBusy.
const defaultBusyTimeout = 5 * time.Second

// writerLock is a zero-value-ready exclusive lock that wakes waiters via a
// broadcast channel instead of spin-sleeping, honoring both context
// cancellation and a busy timeout.
type writerLock struct {
	mu       sync.Mutex
	locked   bool
	notify   chan struct{}
	unlockFn func()
}

func (l *writerLock) lock(ctx context.Context, timeout time.Duration, onBusy func()) (func(), error) {
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if !l.locked {
		l.locked = true
		if l.unlockFn == nil {
			l.unlockFn = l.unlock
		}
		fn := l.unlockFn
		l.mu.Unlock()
		return fn, nil
	}
	var timer *time.Timer
	var timerC <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}
	for l.locked {
		if l.notify == nil {
			l.notify = make(chan struct{})
		}
		ch := l.notify
		l.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timerC:
			if onBusy != nil {
				onBusy()
			}
			return nil, ErrDatabaseBusy
		}
		l.mu.Lock()
	}
	l.locked = true
	if l.unlockFn == nil {
		l.unlockFn = l.unlock
	}
	fn := l.unlockFn
	l.mu.Unlock()
	return fn, nil
}

func (l *writerLock) unlock() {
	l.mu.Lock()
	l.locked = false
	if l.notify != nil {
		close(l.notify)
		l.notify = nil
	}
	l.mu.Unlock()
}

// Options carries open-time configuration for a database.
type Options struct {
	// BusyTimeout bounds how long a writer waits for the writer-serialization
	// mutex or the apply-burst gate before failing with ErrDatabaseBusy. Zero
	// selects the default (5s).
	BusyTimeout time.Duration

	// StagedRowLimit caps the rows one transaction may stage. Zero selects
	// the default.
	StagedRowLimit int

	// BufferPoolFrames configures the initial/base buffer-pool capacity in 8 KiB
	// frames. Zero selects the default (1024 frames = 8 MiB).
	BufferPoolFrames int

	// MaxBufferPoolFrames caps how far the buffer pool may grow beyond its
	// initial capacity to hold a single transaction's working set. Zero selects
	// the default.
	MaxBufferPoolFrames int

	// Durability selects how strongly a commit is persisted before it returns.
	// The zero value is DurabilityProcessCrash (no commit barrier; durability
	// is deferred to the next checkpoint).
	Durability Durability

	// ReadOnly opens the database in read-only mode: file opens use O_RDONLY
	// with a shared lock, any uncheckpointed committed WAL frames are replayed
	// into an in-memory overlay without modifying disk files, and all write/DDL
	// operations are rejected with ErrReadOnly.
	ReadOnly bool
}

// acquireWriterContext takes the writer-serialization mutex, honoring both
// ctx cancellation and the database's busy timeout.
func (db *Database) acquireWriterContext(ctx context.Context) (func(), error) {
	return db.writerMu.lock(ctx, db.busyTimeout, db.gate.onBusy)
}

// writeGate implements reader exclusion: reader queries hold the shared lock
// for the lifetime of their row stream, and the writers that mutate committed
// pages (DDL statements, autocommit applies, and a commit's apply burst) hold
// the exclusive lock for exactly that mutation. Writer SERIALIZATION is a
// separate lock (Database.writerMu) held for a whole transaction or autocommit
// statement. Waiters block on a broadcast channel with writer preference and
// context/timeout cancellation rather than spin-sleeping.
type writeGate struct {
	mu             sync.Mutex
	readers        int
	writer         bool
	waitingWriters int
	notify         chan struct{}
	releaseWriteFn func()
	releaseReadFn  func()

	// onBusy fires when a writer's wait for the exclusive lock exceeds its
	// busy timeout. Nil reports nothing.
	onBusy func()
}

func (g *writeGate) wakeLocked() {
	if g.notify != nil {
		close(g.notify)
		g.notify = nil
	}
}

// acquireWrite takes the exclusive gate, bounding the wait by the busy
// timeout. The returned release function must be called exactly once.
func (g *writeGate) acquireWrite(timeout time.Duration) (func(), error) {
	return g.acquireWriteContext(context.Background(), timeout)
}

// acquireWriteContext takes the exclusive gate, honoring both ctx cancellation
// and the busy timeout.
func (g *writeGate) acquireWriteContext(ctx context.Context, timeout time.Duration) (func(), error) {
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if !g.writer && g.readers == 0 {
		g.writer = true
		if g.releaseWriteFn == nil {
			g.releaseWriteFn = g.releaseWrite
		}
		fn := g.releaseWriteFn
		g.mu.Unlock()
		return fn, nil
	}
	g.waitingWriters++
	var timer *time.Timer
	var timerC <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}
	for g.writer || g.readers > 0 {
		if g.notify == nil {
			g.notify = make(chan struct{})
		}
		ch := g.notify
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			g.mu.Lock()
			g.waitingWriters--
			g.wakeLocked()
			g.mu.Unlock()
			return nil, ctx.Err()
		case <-timerC:
			g.mu.Lock()
			g.waitingWriters--
			g.wakeLocked()
			g.mu.Unlock()
			if g.onBusy != nil {
				g.onBusy()
			}
			return nil, ErrDatabaseBusy
		}
		g.mu.Lock()
	}
	g.waitingWriters--
	g.writer = true
	if g.releaseWriteFn == nil {
		g.releaseWriteFn = g.releaseWrite
	}
	fn := g.releaseWriteFn
	g.mu.Unlock()
	return fn, nil
}

func (g *writeGate) releaseWrite() {
	g.mu.Lock()
	g.writer = false
	g.wakeLocked()
	g.mu.Unlock()
}

// acquireReadContext takes the shared gate, honoring both ctx cancellation
// and the busy timeout. Readers wait until no writer holds or awaits the gate;
// the returned release function must be called exactly once.
func (g *writeGate) acquireReadContext(ctx context.Context, timeout time.Duration) (func(), error) {
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if !g.writer && g.waitingWriters == 0 {
		g.readers++
		if g.releaseReadFn == nil {
			g.releaseReadFn = g.releaseRead
		}
		fn := g.releaseReadFn
		g.mu.Unlock()
		return fn, nil
	}
	var timer *time.Timer
	var timerC <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}
	for g.writer || g.waitingWriters > 0 {
		if g.notify == nil {
			g.notify = make(chan struct{})
		}
		ch := g.notify
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timerC:
			if g.onBusy != nil {
				g.onBusy()
			}
			return nil, ErrDatabaseBusy
		}
		g.mu.Lock()
	}
	g.readers++
	if g.releaseReadFn == nil {
		g.releaseReadFn = g.releaseRead
	}
	fn := g.releaseReadFn
	g.mu.Unlock()
	return fn, nil
}

func (g *writeGate) releaseRead() {
	g.mu.Lock()
	g.readers--
	if g.readers == 0 {
		g.wakeLocked()
	}
	g.mu.Unlock()
}

// gatedPlan holds the read gate for the lifetime of a query plan and releases
// it when the plan is closed or exhausted, so both a caller that streams to
// EOF and one that closes early release correctly. A caller that abandons a
// plan mid-stream without closing it keeps the gate held; Close is the
// contract.
type gatedPlan struct {
	exec.Operator
	batch exec.BatchOperator
	// releaseMu ensures release drops sessions and the read gate at most once
	// and concurrent Close/Next callers wait until cleanup completes.
	releaseMu sync.Mutex
	released  bool
	sessions  *table.SessionSet
	release   func()
	// cache, cacheKey, and cacheEntry return the built plan to the plan cache
	// once on Close, after the gate is released.
	recycled   atomic.Bool
	cache      *planCache
	cacheKey   planCacheKey
	cacheEntry *planEntry
}

func (g *gatedPlan) releaseOnce() {
	g.releaseMu.Lock()
	if !g.released {
		g.released = true
		if g.sessions != nil {
			g.sessions.Close()
		}
		if g.release != nil {
			g.release()
		}
	}
	g.releaseMu.Unlock()
}

// UnwrapOperator exposes the wrapped plan for structural inspection (the
// engine's row materialization walks the plan for column types).
func (g *gatedPlan) UnwrapOperator() exec.Operator { return g.Operator }

// Next delegates to the wrapped plan, releasing the read gate once the stream
// is exhausted.
func (g *gatedPlan) Next(ctx context.Context) (*exec.Tuple, error) {
	tup, err := g.Operator.Next(ctx)
	if errors.Is(err, io.EOF) {
		g.releaseOnce()
	}
	return tup, err
}

// NextBatch delegates to the wrapped plan as a batch source, releasing the read
// gate once the stream is exhausted. The batch source is the wrapped plan when
// it batches natively, or an adapter that drains it one row at a time.
func (g *gatedPlan) NextBatch(ctx context.Context) (*exec.Batch, error) {
	batch, err := g.batch.NextBatch(ctx)
	if errors.Is(err, io.EOF) {
		g.releaseOnce()
	}
	return batch, err
}

// nativeBatch reports the operator a batch consumer should drain, or nil when
// the wrapped plan does not batch natively. It returns the gated wrapper itself,
// so the read gate keeps its release-on-exhaustion semantics.
func (g *gatedPlan) nativeBatch() exec.BatchOperator {
	if !exec.BatchesPage(g.Operator) {
		return nil
	}
	return g
}

// Close delegates to the wrapped plan and releases the read gate exactly once,
// then returns the built plan to the cache (when caching is enabled).
func (g *gatedPlan) Close() error {
	err := g.Operator.Close()
	g.releaseOnce()
	if g.cache != nil && g.recycled.CompareAndSwap(false, true) {
		g.cache.putEntry(g.cacheKey, g.cacheEntry)
	}
	return err
}
