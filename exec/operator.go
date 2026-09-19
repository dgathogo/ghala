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

// IndexMeta describes a secondary or primary key index on a table.
type IndexMeta struct {
	Name     string
	Column   string
	IsUnique bool
}

// TableData holds schema, rows, and indexes for in-memory or scanned table data.
type TableData struct {
	Schema  []string
	Rows    [][]any
	Indexes []IndexMeta
}

// TableProvider provides schema and row access for table scans.
type TableProvider interface {
	GetTable(name string) (*TableData, error)
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
