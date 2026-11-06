package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// WindowOperator computes whole-relation window assignments. The child is fully
// buffered, then each assignment produces one value per row: a scalar value, a
// whole-relation aggregate broadcast to every row, or an order-sensitive
// function (`row_number`, `first`, `last`, `lag`, `lead`) evaluated in input
// order.
//
// Order-sensitive functions read the input in its current order, so a preceding
// `sort` establishes the window order. Partitioning (`group`-scoped windows) and
// frames (`window rows:` / `range:`) are not supported in this slice; a caller
// must gate them in sema.
type WindowOperator struct {
	Child       Operator
	Assignments []prql.Assignment
	Params      []any

	specs  []windowSpec
	schema []string
	rows   []*Tuple
	cols   [][]any // cols[i] holds the per-row value of assignment i
	cursor int
}

// windowSpec is one assignment's compiled plan.
type windowSpec struct {
	kind   string // "scalar", "agg", "row_number", "first", "last", "lag", "lead"
	arg    prql.Expr
	newAcc func() aggAccumulator
}

// NewWindowOperator builds a window operator over child. It fails if an
// assignment is not a supported scalar expression or window-function call.
func NewWindowOperator(child Operator, assigns []prql.Assignment, params []any) (*WindowOperator, error) {
	specs, err := windowSpecs(assigns)
	if err != nil {
		return nil, err
	}
	schema := append([]string(nil), child.Schema()...)
	for _, a := range assigns {
		schema = append(schema, a.Name)
	}
	return &WindowOperator{
		Child:       child,
		Assignments: assigns,
		Params:      params,
		specs:       specs,
		schema:      schema,
	}, nil
}

// windowSpecs compiles window assignments. Aggregates reuse the aggregate
// accumulators; `first`/`last`/`lag`/`lead` carry the column to read.
func windowSpecs(assigns []prql.Assignment) ([]windowSpec, error) {
	specs := make([]windowSpec, len(assigns))
	for i, a := range assigns {
		call, ok := a.Value.(*prql.Call)
		if !ok {
			specs[i] = windowSpec{kind: "scalar", arg: a.Value}
			continue
		}
		switch call.Func {
		case "std.count":
			if len(call.Args) > 1 {
				return nil, fmt.Errorf("count takes at most one argument, got %d", len(call.Args))
			}
			var arg prql.Expr
			if len(call.Args) == 1 {
				arg = call.Args[0].Value
				if _, ok := arg.(*prql.RowRef); ok {
					arg = nil
				}
			}
			specs[i] = windowSpec{arg: arg, kind: "agg", newAcc: func() aggAccumulator { return &countAccumulator{} }}
		case "std.sum":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = windowSpec{arg: arg, kind: "agg", newAcc: func() aggAccumulator { return &sumAccumulator{} }}
		case "std.min":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = windowSpec{arg: arg, kind: "agg", newAcc: func() aggAccumulator { return &minMaxAccumulator{} }}
		case "std.max":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = windowSpec{
				arg: arg, kind: "agg",
				newAcc: func() aggAccumulator { return &minMaxAccumulator{max: true} },
			}
		case "std.average":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = windowSpec{arg: arg, kind: "agg", newAcc: func() aggAccumulator { return &avgAccumulator{} }}
		case "std.count_distinct":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = windowSpec{arg: arg, kind: "agg", newAcc: func() aggAccumulator {
				return &countDistinctAccumulator{seen: make(map[string]struct{})}
			}}
		case "std.stddev":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = windowSpec{arg: arg, kind: "agg", newAcc: func() aggAccumulator { return &stddevAccumulator{} }}
		case "std.row_number":
			if len(call.Args) != 0 {
				return nil, fmt.Errorf("row_number takes no arguments, got %d", len(call.Args))
			}
			specs[i] = windowSpec{kind: "row_number"}
		case "std.first", "std.last", "std.lag", "std.lead":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = windowSpec{arg: arg, kind: strings.TrimPrefix(call.Func, "std.")}
		default:
			return nil, fmt.Errorf("unsupported window function %q", call.Func)
		}
	}
	return specs, nil
}

// Init consumes the whole child relation, then computes each assignment's
// per-row values.
func (op *WindowOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.cursor = 0
	op.rows = op.rows[:0]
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
		op.rows = append(op.rows, tuple)
	}

	op.cols = make([][]any, len(op.specs))
	evalCtx := EvalContext{Params: op.Params}
	for i, spec := range op.specs {
		col, err := op.compute(spec, &evalCtx)
		if err != nil {
			return err
		}
		op.cols[i] = col
	}
	return nil
}

// compute produces the per-row values of one assignment.
func (op *WindowOperator) compute(spec windowSpec, evalCtx *EvalContext) ([]any, error) {
	col := make([]any, len(op.rows))
	switch spec.kind {
	case "scalar", "first", "last", "lag", "lead":
		for i := range op.rows {
			src := i
			switch spec.kind {
			case "first":
				src = 0
			case "last":
				src = len(op.rows) - 1
			case "lag":
				src = i - 1
			case "lead":
				src = i + 1
			}
			if src < 0 || src >= len(op.rows) {
				col[i] = nil // lag/lead at the edge, or an empty relation
				continue
			}
			evalCtx.Tuple = op.rows[src]
			v, err := Eval(spec.arg, evalCtx)
			if err != nil {
				return nil, err
			}
			col[i] = v
		}

	case "agg":
		acc := spec.newAcc()
		for i := range op.rows {
			val := any(noArg)
			if spec.arg != nil {
				evalCtx.Tuple = op.rows[i]
				v, err := Eval(spec.arg, evalCtx)
				if err != nil {
					return nil, err
				}
				val = v
			}
			if err := acc.add(val); err != nil {
				return nil, err
			}
		}
		result := acc.result()
		for i := range col {
			col[i] = result
		}

	case "row_number":
		for i := range col {
			col[i] = int64(i + 1)
		}
	}
	return col, nil
}

// Next emits the next buffered row with its window columns appended.
func (op *WindowOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.cursor >= len(op.rows) {
		return nil, io.EOF
	}
	row := op.rows[op.cursor]
	vals := make([]any, 0, len(row.Values)+len(op.specs))
	vals = append(vals, row.Values...)
	for i := range op.specs {
		vals = append(vals, op.cols[i][op.cursor])
	}
	op.cursor++
	return &Tuple{Values: vals}, nil
}

// Close releases the buffered relation.
func (op *WindowOperator) Close() error {
	op.rows = nil
	op.cols = nil
	return op.Child.Close()
}

// Schema returns the child's column names followed by the window assignments.
func (op *WindowOperator) Schema() []string { return op.schema }
