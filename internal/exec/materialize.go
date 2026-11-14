package exec

import (
	"context"
	"errors"
	"io"
)

// MaterializeOperator drains its child once and replays the rows. It backs
// subqueries, whose inner pipeline is executed to completion before the outer
// pipeline consumes it.
type MaterializeOperator struct {
	child Operator
	rows  []*Tuple
	idx   int
	done  bool
}

// NewMaterializeOperator wraps child in a materializing operator.
func NewMaterializeOperator(child Operator) *MaterializeOperator {
	return &MaterializeOperator{child: child}
}

// Init resets the operator and initializes the child.
func (o *MaterializeOperator) Init(ctx context.Context) error {
	o.rows = o.rows[:0]
	o.idx = 0
	o.done = false
	return o.child.Init(ctx)
}

// Next drains the child on first use, then replays the materialized rows.
func (o *MaterializeOperator) Next(ctx context.Context) (*Tuple, error) {
	if !o.done {
		for {
			tup, err := o.child.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			o.rows = append(o.rows, tup.Clone())
		}
		o.done = true
	}
	if o.idx >= len(o.rows) {
		return nil, io.EOF
	}
	tup := o.rows[o.idx]
	o.idx++
	return tup, nil
}

// Close closes the child.
func (o *MaterializeOperator) Close() error { return o.child.Close() }

// Schema returns the child's schema.
func (o *MaterializeOperator) Schema() []string { return o.child.Schema() }
