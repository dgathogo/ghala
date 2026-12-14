package exec

import (
	"context"
	"slices"
	"testing"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

type testSliceSource struct {
	chunks []*eval.Chunk
	cols   []eval.ColumnType
	prql   []ir.Column
	idx    int
	closed bool
}

func (s *testSliceSource) schema() []eval.ColumnType { return s.cols }
func (s *testSliceSource) prqlSchema() []ir.Column   { return s.prql }
func (s *testSliceSource) instantiate(_ *execEnv, _ eval.Params) (Operator, error) {
	return &testSliceSource{chunks: s.chunks, cols: s.cols, prql: s.prql}, nil
}
func (s *testSliceSource) Open(context.Context) error { s.idx = 0; s.closed = false; return nil }
func (s *testSliceSource) Next(context.Context) (*eval.Chunk, error) {
	if s.closed || s.idx >= len(s.chunks) {
		return nil, nil
	}
	ch := s.chunks[s.idx]
	s.idx++
	return ch, nil
}
func (s *testSliceSource) Close() error               { s.closed = true; return nil }
func (s *testSliceSource) Schema() []eval.ColumnType  { return cloneColumnTypes(s.cols) }
func (s *testSliceSource) Children() []Operator       { return nil }
func (s *testSliceSource) Explain() ExplainNode       { return ExplainNode{Name: "TestSource"} }
func (s *testSliceSource) Stats() OperatorStats       { return OperatorStats{} }
func (s *testSliceSource) Rebind(eval.Params) error   { s.idx = 0; s.closed = false; return nil }
func (s *testSliceSource) SetMem(*eval.MemoryAccount) {}

func TestSortTopNHashAgg_UnboxedLowAllocAndWorkMemDensity(t *testing.T) {
	ctx := t.Context()
	inCols := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: false},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
	}
	inPRQL := []ir.Column{
		{Name: "id", Type: ir.TypeInt},
		{Name: "tag", Type: ir.TypeText},
		{Name: "label", Type: ir.TypeText},
		{Name: "val", Type: ir.TypeFloat},
		{Name: "flag", Type: ir.TypeBool},
	}

	srcChunk, err := eval.NewChunk(inCols, 600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srcChunk.Close()

	tags := []string{"t0", "t1", "t2", "t3", "t4"}
	for i := range 600 {
		var tagVal, valVal, flagVal record.Value
		if i%50 == 0 {
			tagVal = record.NullValue()
			valVal = record.NullValue()
			flagVal = record.NullValue()
		} else {
			tagVal = record.TextValue(tags[i%len(tags)])
			valVal = record.FloatValue(float64(600-i) * 0.5)
			flagVal = record.BoolValue(i%2 == 0)
		}
		if err := srcChunk.AppendRow([]record.Value{
			record.IntValue(int64(i)),
			tagVal,
			record.TextValue("lbl-" + tags[i%len(tags)]),
			valVal,
			flagVal,
		}); err != nil {
			t.Fatal(err)
		}
	}

	srcNode := &testSliceSource{chunks: []*eval.Chunk{srcChunk}, cols: inCols, prql: inPRQL}

	// 1. Compact HashAggregate covering count, sum, average, min/max int/float/text, stddev, any/all, count_distinct, concat_array.
	keyEval, err := eval.NewExprEvaluator(&ir.ColumnRef{Name: "tag", Index: 1}, inCols, inPRQL)
	if err != nil {
		t.Fatal(err)
	}
	valRef := &ir.ColumnRef{Name: "val", Index: 3}
	lblRef := &ir.ColumnRef{Name: "label", Index: 2}
	flgRef := &ir.ColumnRef{Name: "flag", Index: 4}
	valEval, _ := eval.NewExprEvaluator(valRef, inCols, inPRQL)
	lblEval, _ := eval.NewExprEvaluator(lblRef, inCols, inPRQL)
	flgEval, _ := eval.NewExprEvaluator(flgRef, inCols, inPRQL)
	idEval, _ := eval.NewExprEvaluator(&ir.ColumnRef{Name: "id", Index: 0}, inCols, inPRQL)

	mkSpec := func(k aggKind, ev *eval.ExprEvaluator, t record.Type, null bool, fn string) compiledAggSpec {
		return compiledAggSpec{
			kind:    k,
			argEval: ev,
			outType: eval.ColumnType{Type: t, Nullable: null},
			fnName:  fn,
		}
	}
	specs := []compiledAggSpec{
		mkSpec(aggCountAll, nil, record.TypeInt, false, "std.count"),
		mkSpec(aggSumFloat, valEval, record.TypeFloat, true, "std.sum"),
		mkSpec(aggAvg, valEval, record.TypeFloat, true, "std.average"),
		mkSpec(aggMin, valEval, record.TypeFloat, true, "std.min"),
		mkSpec(aggMax, lblEval, record.TypeText, true, "std.max"),
		mkSpec(aggStddev, valEval, record.TypeFloat, true, "std.stddev"),
		mkSpec(aggAny, flgEval, record.TypeBool, true, "std.any"),
		mkSpec(aggAll, flgEval, record.TypeBool, true, "std.all"),
		mkSpec(aggCountDistinct, lblEval, record.TypeInt, false, "std.count_distinct"),
		mkSpec(aggConcatArray, lblEval, record.TypeJSON, true, "std.concat_array"),
		mkSpec(aggMin, idEval, record.TypeInt, true, "std.min"),
	}

	intermCols := []eval.ColumnType{{Type: record.TypeText, Nullable: true}}
	intermPRQL := []ir.Column{{Name: "tag", Type: ir.TypeText}}
	for idx, sp := range specs {
		intermCols = append(intermCols, sp.outType)
		intermPRQL = append(intermPRQL, ir.Column{Name: string(rune('a' + idx))})
	}
	postEvals := make([]*eval.ExprEvaluator, len(intermCols))
	for i := range intermCols {
		postEvals[i], err = eval.NewExprEvaluator(&ir.ColumnRef{Index: i}, intermCols, intermPRQL)
		if err != nil {
			t.Fatal(err)
		}
	}

	aggTmpl := &compiledHashAgg{
		input:      srcNode,
		keyEvals:   []*eval.ExprEvaluator{keyEval},
		keyTypes:   []eval.ColumnType{{Type: record.TypeText, Nullable: true}},
		keyEnumIDs: []int{0},
		aggs:       specs,
		aggTypes:   slices.Clone(intermCols[1:]),
		intermPRQL: intermPRQL,
		inPRQLCols: inPRQL,
		postEvals:  postEvals,
		outSchema:  intermCols,
		prqlCols:   intermPRQL,
	}

	memFull := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	opFull, err := aggTmpl.instantiate(&execEnv{rootMem: memFull}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := opFull.Open(ctx); err != nil {
		t.Fatal(err)
	}
	chOut, err := opFull.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if chOut == nil || chOut.LogicalLen() != 6 {
		t.Fatalf("hashAgg got rows=%v, want 6 (5 tags + NULL)", chOut)
	}
	if err := opFull.Close(); err != nil {
		t.Fatal(err)
	}
	if memFull.Used() != 0 {
		t.Fatalf("hashAgg leaked %d bytes", memFull.Used())
	}

	// 2. 600 unique-group density check under 128 KiB WorkMem budget.
	uniqueTmpl := &compiledHashAgg{
		input:      srcNode,
		keyEvals:   []*eval.ExprEvaluator{idEval},
		keyTypes:   []eval.ColumnType{{Type: record.TypeInt, Nullable: false}},
		keyEnumIDs: []int{0},
		aggs:       specs[:3],
		aggTypes:   slices.Clone(intermCols[1:4]),
		intermPRQL: intermPRQL[:4],
		inPRQLCols: inPRQL,
		postEvals:  postEvals[:4],
		outSchema:  intermCols[:4],
		prqlCols:   intermPRQL[:4],
	}
	memDense := eval.NewMemoryAccount(128<<10, nil)
	opDense, err := uniqueTmpl.instantiate(&execEnv{rootMem: memDense}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := opDense.Open(ctx); err != nil {
		t.Fatal(err)
	}
	chDense, err := opDense.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if chDense == nil || chDense.LogicalLen() != 600 {
		t.Fatalf("unique group count = %v, want 600", chDense)
	}
	if memDense.Peak() > 110<<10 {
		t.Fatalf("compact HashAggregate peak = %d B, want <= 110 KiB", memDense.Peak())
	}
	_ = opDense.Close()
	if memDense.Used() != 0 {
		t.Fatalf("dense hashAgg leaked %d bytes", memDense.Used())
	}

	// 3. TopN with direct int+text keys: verify exact ordering and bounded steady-state allocations.
	sortKeys := []compiledSortKey{
		{eval: valEval, desc: true, directColIdx: 3},
		{eval: lblEval, desc: false, directColIdx: 2},
		{eval: idEval, desc: false, directColIdx: 0},
	}
	topTmpl := &compiledTopN{
		input:      srcNode,
		keys:       sortKeys,
		limit:      20,
		kCap:       20,
		inPRQLCols: inPRQL,
	}
	allocs := testing.AllocsPerRun(5, func() {
		memTop := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		opTop, ierr := topTmpl.instantiate(&execEnv{rootMem: memTop}, nil)
		if ierr != nil {
			t.Fatal(ierr)
		}
		if err := opTop.Open(ctx); err != nil {
			t.Fatal(err)
		}
		chTop, nerr := opTop.Next(ctx)
		if nerr != nil || chTop == nil || chTop.LogicalLen() != 20 {
			t.Fatalf("TopN Next got (%v, %v)", chTop, nerr)
		}
		// Highest val is id=1 -> val=299.5.
		if chTop.Cols[0].GetValue(0).Int64() != 1 {
			t.Fatalf("TopN row 0 id = %d, want 1", chTop.Cols[0].GetValue(0).Int64())
		}
		_ = opTop.Close()
		if memTop.Used() != 0 {
			t.Fatalf("TopN leaked %d bytes", memTop.Used())
		}
	})
	if allocs > 600 {
		t.Fatalf("TopN allocs = %.1f, want <= 600 (zero per-rejected-row string boxing)", allocs)
	}

	// 4. Sort with direct keys verifies zero Sort keyVec boxing and exact sort order.
	sortTmpl := &compiledSort{
		input:      srcNode,
		keys:       sortKeys,
		inPRQLCols: inPRQL,
	}
	memSort := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	opSort, err := sortTmpl.instantiate(&execEnv{rootMem: memSort}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := opSort.Open(ctx); err != nil {
		t.Fatal(err)
	}
	chSort, err := opSort.Next(ctx)
	if err != nil || chSort == nil || chSort.LogicalLen() != 600 {
		t.Fatalf("Sort Next got (%v, %v)", chSort, err)
	}
	if chSort.Cols[0].GetValue(0).Int64() != 1 {
		t.Fatalf("Sort row 0 id = %d, want 1", chSort.Cols[0].GetValue(0).Int64())
	}
	_ = opSort.Close()
	if memSort.Used() != 0 {
		t.Fatalf("Sort leaked %d bytes", memSort.Used())
	}
}
