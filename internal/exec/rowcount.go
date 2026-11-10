package exec

import (
	"context"
	"io"

	"github.com/dgathogo/zenithdb/internal/table"
)

// RowCountOperator answers an ungrouped `count` of every row from the view's
// live-row count, without materializing a single row. It is the fast path for
// `from t | aggregate { n = count }`: the hash aggregate would scan and decode
// every row only to count them.
type RowCountOperator struct {
	TableName string
	// Names are the output column names, one per count assignment.
	Names []string
	table table.View
	done  bool
}

// NewRowCountOperator creates a RowCountOperator over the given view.
func NewRowCountOperator(name string, view table.View, names []string) *RowCountOperator {
	return &RowCountOperator{TableName: name, table: view, Names: names}
}

func (op *RowCountOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.done = false
	return nil
}

// Next emits one row of counts, then io.EOF. The count is the view's live-row
// count, so a workspace view reports the merged committed + staged state.
func (op *RowCountOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.done {
		return nil, io.EOF
	}
	op.done = true
	n := int64(0)
	if op.table != nil {
		n = int64(op.table.RowCount())
	}
	values := make([]any, len(op.Names))
	for i := range values {
		values[i] = n
	}
	return &Tuple{Values: values}, nil
}

func (op *RowCountOperator) Close() error { return nil }

// Schema returns the count column names.
func (op *RowCountOperator) Schema() []string { return op.Names }
