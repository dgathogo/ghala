package exec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func buildVectorizedTestChunk(t *testing.T, sel []uint32) ([]ColumnType, []prql.Column, *Chunk) {
	t.Helper()
	types := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeBlob, Nullable: true},
		{Type: record.TypeDate, Nullable: true},
		{Type: record.TypeTime, Nullable: true},
		{Type: record.TypeTimestamp, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeEnum, Nullable: true, EnumID: 7},
	}
	schema := []prql.Column{
		{Name: "id", Type: prql.TypeInt},
		{Name: "score", Type: prql.TypeFloat},
		{Name: "name", Type: prql.TypeText},
		{Name: "raw", Type: prql.TypeBlob},
		{Name: "dt", Type: prql.TypeDate},
		{Name: "tm", Type: prql.TypeTime},
		{Name: "ts", Type: prql.TypeTimestamp},
		{Name: "ok", Type: prql.TypeBool},
		{Name: "role", Type: prql.TypeEnum, EnumID: 7},
	}

	ts0, _ := record.TimestampValue(1700000000, 100)
	ts1, _ := record.TimestampValue(1700000000, 200)
	ts2, _ := record.TimestampValue(1700000001, 50)
	tm0, _ := record.TimeValue(1000)
	tm1, _ := record.TimeValue(2000)

	rows := [][]record.Value{
		{
			record.NullValue(),
			record.FloatValue(math.NaN()),
			record.TextValue("Jazz Station Alpha"),
			record.BlobValue([]byte{0x01, 0x02}),
			record.DateValue(10),
			tm0,
			ts0,
			record.BoolValue(false),
			record.EnumValue(1),
		},
		{
			record.IntValue(100),
			record.FloatValue(math.Copysign(0, -1)),
			record.NullValue(),
			record.NullValue(),
			record.DateValue(20),
			tm1,
			ts1,
			record.BoolValue(true),
			record.EnumValue(42),
		},
		{
			record.IntValue(400),
			record.FloatValue(math.Inf(1)),
			record.TextValue("Rock Beta Jazz"),
			record.BlobValue([]byte{0x02, 0x03}),
			record.NullValue(),
			record.NullValue(),
			ts2,
			record.NullValue(),
			record.NullValue(),
		},
		{
			record.IntValue(8000),
			record.FloatValue(50.5),
			record.TextValue("Blues Gamma"),
			record.BlobValue([]byte{0x01, 0x02}),
			record.DateValue(10),
			tm0,
			ts1,
			record.BoolValue(true),
			record.EnumValue(7),
		},
	}

	ch, err := NewChunk(types, len(rows), nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	for _, r := range rows {
		if err := ch.AppendRow(r); err != nil {
			t.Fatalf("AppendRow: %v", err)
		}
	}
	if sel != nil {
		if err := ch.SetSelection(sel); err != nil {
			t.Fatalf("SetSelection: %v", err)
		}
	}
	return types, schema, ch
}

func assertExprEvalParity(
	t *testing.T,
	expr prql.Expr,
	types []ColumnType,
	schema []prql.Column,
	chunk *Chunk,
	params Params,
) {
	t.Helper()
	ev, err := NewExprEvaluator(expr, types, schema)
	if err != nil {
		t.Fatalf("NewExprEvaluator: %v", err)
	}
	ctx := context.Background()
	ectx := &EvalContext{Params: params, HasNow: true}
	vec, err := ev.EvalBatch(ctx, chunk, nil, ectx)
	if err != nil {
		t.Fatalf("EvalBatch: %v", err)
	}
	defer vec.Close()

	n := chunk.LogicalLen()
	if vec.Len() != n {
		t.Fatalf("batch len = %d, want %d", vec.Len(), n)
	}
	for i := range n {
		phys := chunk.RowIndex(i)
		want, rerr := ev.EvalRow(&EvalContext{
			Row:    chunkRowView{chunk: chunk, physRow: phys},
			Params: params,
			HasNow: true,
		})
		if rerr != nil {
			t.Fatalf("EvalRow(%d): %v", i, rerr)
		}
		got := vec.GetValue(i)
		if !valuesEqualStrict(got, want) {
			t.Fatalf("row %d (phys %d) mismatch: got %#v, want %#v", i, phys, got, want)
		}
	}

	if vec.Type() == record.TypeBool {
		gotSel, ferr := ev.EvalFilter(ctx, chunk, nil, ectx)
		if ferr != nil {
			t.Fatalf("EvalFilter: %v", ferr)
		}
		var wantSel []uint32
		for i := range n {
			v := vec.GetValue(i)
			if !v.IsNull() && v.Bool() {
				wantSel = append(wantSel, uint32(chunk.RowIndex(i)))
			}
		}
		if fmt.Sprint(gotSel) != fmt.Sprint(wantSel) {
			t.Fatalf("EvalFilter sel = %v, want %v", gotSel, wantSel)
		}
	}
}

func TestVectorizedKernels_ParityAndEdgeCases(t *testing.T) {
	// Guarded direct reference ensuring valcmp.CompareFloat64 exists and preserves NaN == NaN > +Inf.
	if valcmp.CompareFloat64(math.NaN(), math.NaN()) != 0 ||
		valcmp.CompareFloat64(math.NaN(), math.Inf(1)) <= 0 ||
		valcmp.CompareFloat64(math.Copysign(0, -1), 0.0) != 0 {
		t.Fatal("CompareFloat64 total-order invariant broken")
	}

	for _, sel := range [][]uint32{nil, {3, 0, 2}} {
		types, schema, ch := buildVectorizedTestChunk(t, sel)

		colInt := &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}
		colFloat := &prql.ColumnRef{Index: 1, Name: "score", Type: prql.TypeFloat}
		colText := &prql.ColumnRef{Index: 2, Name: "name", Type: prql.TypeText}
		colBlob := &prql.ColumnRef{Index: 3, Name: "raw", Type: prql.TypeBlob}
		colDate := &prql.ColumnRef{Index: 4, Name: "dt", Type: prql.TypeDate}
		colTime := &prql.ColumnRef{Index: 5, Name: "tm", Type: prql.TypeTime}
		colTS := &prql.ColumnRef{Index: 6, Name: "ts", Type: prql.TypeTimestamp}
		colBool := &prql.ColumnRef{Index: 7, Name: "ok", Type: prql.TypeBool}
		colEnum := &prql.ColumnRef{Index: 8, Name: "role", Type: prql.TypeEnum, EnumID: 7}

		// Float arithmetic parity (+, -, *, /, %, ^).
		for _, op := range []token.Type{
			token.TokenPlus, token.TokenMinus, token.TokenStar,
			token.TokenSlash, token.TokenPercent, token.TokenPow,
		} {
			assertExprEvalParity(t, &prql.Binary{
				Op:    op,
				Left:  colFloat,
				Right: &prql.Literal{Type: prql.TypeFloat, Value: 2.5},
				Type:  prql.TypeFloat,
			}, types, schema, ch, nil)
		}

		// Typed comparisons across Float, Text, Blob, Date, Time, Timestamp, Bool, Enum.
		ops := []token.Type{
			token.TokenEq, token.TokenNeq,
			token.TokenLt, token.TokenLte,
			token.TokenGt, token.TokenGte,
		}
		tsRef, _ := record.TimestampValue(1700000000, 200)
		tmRef, _ := record.TimeValue(1000)
		cmpPairs := []struct {
			col   prql.Expr
			rhs   prql.Expr
			param record.Value
		}{
			{colInt, &prql.Literal{Type: prql.TypeInt, Value: int64(400)}, record.Value{}},
			{colFloat, &prql.Literal{Type: prql.TypeFloat, Value: math.NaN()}, record.Value{}},
			{colFloat, &prql.Literal{Type: prql.TypeFloat, Value: 0.0}, record.Value{}},
			{colFloat, &prql.Param{Index: 1, Type: prql.TypeFloat}, record.FloatValue(math.Inf(1))},
			{colText, &prql.Literal{Type: prql.TypeText, Value: "Rock Beta Jazz"}, record.Value{}},
			{colText, &prql.Param{Index: 1, Type: prql.TypeText}, record.TextValue("Jazz")},
			{colBlob, &prql.BlobLit{Data: []byte{0x01, 0x02}}, record.Value{}},
			{colDate, &prql.Literal{Type: prql.TypeDate, Value: "1970-01-21"}, record.Value{}},
			{colTime, &prql.Param{Index: 1, Type: prql.TypeTime}, tmRef},
			{colTS, &prql.Param{Index: 1, Type: prql.TypeTimestamp}, tsRef},
			{colBool, &prql.Literal{Type: prql.TypeBool, Value: true}, record.Value{}},
			{colEnum, &prql.EnumRef{EnumID: 7, Value: 42}, record.Value{}},
			{colFloat, &prql.Literal{Type: prql.TypeNull}, record.Value{}},
		}
		for _, pair := range cmpPairs {
			var params Params
			if !pair.param.IsNull() || pair.param.Type() != record.TypeNull {
				params = Params{pair.param}
			}
			for _, op := range ops {
				assertExprEvalParity(t, &prql.Binary{
					Op: op, Left: pair.col, Right: pair.rhs, Type: prql.TypeBool,
				}, types, schema, ch, params)
				assertExprEvalParity(t, &prql.Binary{
					Op: op, Left: pair.rhs, Right: pair.col, Type: prql.TypeBool,
				}, types, schema, ch, params)
			}
		}

		// Text predicates, TokenTilde (~), compiled Regex (~=), IsNull, IN, compound &&.
		textPredExprs := []struct {
			expr   prql.Expr
			params Params
		}{
			{
				expr: &prql.Call{
					Func: "std.text.contains",
					Args: []prql.CallArg{
						{Value: &prql.Literal{Type: prql.TypeText, Value: "Jazz"}},
						{Value: colText},
					},
					Type: prql.TypeBool,
				},
			},
			{
				expr: &prql.Call{
					Func: "std.text.starts_with",
					Args: []prql.CallArg{
						{Value: &prql.Param{Index: 1, Type: prql.TypeText}},
						{Value: colText},
					},
					Type: prql.TypeBool,
				},
				params: Params{record.TextValue("Jazz")},
			},
			{
				expr: &prql.Call{
					Func: "std.text.ends_with",
					Args: []prql.CallArg{
						{Value: &prql.Literal{Type: prql.TypeText, Value: "Jazz"}},
						{Value: colText},
					},
					Type: prql.TypeBool,
				},
			},
			{
				expr: &prql.Binary{
					Op:    token.TokenTilde,
					Left:  colText,
					Right: &prql.Literal{Type: prql.TypeText, Value: "Beta"},
					Type:  prql.TypeBool,
				},
			},
			{
				expr: &prql.Binary{
					Op:    token.TokenRegex,
					Left:  colText,
					Right: &prql.Literal{Type: prql.TypeText, Value: "^Jazz"},
					Type:  prql.TypeBool,
				},
			},
			{
				expr: &prql.IsNull{Expr: colInt, Not: false},
			},
			{
				expr: &prql.IsNull{Expr: colInt, Not: true},
			},
			{
				expr: &prql.Binary{
					Op: token.TokenAnd,
					Left: &prql.Binary{
						Op:    token.TokenGte,
						Left:  colInt,
						Right: &prql.Literal{Type: prql.TypeInt, Value: int64(100)},
						Type:  prql.TypeBool,
					},
					Right: &prql.Call{
						Func: "std.text.contains",
						Args: []prql.CallArg{
							{Value: &prql.Literal{Type: prql.TypeText, Value: "Jazz"}},
							{Value: colText},
						},
						Type: prql.TypeBool,
					},
					Type: prql.TypeBool,
				},
			},
			{
				expr: &prql.Case{
					Branches: []prql.CaseBranch{
						{
							Condition: &prql.Binary{
								Op: token.TokenGt, Left: colInt,
								Right: &prql.Literal{Type: prql.TypeInt, Value: int64(7000)},
								Type:  prql.TypeBool,
							},
							Value: &prql.Literal{Type: prql.TypeText, Value: "high"},
						},
						{
							Condition: &prql.Binary{
								Op: token.TokenGt, Left: colInt,
								Right: &prql.Literal{Type: prql.TypeInt, Value: int64(3000)},
								Type:  prql.TypeBool,
							},
							Value: &prql.Literal{Type: prql.TypeText, Value: "mid"},
						},
						{
							Condition: &prql.Literal{Type: prql.TypeBool, Value: true},
							Value:     &prql.Literal{Type: prql.TypeText, Value: "low"},
						},
					},
					Type: prql.TypeText,
				},
			},
		}
		for _, tc := range textPredExprs {
			assertExprEvalParity(t, tc.expr, types, schema, ch, tc.params)
		}
		ch.Close()
	}

	// Error preservation checks:
	// 1. Float division by zero.
	types, schema, ch := buildVectorizedTestChunk(t, nil)
	defer ch.Close()
	evDiv0, err := NewExprEvaluator(&prql.Binary{
		Op:    token.TokenSlash,
		Left:  &prql.ColumnRef{Index: 1, Name: "score", Type: prql.TypeFloat},
		Right: &prql.ColumnRef{Index: 1, Name: "score", Type: prql.TypeFloat},
		Type:  prql.TypeFloat,
	}, types, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evDiv0.EvalBatch(context.Background(), ch, nil, nil); !errors.Is(err, ErrDivisionByZero) {
		t.Fatalf("float / 0.0 = %v, want ErrDivisionByZero", err)
	}

	// 2. Mismatched EnumID on non-null rows still returns ErrTypeMismatch.
	evEnumErr, err := NewExprEvaluator(&prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 8, Name: "role", Type: prql.TypeEnum, EnumID: 7},
		Right: &prql.EnumRef{EnumID: 99, Value: 1},
		Type:  prql.TypeBool,
	}, types, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evEnumErr.EvalFilter(context.Background(), ch, nil, nil); !errors.Is(
		err,
		record.ErrTypeMismatch,
	) {
		t.Fatalf("mismatched enum filter = %v, want ErrTypeMismatch", err)
	}

	// 3. Compound && where RHS can fault on NULL LHS must NOT drop RHS evaluation (row 0 has id = NULL, id2 = 0).
	ch3vl, err := NewChunk([]ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeInt, Nullable: true},
	}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ch3vl.Close()
	if err := ch3vl.AppendRow([]record.Value{record.NullValue(), record.IntValue(0)}); err != nil {
		t.Fatal(err)
	}
	ev3VL, err := NewExprEvaluator(&prql.Binary{
		Op: token.TokenAnd,
		Left: &prql.Binary{
			Op: token.TokenGt, Left: &prql.ColumnRef{Index: 0, Type: prql.TypeInt},
			Right: &prql.Literal{Type: prql.TypeInt, Value: int64(0)}, Type: prql.TypeBool,
		},
		Right: &prql.Binary{
			Op: token.TokenEq,
			Left: &prql.Binary{
				Op: token.TokenIntDiv, Left: &prql.Literal{Type: prql.TypeInt, Value: int64(1)},
				Right: &prql.ColumnRef{Index: 1, Type: prql.TypeInt}, Type: prql.TypeInt,
			},
			Right: &prql.Literal{Type: prql.TypeInt, Value: int64(1)}, Type: prql.TypeBool,
		},
		Type: prql.TypeBool,
	}, []ColumnType{{Type: record.TypeInt, Nullable: true}, {Type: record.TypeInt, Nullable: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ev3VL.EvalFilter(context.Background(), ch3vl, nil, nil); !errors.Is(
		err,
		ErrDivisionByZero,
	) {
		t.Fatalf("NULL && (1/0 == 1) = %v, want ErrDivisionByZero", err)
	}
}

func TestVectorizedKernels_ZeroAllocFilterAndTextPred(t *testing.T) {
	types := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeTimestamp, Nullable: true},
		{Type: record.TypeEnum, Nullable: true, EnumID: 7},
	}
	schema := []prql.Column{
		{Name: "id", Type: prql.TypeInt},
		{Name: "score", Type: prql.TypeFloat},
		{Name: "name", Type: prql.TypeText},
		{Name: "ts", Type: prql.TypeTimestamp},
		{Name: "kind", Type: prql.TypeEnum, EnumID: 7},
	}
	const rows = 500
	ch, err := NewChunk(types, rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	for i := range rows {
		name := fmt.Sprintf("station-%d", i)
		if i%10 == 0 {
			name = "Jazz FM " + name
		}
		tsVal, _ := record.TimestampValue(1700000000+int64(i), uint32(i))
		if err := ch.AppendRow([]record.Value{
			record.IntValue(int64(i)),
			record.FloatValue(float64(i) * 0.5),
			record.TextValue(name),
			tsVal,
			record.EnumValue(int16(i % 3)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	colID := &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}
	colScore := &prql.ColumnRef{Index: 1, Name: "score", Type: prql.TypeFloat}
	colName := &prql.ColumnRef{Index: 2, Name: "name", Type: prql.TypeText}

	filters := []struct {
		name     string
		expr     prql.Expr
		wantHits int
	}{
		{
			name: "int_ge",
			expr: &prql.Binary{
				Op: token.TokenGte, Left: colID,
				Right: &prql.Literal{Type: prql.TypeInt, Value: int64(50)}, Type: prql.TypeBool,
			},
			wantHits: 450,
		},
		{
			name: "float_and_int",
			expr: &prql.Binary{
				Op: token.TokenAnd,
				Left: &prql.Binary{
					Op: token.TokenGte, Left: colScore,
					Right: &prql.Literal{Type: prql.TypeFloat, Value: 50.5}, Type: prql.TypeBool,
				},
				Right: &prql.Binary{
					Op: token.TokenLt, Left: colID,
					Right: &prql.Literal{Type: prql.TypeInt, Value: int64(400)}, Type: prql.TypeBool,
				},
				Type: prql.TypeBool,
			},
			wantHits: 299,
		},
		{
			name: "text_eq",
			expr: &prql.Binary{
				Op: token.TokenEq, Left: colName,
				Right: &prql.Literal{Type: prql.TypeText, Value: "Jazz FM station-10"}, Type: prql.TypeBool,
			},
			wantHits: 1,
		},
		{
			name: "text_contains",
			expr: &prql.Call{
				Func: "std.text.contains",
				Args: []prql.CallArg{
					{Value: &prql.Literal{Type: prql.TypeText, Value: "Jazz"}},
					{Value: colName},
				},
				Type: prql.TypeBool,
			},
			wantHits: 50,
		},
		{
			name: "text_tilde",
			expr: &prql.Binary{
				Op: token.TokenTilde, Left: colName,
				Right: &prql.Literal{Type: prql.TypeText, Value: "Jazz"}, Type: prql.TypeBool,
			},
			wantHits: 50,
		},
		{
			name:     "is_null",
			expr:     &prql.IsNull{Expr: colID, Not: false},
			wantHits: 0,
		},
		{
			name: "in_text",
			expr: &prql.Call{
				Func: "std.in",
				Args: []prql.CallArg{
					{Value: &prql.Array{Items: []prql.Expr{
						&prql.Literal{Type: prql.TypeText, Value: "station-1"},
						&prql.Literal{Type: prql.TypeText, Value: "station-2"},
						&prql.Literal{Type: prql.TypeText, Value: "station-3"},
					}}},
					{Value: colName},
				},
				Type: prql.TypeBool,
			},
			wantHits: 3,
		},
	}

	ctx := context.Background()
	selBuf := make([]uint32, 0, rows)
	for _, tc := range filters {
		ev, err := NewExprEvaluator(tc.expr, types, schema)
		if err != nil {
			t.Fatalf("%s compile: %v", tc.name, err)
		}
		allocs := testing.AllocsPerRun(25, func() {
			var ferr error
			selBuf, ferr = ev.EvalFilter(ctx, ch, selBuf[:0], nil)
			if ferr != nil || len(selBuf) != tc.wantHits {
				t.Fatalf("%s: got (%d, %v), want %d", tc.name, len(selBuf), ferr, tc.wantHits)
			}
		})
		if allocs != 0 {
			t.Fatalf("%s EvalFilter allocs = %.1f, want 0", tc.name, allocs)
		}
	}

	evCase, err := NewExprEvaluator(&prql.Case{
		Branches: []prql.CaseBranch{
			{
				Condition: &prql.Binary{
					Op: token.TokenGt, Left: colID,
					Right: &prql.Literal{Type: prql.TypeInt, Value: int64(300)}, Type: prql.TypeBool,
				},
				Value: &prql.Literal{Type: prql.TypeText, Value: "high"},
			},
			{
				Condition: &prql.Binary{
					Op: token.TokenGt, Left: colID,
					Right: &prql.Literal{Type: prql.TypeInt, Value: int64(100)}, Type: prql.TypeBool,
				},
				Value: &prql.Literal{Type: prql.TypeText, Value: "mid"},
			},
			{
				Condition: &prql.Literal{Type: prql.TypeBool, Value: true},
				Value:     &prql.Literal{Type: prql.TypeText, Value: "low"},
			},
		},
		Type: prql.TypeText,
	}, types, schema)
	if err != nil {
		t.Fatal(err)
	}
	caseAllocs := testing.AllocsPerRun(20, func() {
		v, cerr := evCase.EvalBatch(ctx, ch, nil, nil)
		if cerr != nil || v.Len() != rows {
			t.Fatalf("case EvalBatch = (%v, %v)", v, cerr)
		}
		v.Close()
	})
	if caseAllocs > 20 {
		t.Fatalf("500-row case EvalBatch allocs = %.1f, want <= 20", caseAllocs)
	}
}

func TestProjectOp_OwnershipSafePassThroughAndMemoryAccount(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryAccount(256<<10, nil)
	types := []ColumnType{
		{Type: record.TypeInt, Nullable: false},
		{Type: record.TypeText, Nullable: false},
	}
	prqlCols := []prql.Column{
		{Name: "id", Type: prql.TypeInt},
		{Name: "name", Type: prql.TypeText},
	}

	const totalRows = 500
	rows := make([][]prql.Expr, totalRows)
	for i := range totalRows {
		rows[i] = []prql.Expr{
			&prql.Literal{Type: prql.TypeInt, Value: int64(i)},
			&prql.Literal{Type: prql.TypeText, Value: fmt.Sprintf("station-%04d", i)},
		}
	}
	src := &plan.PhysicalValues{Rows: rows, Columns: prqlCols}

	// 1. Pure pass-through with duplicate columns + upstream HasSel filter + Rebind.
	filtered := &plan.PhysicalFilter{
		Input: src,
		Predicate: &prql.Binary{
			Op: token.TokenGte, Left: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.Param{Index: 1, Type: prql.TypeInt}, Type: prql.TypeBool,
		},
	}
	dupProj := &plan.PhysicalProject{
		Input: filtered,
		Exprs: []prql.Expr{
			&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
		},
		Columns: []prql.Column{
			{Name: "id1", Type: prql.TypeInt},
			{Name: "id2", Type: prql.TypeInt},
			{Name: "name", Type: prql.TypeText},
		},
	}
	cpDup, err := Build(&plan.PhysicalPlan{Root: dupProj, Schema: dupProj.Columns})
	if err != nil {
		t.Fatal(err)
	}
	opDup, err := cpDup.NewExecution(&ExecContext{
		Mem:    mem,
		Params: Params{record.IntValue(490)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := opDup.Open(ctx); err != nil {
		t.Fatal(err)
	}
	gotCount := 0
	for {
		c, nerr := opDup.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
		gotCount += c.LogicalLen()
	}
	if gotCount != 10 {
		t.Fatalf("dupProj count = %d, want 10", gotCount)
	}
	if err := opDup.Rebind(Params{record.IntValue(495)}); err != nil {
		t.Fatal(err)
	}
	if err := opDup.Open(ctx); err != nil {
		t.Fatal(err)
	}
	rebindCount := 0
	for {
		c, nerr := opDup.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
		rebindCount += c.LogicalLen()
	}
	if rebindCount != 5 {
		t.Fatalf("dupProj rebind count = %d, want 5", rebindCount)
	}
	if err := opDup.Close(); err != nil {
		t.Fatal(err)
	}
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opDup.Close = %d, want 0", mem.Used())
	}

	// 2. Mixed pass-through + computed expression, both with !HasSel and HasSel + error mid-column cleanup.
	mixedProj := &plan.PhysicalProject{
		Input: src,
		Exprs: []prql.Expr{
			&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			&prql.Binary{
				Op: token.TokenPlus, Left: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
				Right: &prql.Literal{Type: prql.TypeInt, Value: int64(1)}, Type: prql.TypeInt,
			},
		},
		Columns: []prql.Column{
			{Name: "id", Type: prql.TypeInt},
			{Name: "next_id", Type: prql.TypeInt},
		},
	}
	cpMixed, err := Build(&plan.PhysicalPlan{Root: mixedProj, Schema: mixedProj.Columns})
	if err != nil {
		t.Fatal(err)
	}
	opMixed, err := cpMixed.NewExecution(&ExecContext{Mem: mem})
	if err != nil {
		t.Fatal(err)
	}
	if err := opMixed.Open(ctx); err != nil {
		t.Fatal(err)
	}
	mixedRows := 0
	for {
		c, nerr := opMixed.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
		if c.Cols[0].GetValue(0).Int64()+1 != c.Cols[1].GetValue(0).Int64() {
			t.Fatalf("mixedProj mismatch")
		}
		mixedRows += c.LogicalLen()
	}
	if mixedRows != totalRows {
		t.Fatalf("mixedRows = %d, want %d", mixedRows, totalRows)
	}
	if err := opMixed.Close(); err != nil {
		t.Fatal(err)
	}
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opMixed.Close = %d, want 0", mem.Used())
	}

	// Regression: Close() must release memory reservations without clearing last returned Chunk Len/Cols.
	opInspect, err := cpMixed.NewExecution(&ExecContext{Mem: mem})
	if err != nil {
		t.Fatal(err)
	}
	if err := opInspect.Open(ctx); err != nil {
		t.Fatal(err)
	}
	lastCh, nerr := opInspect.Next(ctx)
	if nerr != nil || lastCh == nil || lastCh.LogicalLen() != totalRows {
		t.Fatalf("opInspect.Next = (%v, %v)", lastCh, nerr)
	}
	if err := opInspect.Close(); err != nil {
		t.Fatal(err)
	}
	if lastCh.LogicalLen() != totalRows || len(lastCh.Cols) != 2 {
		t.Fatalf("lastCh mutated on Close(): len=%d cols=%d", lastCh.LogicalLen(), len(lastCh.Cols))
	}
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opInspect.Close = %d, want 0", mem.Used())
	}

	// 3. Error mid-projection must release previously evaluated columns cleanly.
	errProj := &plan.PhysicalProject{
		Input: src,
		Exprs: []prql.Expr{
			&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
			&prql.Binary{
				Op: token.TokenIntDiv, Left: &prql.Literal{Type: prql.TypeInt, Value: int64(1)},
				Right: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}, Type: prql.TypeInt,
			},
		},
		Columns: []prql.Column{
			{Name: "name", Type: prql.TypeText},
			{Name: "inv", Type: prql.TypeInt},
		},
	}
	cpErr, err := Build(&plan.PhysicalPlan{Root: errProj, Schema: errProj.Columns})
	if err != nil {
		t.Fatal(err)
	}
	opErr, err := cpErr.NewExecution(&ExecContext{Mem: mem})
	if err != nil {
		t.Fatal(err)
	}
	if err := opErr.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if _, nerr := opErr.Next(ctx); !errors.Is(nerr, ErrDivisionByZero) {
		t.Fatalf("errProj Next = %v, want ErrDivisionByZero", nerr)
	}
	_ = opErr.Close()
	if mem.Used() != 0 {
		t.Fatalf("mem leak after opErr failure = %d, want 0", mem.Used())
	}

	// 4. Pass-through Project alloc check over HasSel input chunk.
	inChunk, err := NewChunk(types, totalRows, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range totalRows {
		_ = inChunk.AppendRow([]record.Value{record.IntValue(int64(i)), record.TextValue("row")})
	}
	defer inChunk.Close()
	_ = inChunk.SetSelection([]uint32{1, 3, 5, 7, 9})

	oneShotChild := &fixedChunkOp{chunk: inChunk, schema: types}
	projCompiled, err := compileProjectNode(&plan.PhysicalProject{
		Input: &plan.PhysicalValues{Columns: prqlCols},
		Exprs: []prql.Expr{
			&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
		},
		Columns: prqlCols,
	})
	if err != nil {
		t.Fatal(err)
	}
	pOp := &projectOp{
		opBase: newOpBase(&execEnv{}, prqlColsToTypes(prqlCols), nil),
		tmpl:   projCompiled,
		child:  oneShotChild,
	}
	allocs := testing.AllocsPerRun(25, func() {
		oneShotChild.emitted = false
		c, nerr := pOp.Next(ctx)
		if nerr != nil || c == nil || c.LogicalLen() != 5 {
			t.Fatalf("pOp.Next = (%v, %v)", c, nerr)
		}
	})
	_ = pOp.Close()
	if allocs > 2 {
		t.Fatalf("pass-through projectOp.Next allocs = %.1f, want <= 2", allocs)
	}
}

func prqlColsToTypes(cols []prql.Column) []ColumnType { return columnTypesFromPRQL(cols) }

type fixedChunkOp struct {
	chunk   *Chunk
	schema  []ColumnType
	emitted bool
}

func (f *fixedChunkOp) Open(context.Context) error { f.emitted = false; return nil }
func (f *fixedChunkOp) Next(context.Context) (*Chunk, error) {
	if f.emitted {
		return nil, nil
	}
	f.emitted = true
	return f.chunk, nil
}
func (f *fixedChunkOp) Close() error         { return nil }
func (f *fixedChunkOp) Schema() []ColumnType { return f.schema }
func (f *fixedChunkOp) Children() []Operator { return nil }
func (f *fixedChunkOp) Explain() ExplainNode { return ExplainNode{Name: "Fixed"} }
func (f *fixedChunkOp) Stats() OperatorStats { return OperatorStats{} }
func (f *fixedChunkOp) Rebind(Params) error  { f.emitted = false; return nil }

func TestCollectStats_GatedDurationAndPreservedCounters(t *testing.T) {
	ctx := context.Background()
	cols := []prql.Column{
		{Name: "id", Type: prql.TypeInt},
	}
	pNode := &plan.PhysicalProject{
		Input: &plan.PhysicalValues{
			Rows: [][]prql.Expr{
				{&prql.Literal{Type: prql.TypeInt, Value: int64(1)}},
				{&prql.Literal{Type: prql.TypeInt, Value: int64(2)}},
			},
			Columns: cols,
		},
		Exprs:   []prql.Expr{&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}},
		Columns: cols,
	}

	cpNormal, err := Build(&plan.PhysicalPlan{Root: pNode, Schema: cols})
	if err != nil {
		t.Fatal(err)
	}
	opNoStats, err := cpNormal.NewExecution(&ExecContext{CollectStats: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := opNoStats.Open(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		c, nerr := opNoStats.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
	}
	stOff := opNoStats.Stats()
	_ = opNoStats.Close()
	if stOff.Duration != 0 || stOff.RowsOut != 2 || stOff.RowsIn != 2 || stOff.ChunksOut != 1 {
		t.Fatalf("CollectStats=false stats = %+v, want Duration==0 and accurate row/chunk counts", stOff)
	}

	opWithStats, err := cpNormal.NewExecution(&ExecContext{CollectStats: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := opWithStats.Open(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		c, nerr := opWithStats.Next(ctx)
		if nerr != nil {
			t.Fatal(nerr)
		}
		if c == nil {
			break
		}
	}
	stOn := opWithStats.Stats()
	_ = opWithStats.Close()
	if stOn.Duration <= 0 || stOn.RowsOut != 2 {
		t.Fatalf("CollectStats=true stats = %+v, want Duration > 0 and RowsOut == 2", stOn)
	}
}

func TestVectorizedKernels_AndShortCircuitUTF8Error(t *testing.T) {
	ctx := context.Background()
	types := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeText, Nullable: true},
	}
	schema := []prql.Column{
		{Name: "id", Type: prql.TypeInt},
		{Name: "name", Type: prql.TypeText},
	}

	buildChunk := func(includeValidSecondRow bool) *Chunk {
		ch, err := NewChunk(types, 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ch.Cols[0].AppendNull(); err != nil {
			t.Fatal(err)
		}
		if err := ch.Cols[1].appendRawVarBytes([]byte{0xff}); err != nil {
			t.Fatal(err)
		}
		ch.Len = 1
		if includeValidSecondRow {
			if err := ch.AppendRow([]record.Value{record.IntValue(1), record.TextValue("abc")}); err != nil {
				t.Fatal(err)
			}
		}
		return ch
	}

	colID := &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}
	colName := &prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText}
	idGt0 := &prql.Binary{
		Op: token.TokenGt, Left: colID,
		Right: &prql.Literal{Type: prql.TypeInt, Value: int64(0)}, Type: prql.TypeBool,
	}
	nameTilde := &prql.Binary{
		Op: token.TokenTilde, Left: colName,
		Right: &prql.Literal{Type: prql.TypeText, Value: "a"}, Type: prql.TypeBool,
	}
	nameContains := &prql.Call{
		Func: "std.text.contains",
		Args: []prql.CallArg{
			{Value: &prql.Literal{Type: prql.TypeText, Value: "a"}},
			{Value: colName},
		},
		Type: prql.TypeBool,
	}

	preds := []prql.Expr{
		&prql.Binary{Op: token.TokenAnd, Left: idGt0, Right: nameTilde, Type: prql.TypeBool},
		&prql.Call{
			Func: "std.and",
			Args: []prql.CallArg{{Value: idGt0}, {Value: nameContains}},
			Type: prql.TypeBool,
		},
		&prql.Binary{
			Op: token.TokenAnd, Left: &prql.Literal{Type: prql.TypeNull},
			Right: nameTilde, Type: prql.TypeBool,
		},
	}

	ectx := &EvalContext{HasNow: true}
	for _, includeSecond := range []bool{false, true} {
		ch := buildChunk(includeSecond)
		for _, pred := range preds {
			ev, err := NewExprEvaluator(pred, types, schema)
			if err != nil {
				t.Fatal(err)
			}
			if _, ferr := ev.EvalFilter(ctx, ch, nil, ectx); !errors.Is(ferr, record.ErrInvalidUTF8) {
				t.Fatalf(
					"includeSecond=%v pred=%T EvalFilter err = %v, want ErrInvalidUTF8",
					includeSecond, pred, ferr,
				)
			}
		}
		falseAnd := &prql.Binary{
			Op: token.TokenAnd, Left: &prql.Literal{Type: prql.TypeBool, Value: false},
			Right: nameTilde, Type: prql.TypeBool,
		}
		evFalse, err := NewExprEvaluator(falseAnd, types, schema)
		if err != nil {
			t.Fatal(err)
		}
		gotSel, ferr := evFalse.EvalFilter(ctx, ch, nil, ectx)
		if ferr != nil || len(gotSel) != 0 {
			t.Fatalf("false && nameTilde = (%v, %v), want ([], nil)", gotSel, ferr)
		}
		ch.Close()
	}
}
