package index

import "github.com/dgathogo/zenithdb/internal/page"

// FlushTrigger provides synchronous index flush.
//
// Executing a `FLUSH INDEXES` SQL statement or closing a transaction forces an immediate
// synchronous flush of the deferred index queue into the B+Tree. The committed queue changes
// are applied to the B+Tree (inserts and deletes), then the queue is cleared.
type FlushTrigger struct {
	q          *DeferredIndexQueue
	tree       *page.BTreePage
	flushCount uint64
}

// NewFlushTrigger creates a flush trigger bound to the given index queue and target B+Tree.
func NewFlushTrigger(q *DeferredIndexQueue, tree *page.BTreePage) *FlushTrigger {
	return &FlushTrigger{
		q:          q,
		tree:       tree,
		flushCount: 0,
	}
}

// FlushCount returns the number of flushes performed.
func (ft *FlushTrigger) FlushCount() uint64 {
	return ft.flushCount
}

// FlushIndexes synchronously applies all committed queue changes to the B+Tree and clears
// the queue. Returns an error if any B+Tree operation fails.
func (ft *FlushTrigger) FlushIndexes() error {
	count := ft.q.CommittedCount()
	for i := range count {
		ic, ok := ft.q.GetCommitted(i)
		if !ok {
			break
		}
		if ic.Op == IndexOpInsert {
			if _, err := ft.tree.InsertLeaf(ic.Key, ic.RowID); err != nil {
				return err
			}
		} else {
			if err := ft.tree.DeleteLeaf(ic.Key); err != nil {
				return err
			}
		}
	}

	if err := ft.q.Flush(); err != nil {
		return err
	}
	ft.flushCount++
	return nil
}

// FlushOnTransactionClose triggers a synchronous flush when a transaction closes.
func (ft *FlushTrigger) FlushOnTransactionClose() error {
	return ft.FlushIndexes()
}
