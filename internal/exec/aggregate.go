package exec

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// HashAggregateOperator groups child tuples by Keys and computes the aggregate
// Assignments for each group. A nil or empty Keys means a single global group,
// so an ungrouped aggregate always emits exactly one row — even over an empty
// input.
type HashAggregateOperator struct {
	Child       Operator
	Keys        []prql.Assignment
	Assignments []prql.Assignment
	Params      []any

	specs   []aggSpec
	schema  []string
	groups  []*aggGroup
	index   map[string]*aggGroup
	cursor  int
	evalCtx EvalContext

	// keyBuf and keyVals are reused across input rows so the group-key path
	// stays allocation-light; keyVals is copied only when a group is created.
	keyBuf  []byte
	keyVals []any
}

// aggSpec is one assignment's compiled aggregate: the accumulator factory and
// the argument expression to evaluate per input row (nil for an aggregate that
// counts rows, such as `count` or `count this`).
type aggSpec struct {
	arg prql.Expr
	new func() aggAccumulator
}

// aggGroup is one group's accumulated state: the key values, retained for the
// output row, and one accumulator per assignment.
type aggGroup struct {
	keyValues []any
	accs      []aggAccumulator
}

// aggAccumulator folds the input values of one aggregate into a single result.
type aggAccumulator interface {
	add(val any) error
	result() any
}

// noArg is the value fed to an accumulator whose aggregate counts rows rather
// than a column, so it is never null and every row is counted.
var noArg = struct{}{}

// NewHashAggregateOperator builds a hash-aggregate operator. keys may be nil for
// an ungrouped aggregate. It fails if an assignment is not a supported
// aggregate call.
func NewHashAggregateOperator(
	child Operator,
	keys, assigns []prql.Assignment,
	params []any,
) (*HashAggregateOperator, error) {
	specs, err := aggregateSpecs(assigns)
	if err != nil {
		return nil, err
	}
	schema := make([]string, 0, len(keys)+len(assigns))
	for _, k := range keys {
		schema = append(schema, k.Name)
	}
	for _, a := range assigns {
		schema = append(schema, a.Name)
	}
	return &HashAggregateOperator{
		Child:       child,
		Keys:        keys,
		Assignments: assigns,
		Params:      params,
		specs:       specs,
		schema:      schema,
	}, nil
}

// aggregateSpecs compiles the aggregate assignments. Only `count` is supported
// in this slice; anything else is refused.
func aggregateSpecs(assigns []prql.Assignment) ([]aggSpec, error) {
	specs := make([]aggSpec, len(assigns))
	for i, a := range assigns {
		call, ok := a.Value.(*prql.Call)
		if !ok {
			return nil, fmt.Errorf("aggregate %q is not an aggregate call", a.Name)
		}
		switch call.Func {
		case "std.count":
			if len(call.Args) > 1 {
				return nil, fmt.Errorf("count takes at most one argument, got %d", len(call.Args))
			}
			var arg prql.Expr
			if len(call.Args) == 1 {
				arg = call.Args[0].Value
				// A whole-row reference (`count this`) is never null, so it
				// counts every row and needs no per-row evaluation.
				if _, ok := arg.(*prql.RowRef); ok {
					arg = nil
				}
			}
			specs[i] = aggSpec{arg: arg, new: func() aggAccumulator { return &countAccumulator{} }}
		default:
			return nil, fmt.Errorf("unsupported aggregate function %q", call.Func)
		}
	}
	return specs, nil
}

// Init consumes the whole child relation and builds the groups.
func (op *HashAggregateOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.evalCtx = EvalContext{Params: op.Params}
	op.index = make(map[string]*aggGroup)
	op.groups = op.groups[:0]
	op.cursor = 0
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
	// An ungrouped aggregate over an empty input still produces one row.
	if len(op.Keys) == 0 && len(op.groups) == 0 {
		op.groups = append(op.groups, &aggGroup{accs: op.newAccumulators()})
	}
	return nil
}

// accumulate folds one input tuple into its group, creating the group on first
// sight.
func (op *HashAggregateOperator) accumulate(tuple *Tuple) error {
	op.evalCtx.Tuple = tuple

	var g *aggGroup
	if len(op.Keys) == 0 {
		if len(op.groups) == 0 {
			op.groups = append(op.groups, &aggGroup{accs: op.newAccumulators()})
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
			kv := make([]any, len(op.keyVals))
			copy(kv, op.keyVals)
			g = &aggGroup{keyValues: kv, accs: op.newAccumulators()}
			op.index[string(op.keyBuf)] = g
			op.groups = append(op.groups, g)
		}
	}

	for i, spec := range op.specs {
		val := any(noArg)
		if spec.arg != nil {
			v, err := Eval(spec.arg, &op.evalCtx)
			if err != nil {
				return err
			}
			val = v
		}
		if err := g.accs[i].add(val); err != nil {
			return err
		}
	}
	return nil
}

func (op *HashAggregateOperator) newAccumulators() []aggAccumulator {
	accs := make([]aggAccumulator, len(op.specs))
	for i, spec := range op.specs {
		accs[i] = spec.new()
	}
	return accs
}

// Next emits one row per group: the key values followed by the aggregate
// results.
func (op *HashAggregateOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.cursor >= len(op.groups) {
		return nil, io.EOF
	}
	g := op.groups[op.cursor]
	op.cursor++

	values := make([]any, 0, len(g.keyValues)+len(g.accs))
	values = append(values, g.keyValues...)
	for _, acc := range g.accs {
		values = append(values, acc.result())
	}
	return &Tuple{Values: values}, nil
}

func (op *HashAggregateOperator) Close() error {
	op.groups = nil
	op.index = nil
	op.keyBuf = nil
	op.keyVals = nil
	return op.Child.Close()
}

func (op *HashAggregateOperator) Schema() []string {
	return op.schema
}

// countAccumulator counts the non-null values it is fed. An aggregate that
// counts rows is fed a non-null sentinel per row, so it counts rows; `count
// expr` counts the rows where expr is non-null.
type countAccumulator struct{ n int64 }

func (a *countAccumulator) add(val any) error {
	if !isNullValue(val) {
		a.n++
	}
	return nil
}

func (a *countAccumulator) result() any { return a.n }

// appendGroupKey appends a canonical, collision-free encoding of v to b, so two
// rows group together exactly when their key values are equal. The encoding is
// type-tagged, so an int 1 and a text "1" never collide.
func appendGroupKey(b []byte, v any) []byte {
	if isNullValue(v) {
		return append(b, 'n')
	}
	switch val := v.(type) {
	case int64:
		return appendKeyUint64(append(b, 'i'), uint64(val))
	case int:
		return appendKeyUint64(append(b, 'i'), uint64(val))
	case int32:
		return appendKeyUint64(append(b, 'i'), uint64(val))
	case float64:
		return appendKeyUint64(append(b, 'f'), math.Float64bits(val))
	case float32:
		return appendKeyUint64(append(b, 'f'), math.Float64bits(float64(val)))
	case string:
		b = appendKeyUint64(append(b, 's'), uint64(len(val)))
		return append(b, val...)
	case bool:
		if val {
			return append(b, 'b', 1)
		}
		return append(b, 'b', 0)
	case []byte:
		b = appendKeyUint64(append(b, 'y'), uint64(len(val)))
		return append(b, val...)
	case encoding.EnumValue:
		b = appendKeyUint64(append(b, 'e'), uint64(val.TypeID))
		return appendKeyUint64(b, uint64(uint16(val.Value)))
	case encoding.TimestampTZ:
		return appendKeyUint64(append(b, 't'), uint64(val.Nanos))
	case encoding.Date:
		return appendKeyUint64(append(b, 'd'), uint64(uint32(val.Days)))
	case encoding.TimeOfDay:
		return appendKeyUint64(append(b, 'T'), uint64(val.Nanos))
	case *composite.Record:
		return appendCompositeKey(b, val)
	default:
		return append(b, fmt.Sprintf("?%T:%v", v, v)...)
	}
}

// appendCompositeKey encodes a composite value by its type and its fields in
// FieldID order, so the encoding is independent of map iteration order.
func appendCompositeKey(b []byte, rec *composite.Record) []byte {
	b = append(b, 'c')
	if rec == nil || rec.Null {
		return append(b, 0)
	}
	b = appendKeyUint64(append(b, 1), uint64(rec.TypeID))
	ids := make([]catalog.FieldID, 0, len(rec.Fields))
	for id := range rec.Fields {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		b = appendKeyUint64(b, uint64(id))
		b = appendGroupKey(b, rec.Fields[id])
	}
	return b
}

func appendKeyUint64(b []byte, v uint64) []byte {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	return append(b, buf[:]...)
}
