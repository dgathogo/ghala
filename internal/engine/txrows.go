package engine

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"github.com/dgathogo/zenithdb/internal/exec"
)

// txBoundPlan binds a query plan to the transaction that opened it. The plan
// is invalidated when the transaction ends or when a new statement runs in the
// same transaction: the first Next after invalidation fails with
// ErrRowsInvalidated instead of streaming past the transaction's end, and the
// underlying plan is closed so its table read lock and page pin are released
// promptly even if the caller never closes the rows.
//
// Invalidation is what keeps the scan-lifetime read lock safe: a mutation in
// the same transaction closes its open streams before taking any table write
// lock, so a caller that reads part of a cursor and then mutates the same
// table cannot deadlock against itself.
type txBoundPlan struct {
	exec.Operator
	batch exec.BatchOperator
	tx    *Tx
	once  sync.Once
	err   error // the underlying plan's Close error, captured at termination

	// invalidated marks the stream as closed by invalidation or termination;
	// Next must fail once it is set, because a closed underlying plan would
	// otherwise resume streaming from its cursor state.
	invalidated atomic.Bool
}

// UnwrapOperator exposes the wrapped plan for structural inspection (the
// engine's row materialization walks the plan for column types).
func (t *txBoundPlan) UnwrapOperator() exec.Operator { return t.Operator }

// bindPlan wraps op in a plan bound to the transaction and registers it as an
// open read stream.
func (tx *Tx) bindPlan(op exec.Operator) *txBoundPlan {
	p := &txBoundPlan{Operator: op, batch: exec.AsBatch(op), tx: tx}
	tx.plansMu.Lock()
	if tx.openPlans == nil {
		tx.openPlans = make(map[*txBoundPlan]struct{})
	}
	tx.openPlans[p] = struct{}{}
	tx.plansMu.Unlock()
	return p
}

// removePlan deregisters a stream that terminated on its own (EOF or Close).
// The caller must not hold tx.plansMu or tx.mu.
func (tx *Tx) removePlan(p *txBoundPlan) {
	tx.plansMu.Lock()
	delete(tx.openPlans, p)
	tx.plansMu.Unlock()
}

// invalidatePlans closes and invalidates every open read stream. The streams'
// table read locks and page pins are released before the caller proceeds, so
// mutations and undo hooks cannot deadlock against them. Safe to call while
// holding tx.mu: plansMu is a leaf lock.
func (tx *Tx) invalidatePlans() {
	tx.plansMu.Lock()
	if len(tx.openPlans) == 0 {
		tx.plansMu.Unlock()
		return
	}
	plans := make([]*txBoundPlan, 0, len(tx.openPlans))
	for p := range tx.openPlans {
		plans = append(plans, p)
	}
	tx.openPlans = nil
	tx.plansMu.Unlock()
	for _, p := range plans {
		p.closePlan()
	}
}

// terminated reports whether the owning transaction has ended.
func (p *txBoundPlan) terminated() bool {
	select {
	case <-p.tx.done:
		return true
	default:
		return false
	}
}

// closePlan closes the underlying plan exactly once. It does not deregister
// the stream: paths that hold plansMu clear the map themselves, and the
// caller-goroutine paths call terminate, which unbinds first.
func (p *txBoundPlan) closePlan() {
	p.once.Do(func() {
		p.invalidated.Store(true)
		p.err = p.Operator.Close()
	})
}

// terminate unbinds the stream and closes the underlying plan. The caller must
// not hold tx.mu or tx.plansMu.
func (p *txBoundPlan) terminate() {
	p.once.Do(func() {
		p.tx.removePlan(p)
		p.err = p.Operator.Close()
	})
}

func (p *txBoundPlan) checkValid() error {
	if p.invalidated.Load() || p.terminated() {
		p.terminate()
		return ErrRowsInvalidated
	}
	return nil
}

// Next delegates to the wrapped plan, failing with ErrRowsInvalidated once the
// transaction has ended, and terminating the stream at EOF.
func (p *txBoundPlan) Next(ctx context.Context) (*exec.Tuple, error) {
	if err := p.checkValid(); err != nil {
		return nil, err
	}
	tup, err := p.Operator.Next(ctx)
	if errors.Is(err, io.EOF) {
		p.terminate()
	}
	return tup, err
}

// NextBatch delegates to the wrapped plan as a batch source, applying the same
// invalidation and termination semantics as Next.
func (p *txBoundPlan) NextBatch(ctx context.Context) (*exec.Batch, error) {
	if err := p.checkValid(); err != nil {
		return nil, err
	}
	batch, err := p.batch.NextBatch(ctx)
	if errors.Is(err, io.EOF) {
		p.terminate()
	}
	return batch, err
}

// nativeBatch reports the operator a batch consumer should drain, or nil when
// the wrapped plan does not batch natively. It returns the bound wrapper itself,
// so invalidation and termination keep their semantics.
func (p *txBoundPlan) nativeBatch() exec.BatchOperator {
	if !exec.BatchesPage(p.Operator) {
		return nil
	}
	return p
}

// Close terminates the stream and returns the underlying plan's Close error.
// It is idempotent.
func (p *txBoundPlan) Close() error {
	p.terminate()
	return p.err
}
