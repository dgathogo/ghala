package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"ghala.dev/internal/composite"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/table"
)

type sliceTestOp struct {
	schema      []string
	rows        [][]any
	batchesPage bool
	batchSize   int
	emitNil     bool
	idx         int
	batchCalls  int
	closed      bool
	batch       Batch
}

func (o *sliceTestOp) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	o.idx = 0
	o.batchCalls = 0
	return nil
}

func (o *sliceTestOp) BatchesPage() bool {
	return o.batchesPage
}

func (o *sliceTestOp) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if o.idx >= len(o.rows) {
		return nil, io.EOF
	}
	row := o.rows[o.idx]
	rid := page.RowID(o.idx + 1)
	o.idx++
	return &Tuple{RowID: rid, Values: row}, nil
}

func (o *sliceTestOp) NextBatch(ctx context.Context) (*Batch, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	o.batchCalls++
	if o.emitNil && o.batchCalls == 1 {
		return nil, nil
	}
	if o.emitNil && o.batchCalls == 2 {
		o.batch.RowIDs = o.batch.RowIDs[:0]
		o.batch.Rows = o.batch.Rows[:0]
		return &o.batch, nil
	}
	if o.idx >= len(o.rows) {
		return nil, io.EOF
	}
	bs := o.batchSize
	if bs <= 0 {
		bs = 64
	}
	end := min(o.idx+bs, len(o.rows))
	n := end - o.idx
	o.batch.RowIDs = o.batch.RowIDs[:0]
	o.batch.Rows = o.batch.Rows[:0]
	for i := range n {
		o.batch.RowIDs = append(o.batch.RowIDs, page.RowID(o.idx+i+1))
		o.batch.Rows = append(o.batch.Rows, o.rows[o.idx+i])
	}
	o.idx = end
	return &o.batch, nil
}

func (o *sliceTestOp) Close() error {
	o.closed = true
	return nil
}

func (o *sliceTestOp) Schema() []string { return o.schema }

type cancelMidChildOp struct {
	inner      *sliceTestOp
	cancelAt   int
	cancelFunc context.CancelFunc
	seen       int
}

func (c *cancelMidChildOp) Init(ctx context.Context) error {
	c.seen = 0
	return c.inner.Init(ctx)
}

func (c *cancelMidChildOp) Next(ctx context.Context) (*Tuple, error) {
	c.seen++
	if c.seen == c.cancelAt {
		c.cancelFunc()
	}
	return c.inner.Next(ctx)
}

func (c *cancelMidChildOp) Close() error     { return c.inner.Close() }
func (c *cancelMidChildOp) Schema() []string { return c.inner.Schema() }

type cancelMidBatchChildOp struct {
	inner      *sliceTestOp
	cancelAt   int
	cancelFunc context.CancelFunc
	batches    int
}

func (c *cancelMidBatchChildOp) Init(ctx context.Context) error {
	c.batches = 0
	return c.inner.Init(ctx)
}

func (c *cancelMidBatchChildOp) BatchesPage() bool { return true }

func (c *cancelMidBatchChildOp) Next(ctx context.Context) (*Tuple, error) {
	return c.inner.Next(ctx)
}

func (c *cancelMidBatchChildOp) NextBatch(ctx context.Context) (*Batch, error) {
	c.batches++
	if c.batches == c.cancelAt {
		c.cancelFunc()
	}
	return c.inner.NextBatch(ctx)
}

func (c *cancelMidBatchChildOp) Close() error     { return c.inner.Close() }
func (c *cancelMidBatchChildOp) Schema() []string { return c.inner.Schema() }

func allSixAggSpecInputs() (keys, assigns []prql.Assignment) {
	keys = []prql.Assignment{
		{Name: "k", Value: &prql.ColumnRef{Name: "k", Index: 0}},
	}
	assigns = []prql.Assignment{
		{Name: "c_row", Value: &prql.Call{Func: "std.count"}},
		{
			Name: "c_this",
			Value: &prql.Call{
				Func: "std.count",
				Args: []prql.CallArg{{Value: &prql.RowRef{Names: []string{"k", "v", "s"}}}},
			},
		},
		{
			Name: "c_col",
			Value: &prql.Call{
				Func: "std.count",
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			},
		},
		{
			Name: "total",
			Value: &prql.Call{
				Func: "std.sum",
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			},
		},
		{
			Name: "lo",
			Value: &prql.Call{
				Func: "std.min",
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			},
		},
		{
			Name: "hi",
			Value: &prql.Call{
				Func: "std.max",
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			},
		},
		{
			Name: "avg_v",
			Value: &prql.Call{
				Func: "std.average",
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			},
		},
	}
	return keys, assigns
}

func runHashAggPair(
	t *testing.T,
	rows [][]any,
	batchesPage bool,
) (fastOut, genOut []*Tuple) {
	t.Helper()
	keys, assigns := allSixAggSpecInputs()

	fastChild := &sliceTestOp{
		schema:      []string{"k", "v", "s"},
		rows:        rows,
		batchesPage: batchesPage,
		batchSize:   3,
		emitNil:     batchesPage,
	}
	fastOp, err := NewHashAggregateOperator(fastChild, keys, assigns, nil)
	if err != nil {
		t.Fatalf("NewHashAggregateOperator fast: %v", err)
	}
	if fastOp.fastSpecs == nil {
		t.Fatal("expected fastSpecs to be compiled")
	}
	fastOut = drainPlan(t, fastOp)

	genChild := &sliceTestOp{schema: []string{"k", "v", "s"}, rows: rows, batchesPage: false}
	genOp, err := NewHashAggregateOperator(genChild, keys, assigns, nil)
	if err != nil {
		t.Fatalf("NewHashAggregateOperator gen: %v", err)
	}
	genOp.fastSpecs = nil
	genOut = drainPlan(t, genOp)
	return fastOut, genOut
}

func assertSameValue(t *testing.T, ctx string, got, want any) {
	t.Helper()
	if got == nil && want == nil {
		return
	}
	if gc, ok := got.(*composite.Record); ok {
		wc, ok2 := want.(*composite.Record)
		if !ok2 {
			t.Errorf("%s: got %#v (%T), want %#v (%T)", ctx, got, got, want, want)
			return
		}
		if (gc == nil) != (wc == nil) {
			t.Errorf("%s: nilness mismatch got %#v, want %#v", ctx, gc, wc)
			return
		}
		if gc == nil {
			return
		}
		if gc.TypeID != wc.TypeID || gc.Null != wc.Null ||
			!maps.EqualFunc(gc.Fields, wc.Fields, func(a, b any) bool {
				return CompareValues(a, b) == 0 && fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b)
			}) {
			t.Errorf("%s: composite got %#v, want %#v", ctx, gc, wc)
		}
		return
	}
	if gt, ok := got.(*TupleValue); ok && gt == nil {
		if wt, ok2 := want.(*TupleValue); ok2 && wt == nil {
			return
		}
	}
	if gf, ok := got.(float64); ok {
		wf, ok2 := want.(float64)
		if ok2 {
			if math.IsNaN(gf) && math.IsNaN(wf) {
				return
			}
			if gf == wf && math.Signbit(gf) == math.Signbit(wf) {
				return
			}
			t.Errorf("%s: float64 got %g (sign=%v), want %g (sign=%v)",
				ctx, gf, math.Signbit(gf), wf, math.Signbit(wf))
			return
		}
	}
	if gf, ok := got.(float32); ok {
		wf, ok2 := want.(float32)
		if ok2 {
			if math.IsNaN(float64(gf)) && math.IsNaN(float64(wf)) {
				return
			}
			if gf == wf && math.Signbit(float64(gf)) == math.Signbit(float64(wf)) {
				return
			}
			t.Errorf("%s: float32 got %g (sign=%v), want %g (sign=%v)",
				ctx, gf, math.Signbit(float64(gf)), wf, math.Signbit(float64(wf)))
			return
		}
	}
	if CompareValues(got, want) == 0 && fmt.Sprintf("%T", got) == fmt.Sprintf("%T", want) {
		return
	}
	t.Errorf("%s: got %#v (%T), want %#v (%T)", ctx, got, got, want, want)
}

func assertAggParity(t *testing.T, name string, fastOut, genOut []*Tuple) {
	t.Helper()
	if len(fastOut) != len(genOut) {
		t.Fatalf("%s: group count got %d, want %d", name, len(fastOut), len(genOut))
	}
	for gi := range genOut {
		fTup, gTup := fastOut[gi], genOut[gi]
		if len(fTup.Values) != len(gTup.Values) {
			t.Fatalf("%s group[%d]: col count got %d, want %d", name, gi, len(fTup.Values), len(gTup.Values))
		}
		for ci := range gTup.Values {
			ctx := fmt.Sprintf("%s group[%d] key=%#v col=%d", name, gi, gTup.Values[0], ci)
			assertSameValue(t, ctx, fTup.Values[ci], gTup.Values[ci])
		}
	}
}

func TestHashAggregateFast_ParityScenarios(t *testing.T) {
	nullComp := &composite.Record{TypeID: 1, Null: true}
	var nilTuple *TupleValue
	negZero := math.Copysign(0, -1)

	cases := []struct {
		name string
		rows [][]any
	}{
		{
			name: "empty_input",
			rows: nil,
		},
		{
			name: "all_null_keys_and_composite_null_first",
			rows: [][]any{
				{nullComp, int64(10), "a"},
				{nil, nil, "b"},
				{nullComp, int64(20), "c"},
			},
		},
		{
			name: "string_keys_with_nulls_and_all_null_group_vals",
			rows: [][]any{
				{"alpha", int64(5), "x"},
				{nil, int64(100), "y"},
				{"alpha", nil, "z"},
				{"all_null_v", nil, "w"},
				{"beta", 1.5, "q"},
				{"beta", int64(2), "r"},
			},
		},
		{
			name: "int64_integral_float_equivalence_and_nonintegral_migration",
			rows: [][]any{
				{int64(1), int64(10), "a"},
				{int(2), int32(5), "b"},
				{float64(1.0), int64(20), "c"},
				{int32(2), float64(2.5), "d"},
				{float64(1.5), int64(7), "e"}, // triggers fast -> generic migration
				{math.NaN(), int64(9), "f"},   // stays on generic
				{math.NaN(), int64(11), "g"},  // NaN groups with NaN
				{float32(2.0), int64(1), "h"},
			},
		},
		{
			name: "numeric_zero_sign_float_before_int_and_bounds",
			rows: [][]any{
				{negZero, int64(3), "a"},
				{float64(0.0), int64(4), "b"},
				{int64(0), int64(5), "c"},
				{float64(1.0), int64(6), "d"},
				{int64(1), int64(7), "e"},
				{float32(2.0), int64(8), "f"},
				{int32(2), int64(9), "g"},
				{int32(-1), int64(10), "h"},
				{int64(-1), int64(11), "i"},
				{int64(9007199254740993), int64(12), "j"},
				{float64(9007199254740992), int64(13), "k"},
				{-math.Exp2(63), int64(14), "l"},
				{int64(math.MinInt64), int64(15), "m"},
				{math.Exp2(63), int64(16), "n"}, // triggers migration
				{math.Inf(1), int64(17), "o"},
				{math.Inf(-1), int64(18), "p"},
				{1e20, int64(19), "q"},
			},
		},
		{
			name: "nil_prefix_before_scalar_migration",
			rows: [][]any{
				{nil, int64(5), "a"},
				{true, int64(10), "b"},
				{false, int64(20), "c"},
				{nil, int64(15), "d"},
			},
		},
		{
			name: "string_then_int64_mid_batch_migration",
			rows: [][]any{
				{"k1", int64(10), "a"},
				{"k1", int64(5), "b"},
				{nil, int64(3), "c"},
				{int64(42), int64(99), "d"}, // mid-batch switch string -> int64 triggers migration
				{"k1", int64(2), "e"},
				{int64(42), float64(1.25), "f"},
			},
		},
		{
			name: "minmax_nan_and_mixed_numeric",
			rows: [][]any{
				{"g1", int64(10), "a"},
				{"g1", 3.5, "b"},
				{"g1", math.NaN(), "c"},
				{"g1", int64(2), "d"},
				{"g2", math.NaN(), "e"},
				{"g2", int64(1), "f"},
				{nilTuple, int64(8), "g"}, // (*TupleValue)(nil) migrates & hashes as 'n'
			},
		},
		{
			name: "short_rows_out_of_bounds_col",
			rows: [][]any{
				{"g1"},
				{"g1", int64(4)},
				{},
			},
		},
	}

	for _, tc := range cases {
		for _, batched := range []bool{true, false} {
			subName := fmt.Sprintf("%s/batch=%v", tc.name, batched)
			t.Run(subName, func(t *testing.T) {
				fastOut, genOut := runHashAggPair(t, tc.rows, batched)
				assertAggParity(t, subName, fastOut, genOut)
			})
		}
	}
}

func TestHashAggregateFast_ZeroAssignsAndNonNumericMinMaxParity(t *testing.T) {
	keys := []prql.Assignment{{Name: "k", Value: &prql.ColumnRef{Name: "k", Index: 0}}}

	// 1. len(assigns) == 0 (pure grouping / DISTINCT key set).
	rowsEmptyAssigns := [][]any{{"b"}, {"a"}, {"b"}, {nil}, {"a"}}
	fEmpty, err := NewHashAggregateOperator(&sliceTestOp{rows: rowsEmptyAssigns, batchesPage: true}, keys, nil, nil)
	if err != nil {
		t.Fatalf("NewHashAggregateOperator zero assigns: %v", err)
	}
	gEmpty, err := NewHashAggregateOperator(&sliceTestOp{rows: rowsEmptyAssigns}, keys, nil, nil)
	if err != nil {
		t.Fatalf("NewHashAggregateOperator zero assigns gen: %v", err)
	}
	gEmpty.fastSpecs = nil
	assertAggParity(t, "zero_assigns", drainPlan(t, fEmpty), drainPlan(t, gEmpty))

	// 2. Non-int64/float64/string values hitting compareFastVal fallback in min/max.
	minMaxAssigns := []prql.Assignment{
		{
			Name: "lo",
			Value: &prql.Call{
				Func: "std.min",
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			},
		},
		{
			Name: "hi",
			Value: &prql.Call{
				Func: "std.max",
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			},
		},
	}

	fallbackSuites := []struct {
		name string
		rows [][]any
	}{
		{"string", [][]any{{"g1", "zeta"}, {"g1", "alpha"}, {"g1", nil}, {"g2", "mid"}}},
		{"bytes", [][]any{{"g1", []byte{2, 1}}, {"g1", []byte{1, 9}}, {"g1", []byte{2, 2}}}},
		{"bool", [][]any{{"g1", true}, {"g1", false}, {"g2", false}}},
		{"enum", [][]any{
			{"g1", encoding.EnumValue{TypeID: 5, Value: 2}},
			{"g1", encoding.EnumValue{TypeID: 5, Value: 0}},
			{"g1", encoding.EnumValue{TypeID: 5, Value: 1}},
		}},
		{"timestamp", [][]any{
			{"g1", encoding.TimestampTZ{Nanos: 200}},
			{"g1", encoding.TimestampTZ{Nanos: 50}},
			{"g1", encoding.TimestampTZ{Nanos: 100}},
		}},
		{"date", [][]any{
			{"g1", encoding.Date{Days: 20}},
			{"g1", encoding.Date{Days: 5}},
		}},
		{"timeofday", [][]any{
			{"g1", encoding.TimeOfDay{Nanos: 5000}},
			{"g1", encoding.TimeOfDay{Nanos: 1000}},
		}},
		{"int32_and_float32", [][]any{
			{"g1", int32(7)},
			{"g1", float32(2.5)},
			{"g1", float32(9.25)},
			{"g1", float32(math.NaN())},
		}},
	}
	for _, fs := range fallbackSuites {
		t.Run(fs.name, func(t *testing.T) {
			fOp, ferr := NewHashAggregateOperator(
				&sliceTestOp{rows: fs.rows, batchesPage: true, batchSize: 2},
				keys, minMaxAssigns, nil,
			)
			if ferr != nil {
				t.Fatalf("fast: %v", ferr)
			}
			gOp, gerr := NewHashAggregateOperator(&sliceTestOp{rows: fs.rows}, keys, minMaxAssigns, nil)
			if gerr != nil {
				t.Fatalf("gen: %v", gerr)
			}
			gOp.fastSpecs = nil
			assertAggParity(t, fs.name, drainPlan(t, fOp), drainPlan(t, gOp))
		})
	}
}

func TestHashAggregateFast_GenericOnBatchedChild(t *testing.T) {
	// Ungrouped (len(keys)==0) and multi-key (len(keys)==2) over BatchesPage() == true.
	rows := [][]any{
		{"a", int64(1), int64(10)},
		{"a", int64(1), int64(20)},
		{"b", int64(2), int64(5)},
	}
	assigns := []prql.Assignment{
		{Name: "n", Value: &prql.Call{Func: "std.count"}},
		{Name: "s", Value: &prql.Call{Func: "std.sum", Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 2}}}}},
	}

	ungroupedFast, err := NewHashAggregateOperator(
		&sliceTestOp{rows: rows, batchesPage: true, batchSize: 2}, nil, assigns, nil,
	)
	if err != nil {
		t.Fatalf("ungrouped: %v", err)
	}
	ungroupedRows := drainPlan(t, ungroupedFast)
	if len(ungroupedRows) != 1 || ungroupedRows[0].Values[0] != int64(3) || ungroupedRows[0].Values[1] != int64(35) {
		t.Fatalf("ungrouped batched rows = %#v", ungroupedRows)
	}

	multiKeys := []prql.Assignment{
		{Name: "k0", Value: &prql.ColumnRef{Index: 0}},
		{Name: "k1", Value: &prql.ColumnRef{Index: 1}},
	}
	multiFast, err := NewHashAggregateOperator(
		&sliceTestOp{rows: rows, batchesPage: true, batchSize: 2}, multiKeys, assigns, nil,
	)
	if err != nil {
		t.Fatalf("multikey fast: %v", err)
	}
	multiGen, err := NewHashAggregateOperator(&sliceTestOp{rows: rows}, multiKeys, assigns, nil)
	if err != nil {
		t.Fatalf("multikey gen: %v", err)
	}
	assertAggParity(t, "multikey_batched", drainPlan(t, multiFast), drainPlan(t, multiGen))
}

func TestHashAggregateFast_TypeErrorsMatchGeneric(t *testing.T) {
	keys := []prql.Assignment{{Name: "k", Value: &prql.ColumnRef{Name: "k", Index: 0}}}
	badRows := [][]any{{"a", "not-a-number"}}

	for _, fn := range []struct {
		funcName string
		wantMsg  string
	}{
		{"std.sum", "sum: cannot add string"},
		{"std.average", "average: cannot average string"},
	} {
		assigns := []prql.Assignment{
			{Name: "res", Value: &prql.Call{
				Func: fn.funcName,
				Args: []prql.CallArg{{Value: &prql.ColumnRef{Name: "v", Index: 1}}},
			}},
		}
		op, err := NewHashAggregateOperator(&sliceTestOp{rows: badRows, batchesPage: true}, keys, assigns, nil)
		if err != nil {
			t.Fatalf("NewHashAggregateOperator: %v", err)
		}
		err = op.Init(context.Background())
		_ = op.Close()
		if err == nil || err.Error() != fn.wantMsg {
			t.Fatalf("%s error = %v, want %q", fn.funcName, err, fn.wantMsg)
		}
	}
}

func TestHashAggregateFast_IneligiblePlansStayGeneric(t *testing.T) {
	col0 := &prql.ColumnRef{Name: "k0", Index: 0}
	col1 := &prql.ColumnRef{Name: "k1", Index: 1}
	pathCol := &prql.ColumnRef{Name: "k", Index: 0, Path: []int{1}}
	var typedNilCol *prql.ColumnRef

	cases := []struct {
		name    string
		keys    []prql.Assignment
		assigns []prql.Assignment
	}{
		{
			name: "multi_key",
			keys: []prql.Assignment{{Name: "k0", Value: col0}, {Name: "k1", Value: col1}},
			assigns: []prql.Assignment{
				{Name: "n", Value: &prql.Call{Func: "std.count"}},
			},
		},
		{
			name: "composite_path_key",
			keys: []prql.Assignment{{Name: "k", Value: pathCol}},
			assigns: []prql.Assignment{
				{Name: "n", Value: &prql.Call{Func: "std.count"}},
			},
		},
		{
			name: "typed_nil_key_colref",
			keys: []prql.Assignment{{Name: "k", Value: typedNilCol}},
			assigns: []prql.Assignment{
				{Name: "n", Value: &prql.Call{Func: "std.count"}},
			},
		},
		{
			name: "typed_nil_arg_colref",
			keys: []prql.Assignment{{Name: "k0", Value: col0}},
			assigns: []prql.Assignment{
				{Name: "s", Value: &prql.Call{Func: "std.sum", Args: []prql.CallArg{{Value: typedNilCol}}}},
			},
		},
		{
			name: "count_distinct",
			keys: []prql.Assignment{{Name: "k0", Value: col0}},
			assigns: []prql.Assignment{
				{Name: "d", Value: &prql.Call{Func: "std.count_distinct", Args: []prql.CallArg{{Value: col1}}}},
			},
		},
		{
			name: "stddev",
			keys: []prql.Assignment{{Name: "k0", Value: col0}},
			assigns: []prql.Assignment{
				{Name: "sd", Value: &prql.Call{Func: "std.stddev", Args: []prql.CallArg{{Value: col1}}}},
			},
		},
		{
			name: "computed_arg",
			keys: []prql.Assignment{{Name: "k0", Value: col0}},
			assigns: []prql.Assignment{
				{Name: "s", Value: &prql.Call{
					Func: "std.sum",
					Args: []prql.CallArg{{Value: &prql.Binary{Left: col1, Right: &prql.Literal{Value: int64(1)}}}},
				}},
			},
		},
		{
			name: "composite_path_arg",
			keys: []prql.Assignment{{Name: "k0", Value: col0}},
			assigns: []prql.Assignment{
				{Name: "s", Value: &prql.Call{Func: "std.sum", Args: []prql.CallArg{{Value: pathCol}}}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op, err := NewHashAggregateOperator(&sliceTestOp{}, tc.keys, tc.assigns, nil)
			if err != nil {
				t.Fatalf("NewHashAggregateOperator: %v", err)
			}
			if op.fastSpecs != nil {
				t.Fatalf("%s unexpectedly enabled fastSpecs", tc.name)
			}
		})
	}

	// Non-string/non-int64 scalar keys (bool, EnumValue, TimestampTZ) must also migrate cleanly.
	nowTS := encoding.TimestampTZ{Nanos: time.Unix(1_700_000_000, 0).UnixNano()}
	scalarRows := [][]any{
		{true, int64(10), "a"},
		{false, int64(20), "b"},
		{true, int64(5), "c"},
	}
	fastOut, genOut := runHashAggPair(t, scalarRows, true)
	assertAggParity(t, "bool_keys", fastOut, genOut)

	enumRows := [][]any{
		{encoding.EnumValue{TypeID: 7, Value: 1}, int64(4), "a"},
		{encoding.EnumValue{TypeID: 7, Value: 1}, int64(6), "b"},
		{nowTS, int64(3), "c"},
		{nowTS, int64(7), "d"},
	}
	fastOut2, genOut2 := runHashAggPair(t, enumRows, true)
	assertAggParity(t, "enum_and_timestamp_keys", fastOut2, genOut2)
}

func TestHashAggregateFast_TableBatchFilterPerRowAndWorkspaceOverlay(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id", "cat", "val"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "cat", TypeID: encoding.TypeVarchar},
			{Name: "val", TypeID: encoding.TypeInt},
		},
		[][]any{
			{int64(1), "rock", int64(10)},
			{int64(2), "jazz", int64(20)},
			{int64(3), "rock", int64(30)},
			{int64(4), nil, int64(40)},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}
	ctx := context.Background()

	// 1. Direct batch scan over physical Table vs forced-generic twin.
	batchQuery := `from items | group {cat} (aggregate { n = count, s = sum val, avg_v = average val, lo = min val, hi = max val })`
	planBatch := mustPlan(t, batchQuery, provider, nil, nil)
	haBatch := planBatch.(*HashAggregateOperator)
	if err := haBatch.Child.Init(ctx); err != nil {
		t.Fatalf("batch child Init: %v", err)
	}
	if !BatchesPage(haBatch.Child) || haBatch.fastSpecs == nil {
		_ = haBatch.Close()
		t.Fatal("expected batch child and fastSpecs for unindexed TableScanOperator")
	}
	_ = haBatch.Child.Close()
	genBatch := mustPlan(t, batchQuery, provider, nil, nil).(*HashAggregateOperator)
	genBatch.fastSpecs = nil
	assertAggParity(t, "physical_table_batch", drainPlan(t, planBatch), drainPlan(t, genBatch))

	// 2. Per-row child (FilterOperator) vs forced-generic twin.
	filtQuery := `from items | filter id >= 2 | group {cat} (aggregate { n = count, s = sum val, avg_v = average val })`
	planFiltered := mustPlan(t, filtQuery, provider, nil, nil)
	haFilt := planFiltered.(*HashAggregateOperator)
	if BatchesPage(haFilt.Child) || haFilt.fastSpecs == nil {
		t.Fatal("expected per-row FilterOperator child with fastSpecs enabled")
	}
	genFiltered := mustPlan(t, filtQuery, provider, nil, nil).(*HashAggregateOperator)
	genFiltered.fastSpecs = nil
	assertAggParity(t, "filter_per_row", drainPlan(t, planFiltered), drainPlan(t, genFiltered))

	// 3. Uncommitted Workspace overlay view (BatchesPage() == false) vs forced-generic twin.
	ws := table.NewWorkspace(nil)
	stagedProv := table.StagedProvider(provider, ws)
	view, err := stagedProv.GetTable("items")
	if err != nil {
		t.Fatalf("staged GetTable: %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(5), "pop", int64(50)}}, nil); err != nil {
		t.Fatalf("InsertRows overlay: %v", err)
	}
	overlayQuery := `from items | group {cat} (aggregate { n = count, s = sum val, avg_v = average val })`
	p := mustResolve(t, overlayQuery, provider, nil)
	planOverlay, err := BuildPlan(p, stagedProv, nil)
	if err != nil {
		t.Fatalf("BuildPlan overlay: %v", err)
	}
	haOv := planOverlay.(*HashAggregateOperator)
	if err := haOv.Child.Init(ctx); err != nil {
		t.Fatalf("overlay child Init: %v", err)
	}
	if BatchesPage(haOv.Child) {
		_ = haOv.Close()
		t.Fatal("expected BatchesPage() == false on Workspace overlay scan")
	}
	_ = haOv.Child.Close()

	genOvPlan, err := BuildPlan(p, stagedProv, nil)
	if err != nil {
		t.Fatalf("BuildPlan overlay gen: %v", err)
	}
	genOv := genOvPlan.(*HashAggregateOperator)
	genOv.fastSpecs = nil
	assertAggParity(t, "workspace_overlay", drainPlan(t, haOv), drainPlan(t, genOv))
}

func TestHashAggregateFast_MultiPagePhysicalTableParity(t *testing.T) {
	const nRows = 600
	blobPad := make([]byte, 120)
	rows := make([][]any, nRows)
	for i := range nRows {
		blob := make([]byte, len(blobPad))
		copy(blob, blobPad)
		blob[0] = byte(i % 251)
		var val any = float64(i)*1.25 - 100.0
		if i%19 == 0 {
			val = nil
		}
		var cat any = fmt.Sprintf("category_segment_%02d", i%17)
		if i%31 == 0 {
			cat = nil
		}
		rows[i] = []any{int64(i + 1), cat, int64(i % 23), val, blob}
	}
	tbl := newSeededTable(t,
		[]string{"id", "cat", "tag_id", "val", "payload"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "cat", TypeID: encoding.TypeVarchar},
			{Name: "tag_id", TypeID: encoding.TypeInt},
			{Name: "val", TypeID: encoding.TypeDouble},
			{Name: "payload", TypeID: encoding.TypeBlob},
		},
		rows,
	)
	if len(tbl.HeapPageIDs()) < 5 {
		t.Fatalf("expected multi-page heap table, got %d pages", len(tbl.HeapPageIDs()))
	}
	provider := &MockTableProvider{tables: map[string]*table.Table{"big": tbl}}

	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			name:  "string_key_multi_page",
			query: `from big | group {cat} (aggregate { n = count, c_p = count payload, tot = sum val, avg_v = average val, lo_v = min val, hi_v = max val, lo_p = min payload, hi_p = max payload })`,
		},
		{
			name:  "int64_key_multi_page",
			query: `from big | group {tag_id} (aggregate { n = count, c_p = count payload, tot = sum val, avg_v = average val, lo_v = min val, hi_v = max val, lo_p = min payload, hi_p = max payload })`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastPlan := mustPlan(t, tc.query, provider, nil, nil).(*HashAggregateOperator)
			if err := fastPlan.Child.Init(context.Background()); err != nil {
				t.Fatalf("child Init: %v", err)
			}
			if !BatchesPage(fastPlan.Child) || fastPlan.fastSpecs == nil {
				_ = fastPlan.Close()
				t.Fatal("expected BatchesPage and fastSpecs on multi-page table")
			}
			_ = fastPlan.Child.Close()

			genPlan := mustPlan(t, tc.query, provider, nil, nil).(*HashAggregateOperator)
			genPlan.fastSpecs = nil
			assertAggParity(t, tc.name, drainPlan(t, fastPlan), drainPlan(t, genPlan))
		})
	}
}

func TestHashAggregateFast_ReInitReuseCloseAndCancel(t *testing.T) {
	keys, assigns := allSixAggSpecInputs()
	child := &sliceTestOp{
		schema:      []string{"k", "v", "s"},
		batchesPage: true,
		batchSize:   2,
		rows: [][]any{
			{"g1", int64(10), "a"},
			{"g2", int64(20), "b"},
			{nil, int64(5), "c"},
		},
	}
	op, err := NewHashAggregateOperator(child, keys, assigns, nil)
	if err != nil {
		t.Fatalf("NewHashAggregateOperator: %v", err)
	}

	// Run 1: string mode + NULL key.
	out1 := drainPlanNoClose(t, op)
	if len(out1) != 3 {
		_ = op.Close()
		t.Fatalf("run 1 len = %d, want 3", len(out1))
	}

	// Run 2 (without Close): int64 + migration keys; ensure zero stale groups from Run 1.
	child.rows = [][]any{
		{int64(7), int64(100), "x"},
		{float64(7.5), int64(200), "y"},
	}
	out2 := drainPlanNoClose(t, op)
	if len(out2) != 2 {
		_ = op.Close()
		t.Fatalf("run 2 len = %d, want 2", len(out2))
	}
	slices.SortFunc(out2, func(a, b *Tuple) int {
		return CompareValues(a.Values[0], b.Values[0])
	})
	if out2[0].Values[0] != int64(7) || out2[1].Values[0] != float64(7.5) {
		_ = op.Close()
		t.Fatalf("run 2 keys = [%v, %v], want [7, 7.5]", out2[0].Values[0], out2[1].Values[0])
	}

	// Full Close() -> re-Init() lifecycle (matching planCache reuse).
	if err := op.Close(); err != nil {
		t.Fatalf("op.Close between runs: %v", err)
	}
	child.rows = [][]any{{"only", int64(1), "z"}}
	out3 := drainPlan(t, op)
	if len(out3) != 1 || out3[0].Values[0] != "only" || out3[0].Values[1] != int64(1) {
		t.Fatalf("run 3 after Close/Init unexpected: %#v", out3)
	}

	// Per-row child context cancellation mid-scan.
	ctxRow, cancelRow := context.WithCancel(context.Background())
	cancelRowChild := &cancelMidChildOp{
		inner:      &sliceTestOp{rows: [][]any{{"a", int64(1), ""}, {"b", int64(2), ""}, {"c", int64(3), ""}}},
		cancelAt:   2,
		cancelFunc: cancelRow,
	}
	cancelRowOp, err := NewHashAggregateOperator(cancelRowChild, keys, assigns, nil)
	if err != nil {
		t.Fatalf("NewHashAggregateOperator cancel row: %v", err)
	}
	defer func() { _ = cancelRowOp.Close() }()
	if err := cancelRowOp.Init(ctxRow); !errors.Is(err, context.Canceled) {
		t.Fatalf("per-row expected context.Canceled, got %v", err)
	}

	// Batch child context cancellation inside consumeChildBatches.
	ctxBatch, cancelBatch := context.WithCancel(context.Background())
	cancelBatchChild := &cancelMidBatchChildOp{
		inner: &sliceTestOp{
			rows:        [][]any{{"a", int64(1), ""}, {"b", int64(2), ""}, {"c", int64(3), ""}, {"d", int64(4), ""}},
			batchesPage: true,
			batchSize:   2,
		},
		cancelAt:   2,
		cancelFunc: cancelBatch,
	}
	cancelBatchOp, err := NewHashAggregateOperator(cancelBatchChild, keys, assigns, nil)
	if err != nil {
		t.Fatalf("NewHashAggregateOperator cancel batch: %v", err)
	}
	defer func() { _ = cancelBatchOp.Close() }()
	if err := cancelBatchOp.Init(ctxBatch); !errors.Is(err, context.Canceled) {
		t.Fatalf("batched expected context.Canceled, got %v", err)
	}
}

func drainPlanNoClose(t *testing.T, plan Operator) []*Tuple {
	t.Helper()
	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	var out []*Tuple
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		vals := make([]any, len(tup.Values))
		copy(vals, tup.Values)
		out = append(out, &Tuple{RowID: tup.RowID, Values: vals})
	}
}

func BenchmarkHashAggregate_Grouped(b *testing.B) {
	const numRows = 10_000
	ctx := context.Background()

	b.Run("string_keys", func(b *testing.B) {
		rows := make([][]any, numRows)
		cats := make([]string, 50)
		for i := range cats {
			cats[i] = fmt.Sprintf("category_group_%04d", i)
		}
		for i := range numRows {
			rows[i] = []any{int64(i + 1), cats[i%len(cats)], int64((i * 17) % 1000)}
		}
		tbl := newSeededTable(b,
			[]string{"id", "cat", "x"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "cat", TypeID: encoding.TypeVarchar},
				{Name: "x", TypeID: encoding.TypeInt},
			},
			rows,
		)
		provider := &MockTableProvider{tables: map[string]*table.Table{"t": tbl}}
		p := mustResolve(
			b,
			`from t | group {cat} (aggregate { n = count, total = sum x, avg = average x, lo = min x, hi = max x })`,
			provider,
			nil,
		)

		b.ReportAllocs()
		for b.Loop() {
			plan, err := BuildPlan(p, provider, nil)
			if err != nil {
				b.Fatal(err)
			}
			if err := plan.Init(ctx); err != nil {
				b.Fatal(err)
			}
			for {
				_, err := plan.Next(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			_ = plan.Close()
		}
	})

	b.Run("int64_keys", func(b *testing.B) {
		rows := make([][]any, numRows)
		for i := range numRows {
			rows[i] = []any{int64(i + 1), int64(i % 50), int64((i * 17) % 1000)}
		}
		tbl := newSeededTable(b,
			[]string{"id", "cat", "x"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "cat", TypeID: encoding.TypeInt},
				{Name: "x", TypeID: encoding.TypeInt},
			},
			rows,
		)
		provider := &MockTableProvider{tables: map[string]*table.Table{"t": tbl}}
		p := mustResolve(
			b,
			`from t | group {cat} (aggregate { n = count, total = sum x, avg = average x, lo = min x, hi = max x })`,
			provider,
			nil,
		)

		b.ReportAllocs()
		for b.Loop() {
			plan, err := BuildPlan(p, provider, nil)
			if err != nil {
				b.Fatal(err)
			}
			if err := plan.Init(ctx); err != nil {
				b.Fatal(err)
			}
			for {
				_, err := plan.Next(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			_ = plan.Close()
		}
	})
}
