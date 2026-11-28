package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// WindowOperator computes window assignments. The child is fully buffered, then
// each assignment produces one value per row: a scalar value, an aggregate
// (broadcast over the whole partition, or computed over a frame), or an
// order-sensitive function (`row_number`, `first`, `last`, `lag`, `lead`,
// `rank`, `rank_dense`) evaluated in input order.
//
// Order-sensitive functions read the input in its current order, so a preceding
// `sort` establishes the window order. When Keys is non-empty the input is
// partitioned by the key values and every function is computed per partition;
// output row order is preserved. `rank`/`rank_dense` rank against Order. Frame,
// when non-nil, selects the rows each aggregate sees per row.
type WindowOperator struct {
	Child       Operator
	Keys        []prql.Assignment
	Assignments []prql.Assignment
	Order       []prql.SortField
	Frame       *prql.WindowFrame
	Params      []any

	specs  []windowSpec
	outPos []int // target output column index per assignment (replaces existing or appends)
	schema []string
	rows   []*Tuple
	parts  [][]int // partitions: row indices in input order
	cols   [][]any // cols[i] holds the per-row value of assignment i
	cursor int
}

// windowSpec is one assignment's compiled plan.
type windowSpec struct {
	kind   string // "scalar", "agg", "row_number", "first", "last", "lag", "lead", "rank", "rank_dense"
	arg    prql.Expr
	newAcc func() aggAccumulator
}

// NewWindowOperator builds a window operator over child. It fails if an
// assignment is not a supported scalar expression or window-function call.
func NewWindowOperator(
	child Operator,
	keys, assigns []prql.Assignment,
	order []prql.SortField,
	frame *prql.WindowFrame,
	params []any,
) (*WindowOperator, error) {
	specs, err := windowSpecs(assigns)
	if err != nil {
		return nil, err
	}
	schema := append([]string(nil), child.Schema()...)
	outPos := make([]int, len(assigns))
	for i, a := range assigns {
		pos := -1
		for j, col := range schema {
			if strings.EqualFold(col, a.Name) {
				pos = j
				break
			}
		}
		if pos >= 0 {
			schema[pos] = a.Name
			outPos[i] = pos
		} else {
			outPos[i] = len(schema)
			schema = append(schema, a.Name)
		}
	}
	return &WindowOperator{
		Child:       child,
		Keys:        keys,
		Assignments: assigns,
		Order:       order,
		Frame:       frame,
		Params:      params,
		specs:       specs,
		outPos:      outPos,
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
		case "std.rank", "std.rank_dense":
			if len(call.Args) != 0 {
				return nil, fmt.Errorf(
					"%s takes no arguments, got %d",
					strings.TrimPrefix(call.Func, "std."), len(call.Args),
				)
			}
			specs[i] = windowSpec{kind: strings.TrimPrefix(call.Func, "std.")}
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

// Init consumes the whole child relation, partitions it, then computes each
// assignment's per-row values.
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
		op.rows = append(op.rows, tuple.Clone())
	}

	evalCtx := EvalContext{Params: op.Params}
	parts, err := op.partitions(&evalCtx)
	if err != nil {
		return err
	}
	op.parts = parts

	op.cols = make([][]any, len(op.specs))
	for i, spec := range op.specs {
		col, err := op.compute(spec, &evalCtx)
		if err != nil {
			return err
		}
		op.cols[i] = col
	}
	return nil
}

// partitions groups row indices by the partition keys, preserving input order.
// With no keys the whole relation is one partition.
func (op *WindowOperator) partitions(evalCtx *EvalContext) ([][]int, error) {
	if len(op.Keys) == 0 {
		part := make([]int, len(op.rows))
		for i := range part {
			part[i] = i
		}
		return [][]int{part}, nil
	}
	index := make(map[string]int, len(op.rows))
	var parts [][]int
	var keyBuf []byte
	for i, row := range op.rows {
		keyBuf = keyBuf[:0]
		for _, k := range op.Keys {
			evalCtx.Tuple = row
			v, err := Eval(k.Value, evalCtx)
			if err != nil {
				return nil, err
			}
			keyBuf = appendGroupKey(keyBuf, v)
		}
		key := string(keyBuf)
		idx, ok := index[key]
		if !ok {
			idx = len(parts)
			index[key] = idx
			parts = append(parts, nil)
		}
		parts[idx] = append(parts[idx], i)
	}
	return parts, nil
}

// compute produces the per-row values of one assignment across all partitions.
func (op *WindowOperator) compute(spec windowSpec, evalCtx *EvalContext) ([]any, error) {
	col := make([]any, len(op.rows))
	switch spec.kind {
	case "scalar", "first", "last", "lag", "lead":
		for _, part := range op.parts {
			for pos, rowIdx := range part {
				src := rowIdx
				switch spec.kind {
				case "first":
					src = part[0]
				case "last":
					src = part[len(part)-1]
				case "lag":
					if pos == 0 {
						col[rowIdx] = nil
						continue
					}
					src = part[pos-1]
				case "lead":
					if pos == len(part)-1 {
						col[rowIdx] = nil
						continue
					}
					src = part[pos+1]
				}
				evalCtx.Tuple = op.rows[src]
				v, err := Eval(spec.arg, evalCtx)
				if err != nil {
					return nil, err
				}
				col[rowIdx] = v
			}
		}

	case "agg":
		for _, part := range op.parts {
			switch {
			case op.Frame == nil:
				// Whole-partition aggregate: one pass, broadcast to every row.
				acc := spec.newAcc()
				for _, rowIdx := range part {
					if err := op.addAgg(spec, acc, rowIdx, evalCtx); err != nil {
						return nil, err
					}
				}
				result := acc.result()
				for _, rowIdx := range part {
					col[rowIdx] = result
				}
			case op.isExpanding():
				// Running aggregate: one pass, snapshot after each row.
				acc := spec.newAcc()
				for _, rowIdx := range part {
					if err := op.addAgg(spec, acc, rowIdx, evalCtx); err != nil {
						return nil, err
					}
					col[rowIdx] = acc.result()
				}
			default:
				// General frame: recompute over the frame for each row.
				for pos, rowIdx := range part {
					frameRows, err := op.frameIndices(part, pos, evalCtx)
					if err != nil {
						return nil, err
					}
					acc := spec.newAcc()
					for _, fr := range frameRows {
						if err := op.addAgg(spec, acc, fr, evalCtx); err != nil {
							return nil, err
						}
					}
					col[rowIdx] = acc.result()
				}
			}
		}

	case "row_number":
		for _, part := range op.parts {
			for pos, rowIdx := range part {
				col[rowIdx] = int64(pos + 1)
			}
		}

	case "rank", "rank_dense":
		for _, part := range op.parts {
			var prev []byte
			var rank, dense int64
			for pos, rowIdx := range part {
				key, err := op.orderKey(rowIdx, evalCtx)
				if err != nil {
					return nil, err
				}
				if pos == 0 || string(prev) != string(key) {
					rank = int64(pos + 1)
					dense++
				}
				if spec.kind == "rank" {
					col[rowIdx] = rank
				} else {
					col[rowIdx] = dense
				}
				prev = key
			}
		}
	}
	return col, nil
}

// addAgg feeds one row's value into an aggregate accumulator.
func (op *WindowOperator) addAgg(spec windowSpec, acc aggAccumulator, rowIdx int, evalCtx *EvalContext) error {
	val := any(noArg)
	if spec.arg != nil {
		evalCtx.Tuple = op.rows[rowIdx]
		v, err := Eval(spec.arg, evalCtx)
		if err != nil {
			return err
		}
		val = v
	}
	return acc.add(val)
}

// isExpanding reports whether the frame is `rows:..0`, the running aggregate
// the incremental one-pass path serves.
func (op *WindowOperator) isExpanding() bool {
	f := op.Frame
	return f != nil && f.Kind == prql.FrameRows && f.Start == nil && f.End != nil && *f.End == 0
}

// frameIndices returns the row indices the frame includes for the row at
// position pos within part.
func (op *WindowOperator) frameIndices(part []int, pos int, evalCtx *EvalContext) ([]int, error) {
	f := op.Frame
	switch f.Kind {
	case prql.FrameRows:
		lo, hi := 0, len(part)-1
		if f.Start != nil {
			lo = pos + int(*f.Start)
		}
		if f.End != nil {
			hi = pos + int(*f.End)
		}
		if lo < 0 {
			lo = 0
		}
		if hi >= len(part) {
			hi = len(part) - 1
		}
		if lo > hi {
			return nil, nil
		}
		return part[lo : hi+1], nil

	case prql.FrameRange:
		cur, curNull, err := op.orderValue(part[pos], evalCtx)
		if err != nil {
			return nil, err
		}
		if curNull {
			var out []int
			for _, rowIdx := range part {
				_, isNull, err := op.orderValue(rowIdx, evalCtx)
				if err != nil {
					return nil, err
				}
				if isNull {
					out = append(out, rowIdx)
				}
			}
			return out, nil
		}
		desc := len(op.Order) == 1 && op.Order[0].Desc
		loVal := math.Inf(-1)
		hiVal := math.Inf(1)
		if desc {
			if f.Start != nil {
				hiVal = cur - *f.Start
			}
			if f.End != nil {
				loVal = cur - *f.End
			}
		} else {
			if f.Start != nil {
				loVal = cur + *f.Start
			}
			if f.End != nil {
				hiVal = cur + *f.End
			}
		}
		var out []int
		for _, rowIdx := range part {
			v, isNull, err := op.orderValue(rowIdx, evalCtx)
			if err != nil {
				return nil, err
			}
			if !isNull && v >= loVal && v <= hiVal {
				out = append(out, rowIdx)
			}
		}
		return out, nil

	default:
		return nil, fmt.Errorf("unknown window frame kind %d", f.Kind)
	}
}

// orderValue evaluates the single order field for a row as a float, for range
// frame arithmetic. NULL returns isNull=true.
func (op *WindowOperator) orderValue(rowIdx int, evalCtx *EvalContext) (float64, bool, error) {
	if len(op.Order) != 1 {
		return 0, false, fmt.Errorf("range frame requires exactly one order field, got %d", len(op.Order))
	}
	evalCtx.Tuple = op.rows[rowIdx]
	v, err := Eval(op.Order[0].Expr, evalCtx)
	if err != nil {
		return 0, false, err
	}
	if v == nil {
		return 0, true, nil
	}
	switch n := v.(type) {
	case int64:
		return float64(n), false, nil
	case int:
		return float64(n), false, nil
	case int32:
		return float64(n), false, nil
	case float64:
		return n, false, nil
	case float32:
		return float64(n), false, nil
	case encoding.Date:
		return float64(n.Days), false, nil
	case encoding.TimestampTZ:
		return float64(n.Nanos), false, nil
	default:
		return 0, false, fmt.Errorf("range frame requires a numeric order value, got %T", v)
	}
}

// orderKey encodes the row's Order key values into a comparable byte string.
func (op *WindowOperator) orderKey(rowIdx int, evalCtx *EvalContext) ([]byte, error) {
	var b []byte
	for _, sf := range op.Order {
		evalCtx.Tuple = op.rows[rowIdx]
		v, err := Eval(sf.Expr, evalCtx)
		if err != nil {
			return nil, err
		}
		b = appendGroupKey(b, v)
	}
	return b, nil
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
	vals := make([]any, len(op.schema))
	copy(vals, row.Values)
	for i, pos := range op.outPos {
		vals[pos] = op.cols[i][op.cursor]
	}
	op.cursor++
	return &Tuple{Values: vals}, nil
}

// Close releases the buffered relation.
func (op *WindowOperator) Close() error {
	op.rows = nil
	op.cols = nil
	op.parts = nil
	return op.Child.Close()
}

// Schema returns the child's column names followed by the window assignments.
func (op *WindowOperator) Schema() []string { return op.schema }
