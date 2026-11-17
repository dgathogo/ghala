package exec

import (
	"context"
	"io"

	"github.com/dgathogo/zenithdb/internal/page"
)

// AsBatch returns op as a BatchOperator: an operator that already batches is
// returned unchanged, and a per-row operator is wrapped in an adapter that
// drains Next one row per batch. It is the seam that lets a batch consumer read
// from an operator that is not yet batch-aware, so the plan runs unchanged
// through the adapters while operators migrate to batches.
func AsBatch(op Operator) BatchOperator {
	if bo, ok := op.(BatchOperator); ok {
		return bo
	}
	return &batchAdapter{child: op}
}

// BatchesPage reports whether op batches a whole page at once. An operator that
// does not implement BatchOperator reports false; one that implements it but
// degrades to one row per call (a merged workspace view or a composite-column
// table) also reports false. A batch consumer uses it to skip the batch path
// when it would only add overhead.
func BatchesPage(op Operator) bool {
	bo, ok := op.(BatchOperator)
	if !ok {
		return false
	}
	if nb, ok := bo.(interface{ BatchesPage() bool }); ok {
		return nb.BatchesPage()
	}
	return true
}

// batchAdapter exposes a per-row Operator as a BatchOperator. The wrapped
// operator hands out borrowed tuples, so the adapter cannot accumulate several
// rows without copying; it yields one borrowed row per batch instead, and the
// batch reuses its backing arrays across calls. A consumer that wants wider
// batches needs the wrapped operator to batch natively.
type batchAdapter struct {
	child Operator
	batch Batch
}

// NextBatch returns the child's next row as a one-row batch, or io.EOF when the
// child is exhausted.
func (a *batchAdapter) NextBatch(ctx context.Context) (*Batch, error) {
	tup, err := a.child.Next(ctx)
	if err != nil {
		return nil, err
	}
	if tup == nil {
		return nil, io.EOF
	}
	if cap(a.batch.RowIDs) == 0 {
		a.batch.RowIDs = make([]page.RowID, 1)
		a.batch.Rows = make([][]any, 1)
	}
	a.batch.RowIDs = a.batch.RowIDs[:1]
	a.batch.Rows = a.batch.Rows[:1]
	a.batch.RowIDs[0] = tup.RowID
	a.batch.Rows[0] = tup.Values
	return &a.batch, nil
}

// Init delegates to the wrapped operator.
func (a *batchAdapter) Init(ctx context.Context) error { return a.child.Init(ctx) }

// Next delegates to the wrapped operator.
func (a *batchAdapter) Next(ctx context.Context) (*Tuple, error) { return a.child.Next(ctx) }

// Close delegates to the wrapped operator.
func (a *batchAdapter) Close() error { return a.child.Close() }

// Schema delegates to the wrapped operator.
func (a *batchAdapter) Schema() []string { return a.child.Schema() }
