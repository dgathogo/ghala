package engine

import (
	"sync"

	"github.com/dgathogo/zenithdb/internal/wal"
)

// commitGroup batches the WAL commit barrier across concurrent commits. A
// commit writes its mark, releases the writer lock, then asks the group to make
// its mark durable. The first waiter becomes the leader and flushes the WAL
// once on behalf of every mark written so far; the rest wait for that flush.
// Because a barrier flushes the whole file, one leader flush makes every
// earlier mark durable, so N concurrent commits pay one barrier instead of N.
//
// The group is consulted only when a commit barrier is configured
// (commitBarrierEnabled); under deferred durability there is nothing to batch.
type commitGroup struct {
	mu      sync.Mutex
	cond    *sync.Cond
	syncing bool
	durable uint64
}

func newCommitGroup() *commitGroup {
	g := &commitGroup{}
	g.cond = sync.NewCond(&g.mu)
	return g
}

// waitDurable blocks until the WAL is durable through target, flushing it once
// on behalf of every waiter if no flush is already in flight. It returns the
// barrier's error, if any. A nil writer is a no-op.
func (g *commitGroup) waitDurable(w *wal.Writer, target uint64) error {
	if w == nil || !w.HasCommitBarrier() {
		// Nothing to flush: deferred durability has no barrier to batch.
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for {
		if g.durable >= target {
			return nil
		}
		if g.syncing {
			// Another commit is already flushing; its barrier covers our mark
			// if our mark was written before it started, so wait and re-check.
			g.cond.Wait()
			continue
		}
		g.syncing = true
		g.mu.Unlock()
		err := w.ApplyCommitBarrier()
		g.mu.Lock()
		g.syncing = false
		if err == nil {
			g.durable = w.DurableLSN()
		}
		g.cond.Broadcast()
		if err != nil {
			return err
		}
	}
}
