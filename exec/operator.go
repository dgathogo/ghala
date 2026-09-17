package exec

import (
	"context"

	"zenithdb/page"
)

// Tuple represents a data row passing through Volcano execution operators.
type Tuple struct {
	RowID  page.RowID
	Values []any
}

// Operator is the Volcano-style iterator interface (Open/Init, Next, Close).
type Operator interface {
	// Init initializes or resets the operator.
	Init(ctx context.Context) error

	// Next returns the next tuple, or io.EOF when exhausted.
	Next(ctx context.Context) (*Tuple, error)

	// Close releases any resources held by the operator.
	Close() error

	// Schema returns the ordered column names produced by this operator.
	Schema() []string
}

// TableProvider provides schema and row access for table scans.
type TableProvider interface {
	GetTable(name string) (*MockTable, error)
}
