package exec

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/composite"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/prql"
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

	// Flat unboxed fast path for single-key count/sum/min/max/average.
	fastKeyCol   int
	fastSpecs    []flatAggSpec
	fastMode     fastKeyMode
	nullGroupIdx int
	strIdx       map[string]int
	intIdx       map[int64]int
	fastKeys     []any
	fastSlots    []flatAggSlot
	batchTuple   Tuple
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
	fastKeyCol, fastSpecs, fastOK := compileFastAggPlan(keys, specs, assigns)
	if !fastOK {
		fastSpecs = nil
	}
	return &HashAggregateOperator{
		Child:        child,
		Keys:         keys,
		Assignments:  assigns,
		Params:       params,
		specs:        specs,
		schema:       schema,
		fastKeyCol:   fastKeyCol,
		fastSpecs:    fastSpecs,
		nullGroupIdx: -1,
	}, nil
}

// aggregateSpecs compiles the aggregate assignments. `count`, `sum`, `min`,
// `max`, and `average` are supported; anything else is refused.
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
		case "std.sum":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = aggSpec{arg: arg, new: func() aggAccumulator { return &sumAccumulator{} }}
		case "std.min":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = aggSpec{arg: arg, new: func() aggAccumulator { return &minMaxAccumulator{} }}
		case "std.max":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = aggSpec{arg: arg, new: func() aggAccumulator { return &minMaxAccumulator{max: true} }}
		case "std.average":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = aggSpec{arg: arg, new: func() aggAccumulator { return &avgAccumulator{} }}
		case "std.count_distinct":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = aggSpec{arg: arg, new: func() aggAccumulator {
				return &countDistinctAccumulator{seen: make(map[string]struct{})}
			}}
		case "std.stddev":
			arg, err := singleAggregateArg(call)
			if err != nil {
				return nil, err
			}
			specs[i] = aggSpec{arg: arg, new: func() aggAccumulator { return &stddevAccumulator{} }}
		default:
			return nil, fmt.Errorf("unsupported aggregate function %q", call.Func)
		}
	}
	return specs, nil
}

// singleAggregateArg returns the sole argument expression of an aggregate call.
func singleAggregateArg(call *prql.Call) (prql.Expr, error) {
	if len(call.Args) != 1 {
		return nil, fmt.Errorf(
			"%s takes exactly one argument, got %d",
			strings.TrimPrefix(call.Func, "std."),
			len(call.Args),
		)
	}
	return call.Args[0].Value, nil
}

// Init consumes the whole child relation and builds the groups.
func (op *HashAggregateOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.evalCtx = EvalContext{Params: op.Params}
	clear(op.groups)
	op.groups = op.groups[:0]
	op.cursor = 0
	op.fastMode = fastKeyUnset
	op.resetFastState()
	clear(op.keyVals)
	op.keyVals = op.keyVals[:0]
	op.batchTuple = Tuple{}
	if op.fastSpecs != nil {
		op.index = nil
	} else {
		op.index = make(map[string]*aggGroup)
		if cap(op.keyVals) < len(op.Keys) {
			op.keyVals = make([]any, 0, len(op.Keys))
		}
	}

	if err := op.Child.Init(ctx); err != nil {
		return err
	}
	if BatchesPage(op.Child) {
		if err := op.consumeChildBatches(ctx); err != nil {
			return err
		}
	} else if err := op.consumeChildRows(ctx); err != nil {
		return err
	}
	// An ungrouped aggregate over an empty input still produces one row.
	if len(op.Keys) == 0 && len(op.groups) == 0 {
		op.groups = append(op.groups, &aggGroup{accs: op.newAccumulators()})
	}
	return nil
}

func (op *HashAggregateOperator) useFastPath() bool {
	return op.fastSpecs != nil && op.fastMode != fastKeyMigrated
}

func (op *HashAggregateOperator) consumeChildBatches(ctx context.Context) error {
	bo := op.Child.(BatchOperator)
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		batch, err := bo.NextBatch(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if batch == nil {
			continue
		}
		for i, row := range batch.Rows {
			if op.useFastPath() {
				if err := op.accumulateFastRow(row); err != nil {
					return err
				}
				continue
			}
			if i < len(batch.RowIDs) {
				op.batchTuple.RowID = batch.RowIDs[i]
			} else {
				op.batchTuple.RowID = 0
			}
			op.batchTuple.Values = row
			if err := op.accumulate(&op.batchTuple); err != nil {
				return err
			}
		}
	}
}

func (op *HashAggregateOperator) consumeChildRows(ctx context.Context) error {
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		tuple, err := op.Child.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if op.useFastPath() {
			if err := op.accumulateFastRow(tuple.Values); err != nil {
				return err
			}
			continue
		}
		if err := op.accumulate(tuple); err != nil {
			return err
		}
	}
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
	if op.useFastPath() {
		if op.cursor >= len(op.fastKeys) {
			return nil, io.EOF
		}
		gi := op.cursor
		op.cursor++
		nSpecs := len(op.fastSpecs)
		base := gi * nSpecs
		values := make([]any, 1+nSpecs)
		values[0] = op.fastKeys[gi]
		for si, spec := range op.fastSpecs {
			values[1+si] = op.fastSlots[base+si].result(spec.kind)
		}
		return &Tuple{Values: values}, nil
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
	op.fastKeys = nil
	op.fastSlots = nil
	op.strIdx = nil
	op.intIdx = nil
	op.nullGroupIdx = -1
	op.batchTuple = Tuple{}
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

// sumAccumulator sums the non-null values it is fed. It stays integral while
// every value is an integer and promotes to float on the first float, so an int
// column sums to an int and a float column to a float. An empty (or all-null)
// group yields NULL, matching SQL.
type sumAccumulator struct {
	iSum    int64
	fSum    float64
	seen    bool
	isFloat bool
}

func (a *sumAccumulator) add(val any) error {
	if isNullValue(val) {
		return nil
	}
	if !a.isFloat {
		if i, ok := toInt64(val); ok {
			a.iSum += i
			a.seen = true
			return nil
		}
	}
	f, ok := toFloat64(val)
	if !ok {
		return fmt.Errorf("sum: cannot add %T", val)
	}
	if !a.isFloat {
		a.fSum = float64(a.iSum)
		a.isFloat = true
	}
	a.fSum += f
	a.seen = true
	return nil
}

func (a *sumAccumulator) result() any {
	if !a.seen {
		return nil
	}
	if a.isFloat {
		return a.fSum
	}
	return a.iSum
}

// minMaxAccumulator tracks the minimum (or maximum) of the non-null values it
// is fed. An empty (or all-null) group yields NULL.
type minMaxAccumulator struct {
	best any
	seen bool
	max  bool
}

func (a *minMaxAccumulator) add(val any) error {
	if isNullValue(val) {
		return nil
	}
	if !a.seen {
		a.best = val
		a.seen = true
		return nil
	}
	cmp := CompareValues(val, a.best)
	if (a.max && cmp > 0) || (!a.max && cmp < 0) {
		a.best = val
	}
	return nil
}

func (a *minMaxAccumulator) result() any {
	if !a.seen {
		return nil
	}
	return a.best
}

// avgAccumulator computes the mean of the non-null values it is fed. An empty
// (or all-null) group yields NULL.
type avgAccumulator struct {
	sum   float64
	count int64
}

func (a *avgAccumulator) add(val any) error {
	if isNullValue(val) {
		return nil
	}
	f, ok := toFloat64(val)
	if !ok {
		return fmt.Errorf("average: cannot average %T", val)
	}
	a.sum += f
	a.count++
	return nil
}

func (a *avgAccumulator) result() any {
	if a.count == 0 {
		return nil
	}
	return a.sum / float64(a.count)
}

// countDistinctAccumulator counts the distinct non-null values it is fed. The
// distinct set is keyed by the same canonical encoding the group keys use, so
// values of different types never collide.
type countDistinctAccumulator struct {
	seen map[string]struct{}
	buf  []byte
}

func (a *countDistinctAccumulator) add(val any) error {
	if isNullValue(val) {
		return nil
	}
	a.buf = appendGroupKey(a.buf[:0], val)
	// The lookup does not allocate; only a new distinct value pays for a
	// stable copy of the key.
	if _, ok := a.seen[string(a.buf)]; !ok {
		a.seen[string(a.buf)] = struct{}{}
	}
	return nil
}

func (a *countDistinctAccumulator) result() any { return int64(len(a.seen)) }

// stddevAccumulator computes the sample standard deviation (the n-1
// denominator, matching SQL's STDDEV) of the non-null values it is fed, using
// Welford's online algorithm. Fewer than two values yields NULL.
type stddevAccumulator struct {
	n    int64
	mean float64
	m2   float64
}

func (a *stddevAccumulator) add(val any) error {
	if isNullValue(val) {
		return nil
	}
	f, ok := toFloat64(val)
	if !ok {
		return fmt.Errorf("stddev: cannot average %T", val)
	}
	a.n++
	delta := f - a.mean
	a.mean += delta / float64(a.n)
	a.m2 += delta * (f - a.mean)
	return nil
}

func (a *stddevAccumulator) result() any {
	if a.n < 2 {
		return nil
	}
	return math.Sqrt(a.m2 / float64(a.n-1))
}

// appendGroupKey appends a canonical, collision-free encoding of v to b, so two
// rows group together exactly when their key values are equal. The encoding is
// type-tagged, so an int 1 and a text "1" never collide, but numeric values that
// compare equal share a key: an int 1 and a float 1.0 encode identically, matching
// CompareValues.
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
		if math.IsNaN(val) {
			return appendKeyUint64(append(b, 'f'), math.Float64bits(math.NaN()))
		}
		if key, ok := integralKey(val); ok {
			return appendKeyUint64(append(b, 'i'), uint64(key))
		}
		return appendKeyUint64(append(b, 'f'), math.Float64bits(val))
	case float32:
		f := float64(val)
		if math.IsNaN(f) {
			return appendKeyUint64(append(b, 'f'), math.Float64bits(math.NaN()))
		}
		if key, ok := integralKey(f); ok {
			return appendKeyUint64(append(b, 'i'), uint64(key))
		}
		return appendKeyUint64(append(b, 'f'), math.Float64bits(f))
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
		return appendKeyUint64(append(b, 't'), uint64(val.ToTime().UnixNano()))
	case encoding.TimeOfDay:
		return appendKeyUint64(append(b, 'T'), uint64(val.Nanos))
	case time.Time:
		return appendKeyUint64(append(b, 't'), uint64(val.UTC().UnixNano()))
	case []any:
		b = appendKeyUint64(append(b, 'A'), uint64(len(val)))
		for _, item := range val {
			b = appendGroupKey(b, item)
		}
		return b
	case *TupleValue:
		if val == nil {
			return append(b, 'n')
		}
		b = appendKeyUint64(append(b, 'P'), uint64(len(val.Fields)))
		for _, item := range val.Fields {
			b = appendGroupKey(b, item.Value)
		}
		return b
	case *composite.Record:
		return appendCompositeKey(b, val)
	default:
		return append(b, fmt.Sprintf("?%T:%v", v, v)...)
	}
}

// appendCompositeKey encodes a composite value by its type and its fields in
// FieldID order, prefixed by field count so multi-column keys cannot collide.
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
	slices.Sort(ids)
	b = appendKeyUint64(b, uint64(len(ids)))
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
