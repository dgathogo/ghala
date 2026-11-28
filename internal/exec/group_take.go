package exec

import (
	"context"
	"errors"
	"io"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// GroupTakeOperator partitions child tuples by Keys and retains the first N rows
// of each partition in input order. It is the engine behind
// `group <keys> (take N)` — the PRQL idiom for deduplication (`take 1`) and
// first-N-per-group. The output schema is the child's schema unchanged, and
// groups are emitted in first-seen order with each group's rows contiguous.
//
// The operator is blocking: it drains the child in Init and buffers the
// retained rows. Memory is bounded by the output size (one window per distinct
// key), not the input size.
type GroupTakeOperator struct {
	Child  Operator
	Keys   []prql.Assignment
	Limit  int64 // -1 means unbounded
	Offset int64
	Params []any

	schema  []string
	groups  []*groupTakeGroup
	index   map[string]*groupTakeGroup
	cursor  int
	rowIdx  int
	evalCtx EvalContext

	// keyBuf and keyVals are reused across input rows so the group-key path
	// stays allocation-light; the key is copied only when a group is created.
	keyBuf  []byte
	keyVals []any
}

// groupTakeGroup is one partition's retained rows and the number of rows seen
// for it so far, which drives the offset window.
type groupTakeGroup struct {
	rows []*Tuple
	seen int64
}

// NewGroupTakeOperator builds a group-take operator. A negative limit is
// unbounded; offset skips the first offset rows of each partition.
func NewGroupTakeOperator(
	child Operator,
	keys []prql.Assignment,
	limit, offset int64,
	params []any,
) *GroupTakeOperator {
	return &GroupTakeOperator{
		Child:  child,
		Keys:   keys,
		Limit:  limit,
		Offset: offset,
		Params: params,
		schema: child.Schema(),
	}
}

// Init consumes the whole child relation and retains each partition's window.
func (op *GroupTakeOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.evalCtx = EvalContext{Params: op.Params}
	op.index = make(map[string]*groupTakeGroup)
	op.groups = op.groups[:0]
	op.cursor = 0
	op.rowIdx = 0
	op.keyVals = make([]any, 0, len(op.Keys))

	if err := op.Child.Init(ctx); err != nil {
		return err
	}
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		tuple, err := op.Child.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err := op.accumulate(tuple); err != nil {
			return err
		}
	}
	return nil
}

// accumulate routes one input tuple to its partition and retains it when it
// falls inside the partition's window.
func (op *GroupTakeOperator) accumulate(tuple *Tuple) error {
	op.evalCtx.Tuple = tuple

	var g *groupTakeGroup
	if len(op.Keys) == 0 {
		// An empty key tuple is a single global partition.
		if len(op.groups) == 0 {
			op.groups = append(op.groups, &groupTakeGroup{})
		}
		g = op.groups[0]
	} else {
		op.keyBuf = op.keyBuf[:0]
		op.keyVals = op.keyVals[:0]
		for _, k := range op.Keys {
			v, err := Eval(k.Value, &op.evalCtx)
			if err != nil {
				return err
			}
			op.keyVals = append(op.keyVals, v)
			op.keyBuf = appendGroupKey(op.keyBuf, v)
		}
		// The compiler elides the string allocation for a map lookup keyed by
		// a []byte; only a new group pays for a stable copy.
		var ok bool
		g, ok = op.index[string(op.keyBuf)]
		if !ok {
			g = &groupTakeGroup{}
			op.index[string(op.keyBuf)] = g
			op.groups = append(op.groups, g)
		}
	}

	if op.inWindow(g.seen) {
		g.rows = append(g.rows, tuple.Clone())
	}
	g.seen++
	return nil
}

// inWindow reports whether the seen-th row of a partition falls inside the
// retained window [Offset, Offset+Limit).
func (op *GroupTakeOperator) inWindow(seen int64) bool {
	if seen < op.Offset {
		return false
	}
	return op.Limit < 0 || seen-op.Offset < op.Limit
}

// Next emits each group's retained rows, group by group.
func (op *GroupTakeOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	for op.cursor < len(op.groups) {
		g := op.groups[op.cursor]
		if op.rowIdx < len(g.rows) {
			t := g.rows[op.rowIdx]
			op.rowIdx++
			return t, nil
		}
		op.cursor++
		op.rowIdx = 0
	}
	return nil, io.EOF
}

func (op *GroupTakeOperator) Close() error {
	op.groups = nil
	op.index = nil
	op.keyBuf = nil
	op.keyVals = nil
	return op.Child.Close()
}

func (op *GroupTakeOperator) Schema() []string {
	return op.schema
}
