package pager

import (
	"context"
	"errors"
	"fmt"
	"math"

	"ghala.dev/internal/vfs"
)

const maxGroupBatchSize = 64

type updateReq struct {
	ctx      context.Context
	acqCtx   context.Context
	noWait   bool
	fn       func(rw PageReadWriter) error
	claimed  bool
	leading  bool
	canceled bool
	lead     chan struct{}
	done     chan error
}

// Update executes fn inside a batched, group-committed write transaction.
// Concurrent callers share a single leader-owned WriteTx and one WAL sync while
// isolating per-callback failures and unreleased page pins via savepoints.
func (p *Pager) Update(ctx context.Context, fn func(rw PageReadWriter) error) error {
	return p.UpdateWithLockWait(ctx, ctx, false, fn)
}

// UpdateWithLockWait executes fn inside a group-committed write transaction using
// acquireCtx (or immediate non-blocking check when noWait is true) solely for lock/batch
// acquisition, while ctx governs callback execution after acquisition.
func (p *Pager) UpdateWithLockWait(
	ctx context.Context,
	acquireCtx context.Context,
	noWait bool,
	fn func(rw PageReadWriter) error,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if acquireCtx == nil {
		acquireCtx = ctx
	}
	if err := checkContext(acquireCtx); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrBusy
	}
	if fn == nil {
		return fmt.Errorf("%w: nil Update callback", vfs.ErrInvalidOptions)
	}

	p.stateMu.RLock()
	closed := p.closed || p.closing
	readOnly := p.readOnly
	broken := p.brokenErr
	p.stateMu.RUnlock()

	if closed {
		return ErrClosed
	}
	if readOnly {
		return ErrReadOnly
	}
	if broken != nil {
		return broken
	}

	req := &updateReq{
		ctx:    ctx,
		acqCtx: acquireCtx,
		noWait: noWait,
		fn:     fn,
		lead:   make(chan struct{}, 1),
		done:   make(chan error, 1),
	}

	p.batchMu.Lock()
	if !p.batchLeaderActive {
		p.batchLeaderActive = true
		req.leading = true
		p.batchMu.Unlock()
		return p.runUpdateLeader(req)
	}
	if noWait {
		p.batchMu.Unlock()
		return ErrBusy
	}
	p.pendingUpdates = append(p.pendingUpdates, req)
	p.batchMu.Unlock()

	if acquireCtx != nil {
		select {
		case <-req.lead:
			return p.runUpdateLeader(req)
		case err := <-req.done:
			return err
		case <-acquireCtx.Done():
			p.batchMu.Lock()
			if req.claimed {
				p.batchMu.Unlock()
				return <-req.done
			}
			if req.leading {
				p.batchMu.Unlock()
				p.handoffUpdateLeader()
				if ctx != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				return ErrBusy
			}
			req.canceled = true
			p.batchMu.Unlock()
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrBusy
		}
	}

	select {
	case <-req.lead:
		return p.runUpdateLeader(req)
	case err := <-req.done:
		return err
	}
}

func (p *Pager) handoffUpdateLeader() {
	var fatalErr error
	p.stateMu.RLock()
	if p.brokenErr != nil {
		fatalErr = p.brokenErr
	} else if p.closed || p.closing {
		fatalErr = ErrClosed
	}
	p.stateMu.RUnlock()

	p.batchMu.Lock()
	defer p.batchMu.Unlock()

	if fatalErr != nil {
		for _, w := range p.pendingUpdates {
			if !w.canceled {
				w.claimed = true
				w.done <- fatalErr
			}
		}
		clear(p.pendingUpdates)
		p.pendingUpdates = nil
		p.batchLeaderActive = false
		return
	}

	for len(p.pendingUpdates) > 0 {
		next := p.pendingUpdates[0]
		p.pendingUpdates[0] = nil
		p.pendingUpdates = p.pendingUpdates[1:]
		if next.canceled {
			continue
		}
		next.leading = true
		next.lead <- struct{}{}
		return
	}
	p.pendingUpdates = nil
	p.batchLeaderActive = false
}

func (p *Pager) acquireWriteSem(ctx, acqCtx context.Context, noWait bool) error {
	if noWait {
		if !tryAcquireSem(p.writeSem) {
			return ErrBusy
		}
		return nil
	}
	waitCtx := acqCtx
	if waitCtx == nil {
		waitCtx = ctx
	}
	if waitCtx != nil {
		select {
		case p.writeSem <- struct{}{}:
			return nil
		case <-waitCtx.Done():
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrBusy
		}
	}
	p.writeSem <- struct{}{}
	return nil
}

func (p *Pager) acquireUpdateWriteTx(req *updateReq) (*WriteTx, error) {
	for {
		if err := checkContext(req.ctx); err != nil {
			return nil, err
		}
		if err := checkContext(req.acqCtx); err != nil {
			if cerr := checkContext(req.ctx); cerr != nil {
				return nil, cerr
			}
			return nil, ErrBusy
		}
		if err := p.acquireWriteSem(req.ctx, req.acqCtx, req.noWait); err != nil {
			return nil, err
		}
		if p.maxWALSizeBytes > 0 && p.walSizeBytes.Load() >= p.maxWALSizeBytes {
			<-p.writeSem
			if req.noWait {
				p.logWALSizeLimitExceeded()
				return nil, ErrWALSizeLimitExceeded
			}
			waitCtx := req.acqCtx
			if waitCtx == nil {
				waitCtx = req.ctx
			}
			if err := p.enforceMaxWALSize(waitCtx); err != nil {
				if req.ctx != nil && req.ctx.Err() != nil {
					return nil, req.ctx.Err()
				}
				if req.acqCtx != nil && req.acqCtx.Err() != nil {
					return nil, ErrBusy
				}
				return nil, err
			}
			continue
		}

		p.stateMu.Lock()
		if p.closed || p.closing {
			p.stateMu.Unlock()
			<-p.writeSem
			return nil, ErrClosed
		}
		if p.brokenErr != nil {
			err := p.brokenErr
			p.stateMu.Unlock()
			<-p.writeSem
			return nil, err
		}
		if p.nextTxID == math.MaxUint64 {
			p.stateMu.Unlock()
			<-p.writeSem
			return nil, ErrCounterExhausted
		}
		if p.maxWALSizeBytes > 0 && p.walSizeBytes.Load() >= p.maxWALSizeBytes {
			p.stateMu.Unlock()
			<-p.writeSem
			continue
		}
		tx := p.startWriteTxLocked(true)
		p.stateMu.Unlock()
		if p.commitTrace != nil {
			tx.startTime = p.nowFn()
		}
		return tx, nil
	}
}

func (p *Pager) claimUpdateBatch(leader *updateReq) []*updateReq {
	batch := make([]*updateReq, 1, maxGroupBatchSize)
	batch[0] = leader

	p.batchMu.Lock()
	idx := 0
	for idx < len(p.pendingUpdates) && len(batch) < maxGroupBatchSize {
		w := p.pendingUpdates[idx]
		idx++
		if w.canceled {
			continue
		}
		w.claimed = true
		batch = append(batch, w)
	}
	if idx > 0 {
		rem := copy(p.pendingUpdates, p.pendingUpdates[idx:])
		clear(p.pendingUpdates[rem:])
		p.pendingUpdates = p.pendingUpdates[:rem]
	}
	p.batchMu.Unlock()
	return batch
}

func (p *Pager) checkBatchCallbackLimit(r *updateReq) error {
	if err := checkContext(r.ctx); err != nil {
		return err
	}
	if p.maxWALSizeBytes > 0 && p.walSizeBytes.Load() >= p.maxWALSizeBytes {
		p.stateMu.RLock()
		hasReaders := p.activeReaders.Load() > 0
		p.stateMu.RUnlock()
		if hasReaders {
			p.logWALSizeLimitExceeded()
			return ErrWALSizeLimitExceeded
		}
	}
	return nil
}

func (p *Pager) executeBatchCallback(tx *WriteTx, r *updateReq) (cbErr, fatalErr error) {
	if err := p.checkBatchCallbackLimit(r); err != nil {
		return err, nil
	}

	spCtx := r.ctx
	if spCtx == nil {
		spCtx = context.Background()
	}
	spIdx, spErr := tx.pushInternalSavepoint(spCtx)
	if spErr != nil {
		return spErr, nil
	}
	cbErr = r.fn(tx)
	if tx.PinnedCount() > 0 {
		tx.pins.releaseAll()
		if cbErr == nil {
			cbErr = ErrPinnedPages
		}
	}
	if cbErr == nil {
		cbErr = checkContext(r.ctx)
	}
	if cbErr == nil {
		flushCtx := r.ctx
		if flushCtx == nil {
			flushCtx = context.Background()
		}
		if err := p.pool.flushAllDirty(flushCtx, tx.id); err != nil {
			cbErr = err
		} else if err := tx.flushWALBuffer(); err != nil {
			cbErr = err
		} else {
			for i := range tx.walRecords {
				if tx.walRecords[i].torn {
					cbErr = ErrCorruptWAL
					break
				}
			}
		}
	}

	if cbErr != nil {
		if rbErr := tx.rollbackToInternalSavepoint(spIdx); rbErr != nil {
			return cbErr, rbErr
		}
		return cbErr, nil
	}

	tx.popInternalSavepoint(spIdx)
	return nil, nil
}

func (p *Pager) runUpdateLeader(req *updateReq) error {
	tx, err := p.acquireUpdateWriteTx(req)
	if err != nil {
		p.handoffUpdateLeader()
		return err
	}

	batch := p.claimUpdateBatch(req)
	survived := make([]bool, len(batch))
	notified := make([]bool, len(batch))
	survivingCount := 0
	var leaderErr error
	hasLeaderErr := false
	completed := false
	defer func() {
		if completed {
			return
		}
		rbErr := tx.rollbackInternal()
		abortErr := errors.New("pager: update batch aborted by panic")
		if rbErr != nil {
			abortErr = errors.Join(abortErr, rbErr)
		}
		for j := range batch {
			if j > 0 && !notified[j] {
				batch[j].done <- abortErr
				notified[j] = true
			}
		}
		p.handoffUpdateLeader()
	}()

	for k, r := range batch {
		cbErr, fatalErr := p.executeBatchCallback(tx, r)
		if fatalErr != nil {
			if k == 0 && cbErr != nil {
				leaderErr = cbErr
				hasLeaderErr = true
			}
			for j := range batch {
				if j > 0 && !notified[j] {
					batch[j].done <- fatalErr
					notified[j] = true
				}
			}
			completed = true
			p.handoffUpdateLeader()
			if hasLeaderErr {
				return errors.Join(leaderErr, fatalErr)
			}
			return fatalErr
		}
		if cbErr != nil {
			if k == 0 {
				leaderErr = cbErr
				hasLeaderErr = true
			} else {
				r.done <- cbErr
				notified[k] = true
			}
			continue
		}
		survived[k] = true
		survivingCount++
	}

	if survivingCount == 0 {
		tx.groupCommitSize = len(batch)
		rbErr := tx.rollbackInternal()
		completed = true
		p.handoffUpdateLeader()
		if hasLeaderErr {
			if rbErr != nil {
				return errors.Join(leaderErr, rbErr)
			}
			return leaderErr
		}
		return rbErr
	}

	tx.groupCommitSize = survivingCount
	commitErr := tx.commitInternal(context.Background())
	for k, r := range batch {
		if k > 0 && survived[k] {
			r.done <- commitErr
			notified[k] = true
		}
	}
	completed = true
	p.handoffUpdateLeader()
	if survived[0] {
		return commitErr
	}
	return leaderErr
}
