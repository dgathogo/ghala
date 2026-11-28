package exec

import (
	"context"
	"errors"
	"io"
)

// DefaultOperatorRowLimit caps materialized rows in blocking operators (Sort,
// Materialize, Window, NestedLoopJoin, SetOp, HashAggregate) when MaxRows is 0.
const DefaultOperatorRowLimit = 1_000_000

// ErrOperatorMemoryLimit is returned when a blocking operator exceeds its
// configured materialized row limit.
var ErrOperatorMemoryLimit = errors.New("zenithdb: operator materialized rows exceed limit")

// MaterializeOperator drains its child once and replays the rows. It backs
// subqueries, whose inner pipeline is executed to completion before the outer
// pipeline consumes it.
type MaterializeOperator struct {
	child   Operator
	MaxRows int
	rows    []*Tuple
	idx     int
	done    bool
}

// NewMaterializeOperator wraps child in a materializing operator.
func NewMaterializeOperator(child Operator) *MaterializeOperator {
	return &MaterializeOperator{child: child}
}

// Init resets the operator and initializes the child.
func (o *MaterializeOperator) Init(ctx context.Context) error {
	clear(o.rows)
	o.rows = o.rows[:0]
	o.idx = 0
	o.done = false
	return o.child.Init(ctx)
}

// Next drains the child on first use, then replays the materialized rows.
func (o *MaterializeOperator) Next(ctx context.Context) (*Tuple, error) {
	if !o.done {
		limit := o.MaxRows
		if limit <= 0 {
			limit = DefaultOperatorRowLimit
		}
		for {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			tup, err := o.child.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			if len(o.rows) >= limit {
				return nil, ErrOperatorMemoryLimit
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

// Close releases materialized rows and closes the child.
func (o *MaterializeOperator) Close() error {
	clear(o.rows)
	o.rows = o.rows[:0]
	o.idx = 0
	o.done = false
	return o.child.Close()
}

// Schema returns the child's schema.
func (o *MaterializeOperator) Schema() []string { return o.child.Schema() }
