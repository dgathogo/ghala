package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"

	"zenithdb/internal/exec"
)

// Rows implements driver.Rows for iterating Volcano operator results.
type Rows struct {
	plan   exec.Operator
	schema []string
	closed bool
}

// Columns returns the ordered column names produced by the query plan.
func (r *Rows) Columns() []string {
	if r.schema == nil {
		return []string{}
	}
	return r.schema
}

// Close closes the underlying query plan operator.
func (r *Rows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.plan != nil {
		return r.plan.Close()
	}
	return nil
}

// Next advances to the next tuple and populates dest.
func (r *Rows) Next(dest []driver.Value) error {
	if r.closed {
		return io.EOF
	}

	tuple, err := r.plan.Next(context.Background())
	if err != nil {
		if errors.Is(err, io.EOF) {
			_ = r.Close()
			return io.EOF
		}
		return err
	}
	if tuple == nil {
		_ = r.Close()
		return io.EOF
	}

	for i := 0; i < len(dest) && i < len(tuple.Values); i++ {
		dest[i] = tuple.Values[i]
	}

	return nil
}
