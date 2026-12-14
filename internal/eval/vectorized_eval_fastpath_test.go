package eval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func buildVectorizedTestChunk(t *testing.T, sel []uint32) ([]ColumnType, []ir.Column, *Chunk) {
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
	schema := []ir.Column{
		{Name: "id", Type: ir.TypeInt},
		{Name: "score", Type: ir.TypeFloat},
		{Name: "name", Type: ir.TypeText},
		{Name: "raw", Type: ir.TypeBlob},
		{Name: "dt", Type: ir.TypeDate},
		{Name: "tm", Type: ir.TypeTime},
		{Name: "ts", Type: ir.TypeTimestamp},
		{Name: "ok", Type: ir.TypeBool},
		{Name: "role", Type: ir.TypeEnum, EnumID: 7},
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
	expr ir.Expr,
	types []ColumnType,
	schema []ir.Column,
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

		colInt := &ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt}
		colFloat := &ir.ColumnRef{Index: 1, Name: "score", Type: ir.TypeFloat}
		colText := &ir.ColumnRef{Index: 2, Name: "name", Type: ir.TypeText}
		colBlob := &ir.ColumnRef{Index: 3, Name: "raw", Type: ir.TypeBlob}
		colDate := &ir.ColumnRef{Index: 4, Name: "dt", Type: ir.TypeDate}
		colTime := &ir.ColumnRef{Index: 5, Name: "tm", Type: ir.TypeTime}
		colTS := &ir.ColumnRef{Index: 6, Name: "ts", Type: ir.TypeTimestamp}
		colBool := &ir.ColumnRef{Index: 7, Name: "ok", Type: ir.TypeBool}
		colEnum := &ir.ColumnRef{Index: 8, Name: "role", Type: ir.TypeEnum, EnumID: 7}

		// Float arithmetic parity (+, -, *, /, %, ^).
		for _, op := range []token.Type{
			token.TokenPlus, token.TokenMinus, token.TokenStar,
			token.TokenSlash, token.TokenPercent, token.TokenPow,
		} {
			assertExprEvalParity(t, &ir.Binary{
				Op:    op,
				Left:  colFloat,
				Right: &ir.Literal{Type: ir.TypeFloat, Value: 2.5},
				Type:  ir.TypeFloat,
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
			col   ir.Expr
			rhs   ir.Expr
			param record.Value
		}{
			{colInt, &ir.Literal{Type: ir.TypeInt, Value: int64(400)}, record.Value{}},
			{colFloat, &ir.Literal{Type: ir.TypeFloat, Value: math.NaN()}, record.Value{}},
			{colFloat, &ir.Literal{Type: ir.TypeFloat, Value: 0.0}, record.Value{}},
			{colFloat, &ir.Param{Index: 1, Type: ir.TypeFloat}, record.FloatValue(math.Inf(1))},
			{colText, &ir.Literal{Type: ir.TypeText, Value: "Rock Beta Jazz"}, record.Value{}},
			{colText, &ir.Param{Index: 1, Type: ir.TypeText}, record.TextValue("Jazz")},
			{colBlob, &ir.BlobLit{Data: []byte{0x01, 0x02}}, record.Value{}},
			{colDate, &ir.Literal{Type: ir.TypeDate, Value: "1970-01-21"}, record.Value{}},
			{colTime, &ir.Param{Index: 1, Type: ir.TypeTime}, tmRef},
			{colTS, &ir.Param{Index: 1, Type: ir.TypeTimestamp}, tsRef},
			{colBool, &ir.Literal{Type: ir.TypeBool, Value: true}, record.Value{}},
			{colEnum, &ir.EnumRef{EnumID: 7, Value: 42}, record.Value{}},
			{colFloat, &ir.Literal{Type: ir.TypeNull}, record.Value{}},
		}
		for _, pair := range cmpPairs {
			var params Params
			if !pair.param.IsNull() || pair.param.Type() != record.TypeNull {
				params = Params{pair.param}
			}
			for _, op := range ops {
				assertExprEvalParity(t, &ir.Binary{
					Op: op, Left: pair.col, Right: pair.rhs, Type: ir.TypeBool,
				}, types, schema, ch, params)
				assertExprEvalParity(t, &ir.Binary{
					Op: op, Left: pair.rhs, Right: pair.col, Type: ir.TypeBool,
				}, types, schema, ch, params)
			}
		}

		// Text predicates, TokenTilde (~), compiled Regex (~=), IsNull, IN, compound &&.
		textPredExprs := []struct {
			expr   ir.Expr
			params Params
		}{
			{
				expr: &ir.Call{
					Func: "std.text.contains",
					Args: []ir.CallArg{
						{Value: &ir.Literal{Type: ir.TypeText, Value: "Jazz"}},
						{Value: colText},
					},
					Type: ir.TypeBool,
				},
			},
			{
				expr: &ir.Call{
					Func: "std.text.starts_with",
					Args: []ir.CallArg{
						{Value: &ir.Param{Index: 1, Type: ir.TypeText}},
						{Value: colText},
					},
					Type: ir.TypeBool,
				},
				params: Params{record.TextValue("Jazz")},
			},
			{
				expr: &ir.Call{
					Func: "std.text.ends_with",
					Args: []ir.CallArg{
						{Value: &ir.Literal{Type: ir.TypeText, Value: "Jazz"}},
						{Value: colText},
					},
					Type: ir.TypeBool,
				},
			},
			{
				expr: &ir.Binary{
					Op:    token.TokenTilde,
					Left:  colText,
					Right: &ir.Literal{Type: ir.TypeText, Value: "Beta"},
					Type:  ir.TypeBool,
				},
			},
			{
				expr: &ir.Binary{
					Op:    token.TokenRegex,
					Left:  colText,
					Right: &ir.Literal{Type: ir.TypeText, Value: "^Jazz"},
					Type:  ir.TypeBool,
				},
			},
			{
				expr: &ir.IsNull{Expr: colInt, Not: false},
			},
			{
				expr: &ir.IsNull{Expr: colInt, Not: true},
			},
			{
				expr: &ir.Binary{
					Op: token.TokenAnd,
					Left: &ir.Binary{
						Op:    token.TokenGte,
						Left:  colInt,
						Right: &ir.Literal{Type: ir.TypeInt, Value: int64(100)},
						Type:  ir.TypeBool,
					},
					Right: &ir.Call{
						Func: "std.text.contains",
						Args: []ir.CallArg{
							{Value: &ir.Literal{Type: ir.TypeText, Value: "Jazz"}},
							{Value: colText},
						},
						Type: ir.TypeBool,
					},
					Type: ir.TypeBool,
				},
			},
			{
				expr: &ir.Case{
					Branches: []ir.CaseBranch{
						{
							Condition: &ir.Binary{
								Op: token.TokenGt, Left: colInt,
								Right: &ir.Literal{Type: ir.TypeInt, Value: int64(7000)},
								Type:  ir.TypeBool,
							},
							Value: &ir.Literal{Type: ir.TypeText, Value: "high"},
						},
						{
							Condition: &ir.Binary{
								Op: token.TokenGt, Left: colInt,
								Right: &ir.Literal{Type: ir.TypeInt, Value: int64(3000)},
								Type:  ir.TypeBool,
							},
							Value: &ir.Literal{Type: ir.TypeText, Value: "mid"},
						},
						{
							Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
							Value:     &ir.Literal{Type: ir.TypeText, Value: "low"},
						},
					},
					Type: ir.TypeText,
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
	evDiv0, err := NewExprEvaluator(&ir.Binary{
		Op:    token.TokenSlash,
		Left:  &ir.ColumnRef{Index: 1, Name: "score", Type: ir.TypeFloat},
		Right: &ir.ColumnRef{Index: 1, Name: "score", Type: ir.TypeFloat},
		Type:  ir.TypeFloat,
	}, types, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evDiv0.EvalBatch(context.Background(), ch, nil, nil); !errors.Is(err, ErrDivisionByZero) {
		t.Fatalf("float / 0.0 = %v, want ErrDivisionByZero", err)
	}

	// 2. Mismatched EnumID on non-null rows still returns ErrTypeMismatch.
	evEnumErr, err := NewExprEvaluator(&ir.Binary{
		Op:    token.TokenEq,
		Left:  &ir.ColumnRef{Index: 8, Name: "role", Type: ir.TypeEnum, EnumID: 7},
		Right: &ir.EnumRef{EnumID: 99, Value: 1},
		Type:  ir.TypeBool,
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
	ev3VL, err := NewExprEvaluator(&ir.Binary{
		Op: token.TokenAnd,
		Left: &ir.Binary{
			Op: token.TokenGt, Left: &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
			Right: &ir.Literal{Type: ir.TypeInt, Value: int64(0)}, Type: ir.TypeBool,
		},
		Right: &ir.Binary{
			Op: token.TokenEq,
			Left: &ir.Binary{
				Op: token.TokenIntDiv, Left: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				Right: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}, Type: ir.TypeInt,
			},
			Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}, Type: ir.TypeBool,
		},
		Type: ir.TypeBool,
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
	schema := []ir.Column{
		{Name: "id", Type: ir.TypeInt},
		{Name: "score", Type: ir.TypeFloat},
		{Name: "name", Type: ir.TypeText},
		{Name: "ts", Type: ir.TypeTimestamp},
		{Name: "kind", Type: ir.TypeEnum, EnumID: 7},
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

	colID := &ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt}
	colScore := &ir.ColumnRef{Index: 1, Name: "score", Type: ir.TypeFloat}
	colName := &ir.ColumnRef{Index: 2, Name: "name", Type: ir.TypeText}

	filters := []struct {
		name     string
		expr     ir.Expr
		wantHits int
	}{
		{
			name: "int_ge",
			expr: &ir.Binary{
				Op: token.TokenGte, Left: colID,
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(50)}, Type: ir.TypeBool,
			},
			wantHits: 450,
		},
		{
			name: "float_and_int",
			expr: &ir.Binary{
				Op: token.TokenAnd,
				Left: &ir.Binary{
					Op: token.TokenGte, Left: colScore,
					Right: &ir.Literal{Type: ir.TypeFloat, Value: 50.5}, Type: ir.TypeBool,
				},
				Right: &ir.Binary{
					Op: token.TokenLt, Left: colID,
					Right: &ir.Literal{Type: ir.TypeInt, Value: int64(400)}, Type: ir.TypeBool,
				},
				Type: ir.TypeBool,
			},
			wantHits: 299,
		},
		{
			name: "text_eq",
			expr: &ir.Binary{
				Op: token.TokenEq, Left: colName,
				Right: &ir.Literal{Type: ir.TypeText, Value: "Jazz FM station-10"}, Type: ir.TypeBool,
			},
			wantHits: 1,
		},
		{
			name: "text_contains",
			expr: &ir.Call{
				Func: "std.text.contains",
				Args: []ir.CallArg{
					{Value: &ir.Literal{Type: ir.TypeText, Value: "Jazz"}},
					{Value: colName},
				},
				Type: ir.TypeBool,
			},
			wantHits: 50,
		},
		{
			name: "text_tilde",
			expr: &ir.Binary{
				Op: token.TokenTilde, Left: colName,
				Right: &ir.Literal{Type: ir.TypeText, Value: "Jazz"}, Type: ir.TypeBool,
			},
			wantHits: 50,
		},
		{
			name:     "is_null",
			expr:     &ir.IsNull{Expr: colID, Not: false},
			wantHits: 0,
		},
		{
			name: "in_text",
			expr: &ir.Call{
				Func: "std.in",
				Args: []ir.CallArg{
					{Value: &ir.Array{Items: []ir.Expr{
						&ir.Literal{Type: ir.TypeText, Value: "station-1"},
						&ir.Literal{Type: ir.TypeText, Value: "station-2"},
						&ir.Literal{Type: ir.TypeText, Value: "station-3"},
					}}},
					{Value: colName},
				},
				Type: ir.TypeBool,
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

	evCase, err := NewExprEvaluator(&ir.Case{
		Branches: []ir.CaseBranch{
			{
				Condition: &ir.Binary{
					Op: token.TokenGt, Left: colID,
					Right: &ir.Literal{Type: ir.TypeInt, Value: int64(300)}, Type: ir.TypeBool,
				},
				Value: &ir.Literal{Type: ir.TypeText, Value: "high"},
			},
			{
				Condition: &ir.Binary{
					Op: token.TokenGt, Left: colID,
					Right: &ir.Literal{Type: ir.TypeInt, Value: int64(100)}, Type: ir.TypeBool,
				},
				Value: &ir.Literal{Type: ir.TypeText, Value: "mid"},
			},
			{
				Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
				Value:     &ir.Literal{Type: ir.TypeText, Value: "low"},
			},
		},
		Type: ir.TypeText,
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

func TestVectorizedKernels_AndShortCircuitUTF8Error(t *testing.T) {
	ctx := context.Background()
	types := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeText, Nullable: true},
	}
	schema := []ir.Column{
		{Name: "id", Type: ir.TypeInt},
		{Name: "name", Type: ir.TypeText},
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

	colID := &ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt}
	colName := &ir.ColumnRef{Index: 1, Name: "name", Type: ir.TypeText}
	idGt0 := &ir.Binary{
		Op: token.TokenGt, Left: colID,
		Right: &ir.Literal{Type: ir.TypeInt, Value: int64(0)}, Type: ir.TypeBool,
	}
	nameTilde := &ir.Binary{
		Op: token.TokenTilde, Left: colName,
		Right: &ir.Literal{Type: ir.TypeText, Value: "a"}, Type: ir.TypeBool,
	}
	nameContains := &ir.Call{
		Func: "std.text.contains",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeText, Value: "a"}},
			{Value: colName},
		},
		Type: ir.TypeBool,
	}

	preds := []ir.Expr{
		&ir.Binary{Op: token.TokenAnd, Left: idGt0, Right: nameTilde, Type: ir.TypeBool},
		&ir.Call{
			Func: "std.and",
			Args: []ir.CallArg{{Value: idGt0}, {Value: nameContains}},
			Type: ir.TypeBool,
		},
		&ir.Binary{
			Op: token.TokenAnd, Left: &ir.Literal{Type: ir.TypeNull},
			Right: nameTilde, Type: ir.TypeBool,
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
		falseAnd := &ir.Binary{
			Op: token.TokenAnd, Left: &ir.Literal{Type: ir.TypeBool, Value: false},
			Right: nameTilde, Type: ir.TypeBool,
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
