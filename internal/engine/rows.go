package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"

	"github.com/dgathogo/zenithdb/internal/exec"
)

// Rows implements database/sql/driver.Rows for Volcano execution iterators.
type Rows struct {
	plan   exec.Operator
	schema []string
	closed bool
}

// NewRows wraps a Volcano operator plan into driver.Rows.
func NewRows(plan exec.Operator) *Rows {
	return &Rows{
		plan:   plan,
		schema: plan.Schema(),
	}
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
