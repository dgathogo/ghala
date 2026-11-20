package engine

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/dgathogo/zenithdb/internal/exec"
)

// defaultBusyTimeout bounds how long a writer waits for the exclusive write
// gate before failing with ErrDatabaseBusy.
const defaultBusyTimeout = 5 * time.Second

// gatePollInterval is how often a waiting writer re-attempts TryLock. A sleep
// bounds the spin; the granularity only affects acquisition latency, not
// correctness.
const gatePollInterval = 500 * time.Microsecond

// Options carries open-time configuration for a database.
type Options struct {
	// BusyTimeout bounds how long a writer waits for the writer-serialization
	// mutex or the apply-burst gate before failing with ErrDatabaseBusy. Zero
	// selects the default (5s).
	BusyTimeout time.Duration

	// StagedRowLimit caps the rows one transaction may stage. Zero selects
	// the default.
	StagedRowLimit int

	// MaxBufferPoolFrames caps how far the buffer pool may grow beyond its
	// initial capacity to hold a single transaction's working set. Zero selects
	// the default.
	MaxBufferPoolFrames int

	// Durability selects how strongly a commit is persisted before it returns.
	// The zero value is DurabilityProcessCrash (no commit barrier; durability
	// is deferred to the next checkpoint).
	Durability Durability
}

// acquireWriter takes the writer-serialization mutex, bounding the wait by
// the busy timeout. The returned release function must be called exactly
// once. Write transactions hold it from BeginTx to Commit/Rollback;
// autocommit mutations hold it per statement. While it is held, committed
// state is frozen, which is what makes staged constraint checks valid until
// the commit apply.
func (db *Database) acquireWriter() (func(), error) {
	deadline := time.Now().Add(db.busyTimeout)
	for {
		if db.writerMu.TryLock() {
			return db.writerMu.Unlock, nil
		}
		if time.Now().After(deadline) {
			if db.gate.onBusy != nil {
				db.gate.onBusy()
			}
			return nil, ErrDatabaseBusy
		}
		time.Sleep(gatePollInterval)
	}
}

// writeGate implements reader exclusion: reader queries hold the shared lock
// for the lifetime of their row stream, and the writers that mutate committed
// pages (DDL statements, autocommit applies, and a commit's apply burst) hold
// the exclusive lock for exactly that mutation. Writer SERIALIZATION is a
// separate mutex (Database.writerMu) held for a whole transaction or
// autocommit statement: the split is what lets a write transaction stage its
// changes without blocking readers, while keeping single-writer staging —
// without it, two transactions could stage the same unique key, both pass
// their constraint checks against frozen committed state, and both apply.
type writeGate struct {
	mu sync.RWMutex

	// onBusy fires when a writer's wait for the exclusive lock exceeds its
	// busy timeout. Nil reports nothing.
	onBusy func()
}

// acquireWrite takes the exclusive gate, bounding the wait by the busy
// timeout. The returned release function must be called exactly once.
func (g *writeGate) acquireWrite(timeout time.Duration) (func(), error) {
	deadline := time.Now().Add(timeout)
	for {
		if g.mu.TryLock() {
			return g.mu.Unlock, nil
		}
		if time.Now().After(deadline) {
			if g.onBusy != nil {
				g.onBusy()
			}
			return nil, ErrDatabaseBusy
		}
		time.Sleep(gatePollInterval)
	}
}

// acquireRead takes the shared gate. Readers block until no writer holds the
// gate; the returned release function must be called exactly once.
func (g *writeGate) acquireRead() (release func()) {
	g.mu.RLock()
	return g.mu.RUnlock
}

// gatedPlan holds the read gate for the lifetime of a query plan and releases
// it when the plan is closed or exhausted, so both a caller that streams to
// EOF and one that closes early release correctly. A caller that abandons a
// plan mid-stream without closing it keeps the gate held; Close is the
// contract.
type gatedPlan struct {
	exec.Operator
	batch exec.BatchOperator
	once  sync.Once
	// release drops everything the query holds — the read gate and every table
	// read session — exactly once, from exhaustion or Close.
	release func()
	// recycle, when set, returns the built plan to the plan cache. It runs once,
	// on Close, after the gate is released.
	recycle     func()
	recycleOnce sync.Once
}

// UnwrapOperator exposes the wrapped plan for structural inspection (the
// engine's row materialization walks the plan for column types).
func (g *gatedPlan) UnwrapOperator() exec.Operator { return g.Operator }

// Next delegates to the wrapped plan, releasing the read gate once the stream
// is exhausted.
func (g *gatedPlan) Next(ctx context.Context) (*exec.Tuple, error) {
	tup, err := g.Operator.Next(ctx)
	if errors.Is(err, io.EOF) {
		g.once.Do(g.release)
	}
	return tup, err
}

// NextBatch delegates to the wrapped plan as a batch source, releasing the read
// gate once the stream is exhausted. The batch source is the wrapped plan when
// it batches natively, or an adapter that drains it one row at a time.
func (g *gatedPlan) NextBatch(ctx context.Context) (*exec.Batch, error) {
	batch, err := g.batch.NextBatch(ctx)
	if errors.Is(err, io.EOF) {
		g.once.Do(g.release)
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
	g.once.Do(g.release)
	if g.recycle != nil {
		g.recycleOnce.Do(g.recycle)
	}
	return err
}
