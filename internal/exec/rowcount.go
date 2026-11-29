package exec

import (
	"context"
	"errors"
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
	// Sessions, when set, is the query's read-session set; the count reads through
	// the table's shared read session rather than locking.
	Sessions *table.SessionSet
	table    table.View
	bound    table.View
	done     bool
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
	op.bound = op.table
	if op.Sessions != nil {
		op.bound = op.Sessions.Bind(op.table)
	}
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
	if op.bound != nil {
		n = int64(op.bound.RowCount())
	}
	values := make([]any, len(op.Names))
	for i := range values {
		values[i] = n
	}
	return &Tuple{Values: values}, nil
}

func (op *RowCountOperator) Close() error {
	op.bound = nil
	return nil
}

// Schema returns the count column names.
func (op *RowCountOperator) Schema() []string { return op.Names }

// JoinCountOperator answers an ungrouped `count` over an inner/left IndexJoin
// or an inner cross join using B+Tree range counts and view row counts instead
// of materializing joined tuples. It falls back to executing the wrapped join
// when a workspace overlay, missing tree, residual predicate, or tail range is
// present.
type JoinCountOperator struct {
	Names     []string
	Sessions  *table.SessionSet
	indexJoin *IndexJoinOperator
	crossJoin *NestedLoopJoinOperator

	total  int64
	done   bool
	probes int64
}

func (op *JoinCountOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.done = false
	op.total = 0
	op.probes = 0

	if op.crossJoin != nil {
		return op.initCrossCount(ctx)
	}
	if op.indexJoin != nil {
		return op.initIndexJoinCount(ctx)
	}
	return nil
}

func (op *JoinCountOperator) initCrossCount(ctx context.Context) error {
	innerScan, ok := op.crossJoin.Inner.(*TableScanOperator)
	if !ok || innerScan.table == nil {
		return op.drainFallback(ctx, op.crossJoin)
	}
	innerView := innerScan.table
	if op.Sessions != nil {
		innerView = op.Sessions.Bind(innerView)
	}
	innerCount := int64(innerView.RowCount())
	if err := op.crossJoin.Outer.Init(ctx); err != nil {
		return err
	}
	var outerCount int64
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		_, err := op.crossJoin.Outer.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		outerCount++
	}
	op.total = outerCount * innerCount
	return nil
}

func (op *JoinCountOperator) initIndexJoinCount(ctx context.Context) error {
	ij := op.indexJoin
	probeView := ij.view
	if op.Sessions != nil {
		probeView = op.Sessions.Bind(ij.view)
	} else if ij.Sessions != nil {
		probeView = ij.Sessions.Bind(ij.view)
	}
	_, hasOverlay := ij.view.(table.IndexOverlay)
	tree := probeView.IndexTree(ij.indexName)
	if hasOverlay || tree == nil || !ij.canCountProbeDirectly() {
		if err := op.drainFallback(ctx, ij); err != nil {
			return err
		}
		op.probes = ij.probes
		return nil
	}
	if len(ij.probeVals) != len(ij.keys) {
		ij.probeVals = make([]any, len(ij.keys))
	}
	if err := ij.Outer.Init(ctx); err != nil {
		return err
	}
	defer func() { ij.currentOuter = nil }()
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		outerTup, err := ij.Outer.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		ij.currentOuter = outerTup
		lo, hi, inclLo, inclHi, ok, berr := ij.countProbeBounds()
		if berr != nil {
			return berr
		}
		c := 0
		if ok {
			op.probes++
			var cerr error
			c, cerr = tree.CountRange(lo, hi, inclLo, inclHi)
			if cerr != nil {
				return cerr
			}
		}
		if ij.Side == "left" && c == 0 {
			c = 1
		}
		op.total += int64(c)
	}
	return nil
}

func (op *JoinCountOperator) drainFallback(ctx context.Context, joinOp Operator) error {
	if err := joinOp.Init(ctx); err != nil {
		return err
	}
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		_, err := joinOp.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		op.total++
	}
}

func (op *JoinCountOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.done {
		return nil, io.EOF
	}
	op.done = true
	values := make([]any, len(op.Names))
	for i := range values {
		values[i] = op.total
	}
	return &Tuple{Values: values}, nil
}

func (op *JoinCountOperator) Close() error {
	if op.indexJoin != nil {
		return op.indexJoin.Close()
	}
	if op.crossJoin != nil {
		return op.crossJoin.Close()
	}
	return nil
}

func (op *JoinCountOperator) Schema() []string { return op.Names }

// Counters reports the probes performed by JoinCountOperator.
func (op *JoinCountOperator) Counters() OpCounters {
	return OpCounters{IndexProbes: op.probes}
}
