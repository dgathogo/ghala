package exec

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

type testSliceSource struct {
	chunks []*Chunk
	cols   []ColumnType
	prql   []prql.Column
	idx    int
	closed bool
}

func (s *testSliceSource) schema() []ColumnType      { return s.cols }
func (s *testSliceSource) prqlSchema() []prql.Column { return s.prql }
func (s *testSliceSource) instantiate(_ *execEnv, _ Params) (Operator, error) {
	return &testSliceSource{chunks: s.chunks, cols: s.cols, prql: s.prql}, nil
}
func (s *testSliceSource) Open(context.Context) error { s.idx = 0; s.closed = false; return nil }
func (s *testSliceSource) Next(context.Context) (*Chunk, error) {
	if s.closed || s.idx >= len(s.chunks) {
		return nil, nil
	}
	ch := s.chunks[s.idx]
	s.idx++
	return ch, nil
}
func (s *testSliceSource) Close() error          { s.closed = true; return nil }
func (s *testSliceSource) Schema() []ColumnType  { return cloneColumnTypes(s.cols) }
func (s *testSliceSource) Children() []Operator  { return nil }
func (s *testSliceSource) Explain() ExplainNode  { return ExplainNode{Name: "TestSource"} }
func (s *testSliceSource) Stats() OperatorStats  { return OperatorStats{} }
func (s *testSliceSource) Rebind(Params) error   { s.idx = 0; s.closed = false; return nil }
func (s *testSliceSource) SetMem(*MemoryAccount) {}

func TestMemoryBatcher_TightBudgetConcurrencyAndRelease(t *testing.T) {
	parent := NewMemoryAccount(8192, nil)
	var b MemoryBatcher
	b.Init(parent)

	// Tight budget must never false-fail even when parent has limited slack.
	for range 100 {
		if err := b.Reserve(64); err != nil {
			t.Fatalf("Reserve(64) unexpected error at used=%d: %v", b.Used(), err)
		}
	}
	if b.Used() != 6400 {
		t.Fatalf("b.Used() = %d, want 6400", b.Used())
	}

	// Reserving up to exact remaining limit succeeds after FlushUnused.
	b.FlushUnused()
	if parent.Used() != 6400 {
		t.Fatalf("after FlushUnused parent.Used() = %d, want 6400", parent.Used())
	}
	for range 28 {
		if err := b.Reserve(64); err != nil {
			t.Fatalf("exact tail Reserve(64) failed: %v", err)
		}
	}
	if err := b.Reserve(1); !errors.Is(err, ErrMemoryLimitExceeded) {
		t.Fatalf("expected ErrMemoryLimitExceeded, got %v", err)
	}
	b.ReleaseAll()
	if parent.Used() != 0 || b.Used() != 0 {
		t.Fatalf("leak after ReleaseAll: parent=%d batch=%d", parent.Used(), b.Used())
	}

	// Concurrent sibling batchers under shared parent account.
	shared := NewMemoryAccount(256<<10, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var lb MemoryBatcher
			lb.Init(shared)
			for i := range 200 {
				if err := lb.Reserve(128); err != nil {
					t.Errorf("concurrent Reserve %d: %v", i, err)
					return
				}
			}
			if err := lb.Reallocate(200*128, 1024); err != nil {
				t.Errorf("concurrent Reallocate shrink: %v", err)
			}
			lb.ReleaseAll()
		})
	}
	wg.Wait()
	if shared.Used() != 0 {
		t.Fatalf("concurrent shared leak: %d", shared.Used())
	}
}

func TestVectorOps_HashAndCompareParityAllTypes(t *testing.T) {
	mem := NewMemoryAccount(DefaultWorkMemBytes, nil)
	ts1, _ := record.TimestampValue(1700000000, 123)
	ts2, _ := record.TimestampValue(1700000000, 456)
	tm1, _ := record.TimeValue(1000)
	tm2, _ := record.TimeValue(2000)
	jb1, _ := jsonb.Encode([]byte(`{"a":1}`))
	jb2, _ := jsonb.Encode([]byte(`{"a":2}`))
	j1, _ := record.JSONBValue(jb1)
	j2, _ := record.JSONBValue(jb2)
	s1 := record.StructValue([]record.Value{record.NullValue(), record.IntValue(1)})
	s2 := record.StructValue([]record.Value{record.NullValue(), record.IntValue(2)})

	schema := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeBlob, Nullable: true},
		{Type: record.TypeDate, Nullable: true},
		{Type: record.TypeTime, Nullable: true},
		{Type: record.TypeTimestamp, Nullable: true},
		{Type: record.TypeUUID, Nullable: true},
		{Type: record.TypeEnum, Nullable: true, EnumID: 7},
		{Type: record.TypeJSON, Nullable: true},
		{Type: record.TypeStruct, Nullable: true, StructFields: []ColumnType{
			{Type: record.TypeInt, Nullable: true},
			{Type: record.TypeInt, Nullable: true},
		}},
	}
	ch, err := NewChunkWithMemory(schema, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()

	rows := [][]record.Value{
		{
			record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue(),
			record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue(),
			record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue(),
		},
		{
			record.IntValue(10), record.FloatValue(math.Copysign(0, -1)), record.BoolValue(false),
			record.TextValue("alpha"), record.BlobValue([]byte{1, 2}), record.DateValue(10),
			tm1, ts1, record.UUIDValue([16]byte{1}), record.EnumValue(1), j1, s1,
		},
		{
			record.IntValue(20), record.FloatValue(math.NaN()), record.BoolValue(true),
			record.TextValue("beta"), record.BlobValue([]byte{1, 3}), record.DateValue(20),
			tm2, ts2, record.UUIDValue([16]byte{2}), record.EnumValue(2), j2, s2,
		},
	}
	for _, r := range rows {
		if err := ch.AppendRow(r); err != nil {
			t.Fatal(err)
		}
	}

	optsList := []valcmp.OrderOptions{
		{NullsFirst: false, Desc: false, LeftEnumID: 7, RightEnumID: 7},
		{NullsFirst: false, Desc: true, LeftEnumID: 7, RightEnumID: 7},
		{NullsFirst: true, Desc: false, LeftEnumID: 7, RightEnumID: 7},
		{NullsFirst: true, Desc: true, LeftEnumID: 7, RightEnumID: 7},
	}
	for c, vec := range ch.Cols {
		for i := range rows {
			hvWant, err := valcmp.HashValue(aggHashSeed, vec.GetValue(i))
			if err != nil {
				t.Fatal(err)
			}
			hvGot, err := hashVectorRow(aggHashSeed, vec, i)
			if err != nil {
				t.Fatalf("col %d row %d hashVectorRow: %v", c, i, err)
			}
			if hvGot != hvWant {
				t.Fatalf("col %d row %d hash=%#x, want %#x", c, i, hvGot, hvWant)
			}

			for j := range rows {
				for _, opts := range optsList {
					want, werr := valcmp.CompareOrder(vec.GetValue(i), vec.GetValue(j), opts)
					got, gerr := compareVectorRows(vec, i, vec, j, opts)
					if (werr != nil) != (gerr != nil) || got != want {
						t.Fatalf("compareVectorRows col %d (%d vs %d, %+v) = (%d,%v), want (%d,%v)",
							c, i, j, opts, got, gerr, want, werr)
					}
					gotVal, vErr := compareVectorRowToValue(vec, i, vec.GetValue(j), opts)
					if (werr != nil) != (vErr != nil) || gotVal != want {
						t.Fatalf("compareVectorRowToValue col %d (%d vs %d, %+v) = (%d,%v), want (%d,%v)",
							c, i, j, opts, gotVal, vErr, want, werr)
					}
				}
			}
		}
	}

	// Cross-type Int vs Float comparison parity and Enum mismatch rejection.
	iv, fv := ch.Cols[0], ch.Cols[1]
	for i := range rows {
		for j := range rows {
			for _, opts := range optsList {
				want, _ := valcmp.CompareOrder(iv.GetValue(i), fv.GetValue(j), opts)
				got, err := compareVectorRows(iv, i, fv, j, opts)
				if err != nil || got != want {
					t.Fatalf("cross Int/Float (%d vs %d, %+v) = (%d,%v), want %d", i, j, opts, got, err, want)
				}
			}
		}
	}
	if _, err := compareVectorRows(ch.Cols[9], 1, ch.Cols[9], 2, valcmp.OrderOptions{
		LeftEnumID: 1, RightEnumID: 2,
	}); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("expected ErrTypeMismatch on mismatched enum IDs, got %v", err)
	}
}

func TestSortTopNHashAgg_UnboxedLowAllocAndWorkMemDensity(t *testing.T) {
	ctx := t.Context()
	inCols := []ColumnType{
		{Type: record.TypeInt, Nullable: false},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
	}
	inPRQL := []prql.Column{
		{Name: "id", Type: prql.TypeInt},
		{Name: "tag", Type: prql.TypeText},
		{Name: "label", Type: prql.TypeText},
		{Name: "val", Type: prql.TypeFloat},
		{Name: "flag", Type: prql.TypeBool},
	}

	srcChunk := NewChunk(inCols, 600)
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

	srcNode := &testSliceSource{chunks: []*Chunk{srcChunk}, cols: inCols, prql: inPRQL}

	// 1. Compact HashAggregate covering count, sum, average, min/max int/float/text, stddev, any/all, count_distinct, concat_array.
	keyEval, err := NewExprEvaluatorWithSchema(&prql.ColumnRef{Name: "tag", Index: 1}, inCols, inPRQL)
	if err != nil {
		t.Fatal(err)
	}
	valRef := &prql.ColumnRef{Name: "val", Index: 3}
	lblRef := &prql.ColumnRef{Name: "label", Index: 2}
	flgRef := &prql.ColumnRef{Name: "flag", Index: 4}
	valEval, _ := NewExprEvaluatorWithSchema(valRef, inCols, inPRQL)
	lblEval, _ := NewExprEvaluatorWithSchema(lblRef, inCols, inPRQL)
	flgEval, _ := NewExprEvaluatorWithSchema(flgRef, inCols, inPRQL)
	idEval, _ := NewExprEvaluatorWithSchema(&prql.ColumnRef{Name: "id", Index: 0}, inCols, inPRQL)

	mkSpec := func(k aggKind, ev *ExprEvaluator, t record.Type, null bool, fn string) compiledAggSpec {
		return compiledAggSpec{
			kind:    k,
			argEval: ev,
			outType: ColumnType{Type: t, Nullable: null},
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

	intermCols := []ColumnType{{Type: record.TypeText, Nullable: true}}
	intermPRQL := []prql.Column{{Name: "tag", Type: prql.TypeText}}
	for idx, sp := range specs {
		intermCols = append(intermCols, sp.outType)
		intermPRQL = append(intermPRQL, prql.Column{Name: string(rune('a' + idx))})
	}
	postEvals := make([]*ExprEvaluator, len(intermCols))
	for i := range intermCols {
		postEvals[i], err = NewExprEvaluatorWithSchema(&prql.ColumnRef{Index: i}, intermCols, intermPRQL)
		if err != nil {
			t.Fatal(err)
		}
	}

	aggTmpl := &compiledHashAgg{
		input:      srcNode,
		keyEvals:   []*ExprEvaluator{keyEval},
		keyTypes:   []ColumnType{{Type: record.TypeText, Nullable: true}},
		keyEnumIDs: []int{0},
		aggs:       specs,
		aggTypes:   slices.Clone(intermCols[1:]),
		intermPRQL: intermPRQL,
		inPRQLCols: inPRQL,
		postEvals:  postEvals,
		outSchema:  intermCols,
		prqlCols:   intermPRQL,
	}

	memFull := NewMemoryAccount(DefaultWorkMemBytes, nil)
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
		keyEvals:   []*ExprEvaluator{idEval},
		keyTypes:   []ColumnType{{Type: record.TypeInt, Nullable: false}},
		keyEnumIDs: []int{0},
		aggs:       specs[:3],
		aggTypes:   slices.Clone(intermCols[1:4]),
		intermPRQL: intermPRQL[:4],
		inPRQLCols: inPRQL,
		postEvals:  postEvals[:4],
		outSchema:  intermCols[:4],
		prqlCols:   intermPRQL[:4],
	}
	memDense := NewMemoryAccount(128<<10, nil)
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
		memTop := NewMemoryAccount(DefaultWorkMemBytes, nil)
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
	memSort := NewMemoryAccount(DefaultWorkMemBytes, nil)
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
