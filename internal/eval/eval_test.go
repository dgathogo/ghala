package eval_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

func compilePipelineExpr(t *testing.T, schema []ir.Column, query string) ir.Expr {
	t.Helper()
	p, err := prql.CompilePipeline(query, testSchemaProvider{"t": schema})
	if err != nil {
		t.Fatalf("CompilePipeline(%q): %v", query, err)
	}
	if len(p.Transforms) == 0 {
		t.Fatalf("no transforms in %q", query)
	}
	switch tr := p.Transforms[0].(type) {
	case *ir.Derive:
		return tr.Assignments[0].Value
	case *ir.Filter:
		return tr.Predicate
	case *ir.Select:
		return tr.Fields[0]
	default:
		t.Fatalf("unexpected transform %T", tr)
		return nil
	}
}

type testSchemaProvider map[string][]ir.Column

func (p testSchemaProvider) Schema(name string) ([]ir.Column, error) {
	cols, ok := p[strings.ToLower(name)]
	if !ok {
		return nil, errors.New("table not found")
	}
	return cols, nil
}

func (testSchemaProvider) UniqueConstraints(string) ([][]string, bool) { return nil, false }

func (testSchemaProvider) Enum(name string) (ir.EnumType, bool) {
	if strings.EqualFold(name, "Role") {
		return ir.EnumType{
			ID: 7,
			Members: []ir.EnumMember{
				{Name: "guest", Value: 0},
				{Name: "admin", Value: 42},
			},
		}, true
	}
	return ir.EnumType{}, false
}

func (testSchemaProvider) Composite(name string) ([]ir.Column, bool) {
	if strings.EqualFold(name, "Address") {
		return []ir.Column{
			{Name: "city", Type: ir.TypeText, FieldID: 1},
			{Name: "zip", Type: ir.TypeInt, FieldID: 2},
		}, true
	}
	return nil, false
}

func assertScalarValueEqual(t *testing.T, got, want record.Value) {
	t.Helper()
	if got.IsNull() != want.IsNull() {
		t.Fatalf("null mismatch: got=%v want=%v", got, want)
	}
	if got.IsNull() {
		return
	}
	if got.Type() != want.Type() {
		t.Fatalf("type mismatch: got=%s want=%s", got.Type(), want.Type())
	}
	switch got.Type() {
	case record.TypeBool:
		if got.Bool() != want.Bool() {
			t.Fatalf("bool = %v, want %v", got.Bool(), want.Bool())
		}
	case record.TypeInt:
		if got.Int64() != want.Int64() {
			t.Fatalf("int = %d, want %d", got.Int64(), want.Int64())
		}
	case record.TypeFloat:
		gf, wf := got.Float64(), want.Float64()
		if math.IsNaN(wf) {
			if !math.IsNaN(gf) {
				t.Fatalf("float = %v, want NaN", gf)
			}
			return
		}
		if math.Abs(gf-wf) > 1e-9 && gf != wf {
			t.Fatalf("float = %v, want %v", gf, wf)
		}
	case record.TypeText:
		if got.Text() != want.Text() {
			t.Fatalf("text = %q, want %q", got.Text(), want.Text())
		}
	case record.TypeBlob:
		if string(got.Bytes()) != string(want.Bytes()) {
			t.Fatalf("blob = %x, want %x", got.Bytes(), want.Bytes())
		}
	case record.TypeDate:
		if got.DateDays() != want.DateDays() {
			t.Fatalf("date = %d, want %d", got.DateDays(), want.DateDays())
		}
	case record.TypeTime:
		if got.TimeNanos() != want.TimeNanos() {
			t.Fatalf("time = %d, want %d", got.TimeNanos(), want.TimeNanos())
		}
	case record.TypeTimestamp:
		gs, gn := got.Timestamp()
		ws, wn := want.Timestamp()
		if gs != ws || gn != wn {
			t.Fatalf("timestamp = (%d,%d), want (%d,%d)", gs, gn, ws, wn)
		}
	case record.TypeUUID:
		if got.UUID() != want.UUID() {
			t.Fatalf("uuid = %x, want %x", got.UUID(), want.UUID())
		}
	case record.TypeEnum:
		if got.Enum() != want.Enum() {
			t.Fatalf("enum = %d, want %d", got.Enum(), want.Enum())
		}
	case record.TypeStruct:
		gf, wf := got.StructFields(), want.StructFields()
		if len(gf) != len(wf) {
			t.Fatalf("struct field count = %d, want %d", len(gf), len(wf))
		}
		for i := range gf {
			assertScalarValueEqual(t, gf[i], wf[i])
		}
	default:
		if string(got.Bytes()) != string(want.Bytes()) {
			t.Fatalf("bytes = %x, want %x", got.Bytes(), want.Bytes())
		}
	}
}

func TestEvalScalar_LiteralsAndAllExprVariants(t *testing.T) {
	uBytes := [16]byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	tmWant, _ := record.TimeValue(12*3600*1e9 + 34*60*1e9 + 56*1e9 + 123000000)
	tsWant, _ := record.ParseTimestamp("2026-09-15T12:34:56.5+02:00")
	jsWant, _ := record.JSONTextValue([]byte(`{"a":1}`))

	cases := []struct {
		name string
		expr ir.Expr
		row  eval.RowView
		prm  eval.Params
		want record.Value
	}{
		{"null", &ir.Literal{Type: ir.TypeNull}, nil, nil, record.NullValue()},
		{"bool", &ir.Literal{Type: ir.TypeBool, Value: true}, nil, nil, record.BoolValue(true)},
		{"int", &ir.Literal{Type: ir.TypeInt, Value: int64(-42)}, nil, nil, record.IntValue(-42)},
		{"float", &ir.Literal{Type: ir.TypeFloat, Value: 3.25}, nil, nil, record.FloatValue(3.25)},
		{"text", &ir.Literal{Type: ir.TypeText, Value: "ghala"}, nil, nil, record.TextValue("ghala")},
		{"date", &ir.Literal{Type: ir.TypeDate, Value: "1970-01-03"}, nil, nil, record.DateValue(2)},
		{"time", &ir.Literal{Type: ir.TypeTime, Value: "12:34:56.123"}, nil, nil, tmWant},
		{"timestamp", &ir.Literal{Type: ir.TypeTimestamp, Value: "2026-09-15T12:34:56.5+02:00"}, nil, nil, tsWant},
		{
			"uuid",
			&ir.Literal{Type: ir.TypeUUID, Value: "12345678-9abc-def0-1122-334455667788"},
			nil,
			nil,
			record.UUIDValue(uBytes),
		},
		{"json", &ir.Literal{Type: ir.TypeJSON, Value: `{"a":1}`}, nil, nil, jsWant},
		{
			"blob",
			&ir.BlobLit{Data: []byte{0xca, 0xfe}, Hex: "cafe", Type: ir.TypeBlob},
			nil,
			nil,
			record.BlobValue([]byte{0xca, 0xfe}),
		},
		{
			"enum",
			&ir.EnumRef{EnumID: 7, Member: "admin", Value: 42, Type: ir.TypeEnum},
			nil,
			nil,
			record.EnumValue(42),
		},
		{
			"param_int",
			&ir.Param{Index: 1, Type: ir.TypeInt},
			nil,
			eval.Params{record.IntValue(99)},
			record.IntValue(99),
		},
		{
			"param_date_coerce",
			&ir.Param{Index: 1, Type: ir.TypeDate},
			nil,
			eval.Params{record.TextValue("1970-01-02")},
			record.DateValue(1),
		},
		{
			"col_path",
			&ir.ColumnRef{Index: 0, Path: []int{2}, Type: ir.TypeInt},
			eval.SliceRowView{record.StructValue([]record.Value{record.TextValue("NYC"), record.IntValue(10001)})},
			nil,
			record.IntValue(10001),
		},
		{
			"col_null_struct_path",
			&ir.ColumnRef{Index: 0, Path: []int{1}, Type: ir.TypeText},
			eval.SliceRowView{record.NullValue()},
			nil,
			record.NullValue(),
		},
		{
			"row_ref",
			&ir.RowRef{Which: "this", Offset: 1, Names: []string{"b", "c"}, Type: ir.TypeTuple},
			eval.SliceRowView{record.IntValue(1), record.IntValue(2), record.TextValue("hi")},
			nil,
			record.StructValue([]record.Value{record.IntValue(2), record.TextValue("hi")}),
		},
		{
			"tuple_struct",
			&ir.Tuple{
				Type: ir.TypeTuple,
				Fields: []ir.TupleField{
					{Name: "x", Value: &ir.Literal{Type: ir.TypeInt, Value: int64(7)}},
					{Name: "y", Value: &ir.Literal{Type: ir.TypeText, Value: "ok"}},
				},
			},
			nil,
			nil,
			record.StructValue([]record.Value{record.IntValue(7), record.TextValue("ok")}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := eval.EvalScalar(tc.expr, &eval.EvalContext{Row: tc.row, Params: tc.prm})
			if err != nil {
				t.Fatalf("EvalScalar err: %v", err)
			}
			assertScalarValueEqual(t, got, tc.want)
		})
	}
}

func TestEvalScalar_ExcludedRef(t *testing.T) {
	row := eval.ConflictRowView{
		Existing: eval.SliceRowView{record.IntValue(10), record.TextValue("old")},
		Excluded: eval.SliceRowView{
			record.IntValue(20),
			record.StructValue([]record.Value{record.TextValue("LA"), record.IntValue(90001)}),
		},
	}
	expr := &ir.ExcludedRef{Index: 1, Path: []int{1}, Type: ir.TypeText}
	got, err := eval.EvalScalar(expr, &eval.EvalContext{Row: row})
	if err != nil {
		t.Fatalf("EvalScalar ExcludedRef err: %v", err)
	}
	assertScalarValueEqual(t, got, record.TextValue("LA"))
}

func TestEvalScalar_OperatorsAnd3VL(t *testing.T) {
	cols := []ir.Column{
		{Name: "a", Type: ir.TypeInt},
		{Name: "b", Type: ir.TypeInt},
		{Name: "f", Type: ir.TypeFloat},
		{Name: "s", Type: ir.TypeText},
		{Name: "flag", Type: ir.TypeBool},
	}
	row := eval.SliceRowView{
		record.IntValue(10),
		record.IntValue(4),
		record.FloatValue(2.5),
		record.TextValue("hello world"),
		record.NullValue(),
	}

	tests := []struct {
		query string
		want  record.Value
	}{
		{`from t | derive { x = a + b }`, record.IntValue(14)},
		{`from t | derive { x = a - b }`, record.IntValue(6)},
		{`from t | derive { x = a * b }`, record.IntValue(40)},
		{`from t | derive { x = a / b }`, record.FloatValue(2.5)},
		{`from t | derive { x = a // b }`, record.IntValue(2)},
		{`from t | derive { x = a % b }`, record.IntValue(2)},
		{`from t | derive { x = 2 ** 3 }`, record.FloatValue(8)},
		{`from t | derive { x = -a }`, record.IntValue(-10)},
		{`from t | derive { x = flag ?? true }`, record.BoolValue(true)},
		{`from t | derive { x = a ?? 99 }`, record.IntValue(10)},
		{`from t | derive { x = s ~ "world" }`, record.BoolValue(true)},
		{`from t | derive { x = s ~ "WORLD" }`, record.BoolValue(false)},
		{`from t | derive { x = s ~= "^hello\\s+w" }`, record.BoolValue(true)},
		{`from t | derive { x = flag == null }`, record.BoolValue(true)},
		{`from t | derive { x = flag != null }`, record.BoolValue(false)},
		// 3VL truth tables
		{`from t | derive { x = (flag && false) }`, record.BoolValue(false)},
		{`from t | derive { x = (flag && true) }`, record.NullValue()},
		{`from t | derive { x = (flag || true) }`, record.BoolValue(true)},
		{`from t | derive { x = (flag || false) }`, record.NullValue()},
		{`from t | derive { x = !flag }`, record.NullValue()},
		{`from t | derive { x = !false }`, record.BoolValue(true)},
		// Short-circuit avoids division by zero
		{`from t | derive { x = (a == 0 && (10 / 0 > 1)) }`, record.BoolValue(false)},
		{`from t | derive { x = (a == 10 || (10 / 0 > 1)) }`, record.BoolValue(true)},
	}
	for _, tc := range tests {
		t.Run(tc.query, func(t *testing.T) {
			expr := compilePipelineExpr(t, cols, tc.query)
			got, err := eval.EvalScalar(expr, &eval.EvalContext{Row: row})
			if err != nil {
				t.Fatalf("EvalScalar(%q) err: %v", tc.query, err)
			}
			assertScalarValueEqual(t, got, tc.want)
		})
	}

	// Unary + on int and float
	plusExpr := &ir.Unary{
		Op:   token.TokenPlus,
		Expr: &ir.Literal{Type: ir.TypeInt, Value: int64(7)},
		Type: ir.TypeInt,
	}
	got, err := eval.EvalScalar(plusExpr, nil)
	if err != nil {
		t.Fatalf("unary + err: %v", err)
	}
	assertScalarValueEqual(t, got, record.IntValue(7))
}

func TestEvalScalar_ExactMixedComparisonAndOverflowGuards(t *testing.T) {
	// 2^53 + 1 != float64(2^53)
	bigInt := int64(1<<53) + 1
	bigFlt := float64(1 << 53)
	cmpExpr := &ir.Binary{
		Op:    token.TokenEq,
		Left:  &ir.Literal{Type: ir.TypeInt, Value: bigInt},
		Right: &ir.Literal{Type: ir.TypeFloat, Value: bigFlt},
		Type:  ir.TypeBool,
	}
	got, err := eval.EvalScalar(cmpExpr, nil)
	if err != nil {
		t.Fatalf("2^53+1 == 2^53.0 err: %v", err)
	}
	assertScalarValueEqual(t, got, record.BoolValue(false))

	gtExpr := &ir.Binary{
		Op:    token.TokenGt,
		Left:  &ir.Literal{Type: ir.TypeInt, Value: bigInt},
		Right: &ir.Literal{Type: ir.TypeFloat, Value: bigFlt},
		Type:  ir.TypeBool,
	}
	got, err = eval.EvalScalar(gtExpr, nil)
	if err != nil {
		t.Fatalf("2^53+1 > 2^53.0 err: %v", err)
	}
	assertScalarValueEqual(t, got, record.BoolValue(true))

	// -0.0 == +0.0 and NaN == NaN
	negZeroEq := &ir.Binary{
		Op:    token.TokenEq,
		Left:  &ir.Literal{Type: ir.TypeFloat, Value: math.Copysign(0, -1)},
		Right: &ir.Literal{Type: ir.TypeFloat, Value: 0.0},
		Type:  ir.TypeBool,
	}
	got, err = eval.EvalScalar(negZeroEq, nil)
	if err != nil {
		t.Fatalf("-0.0 == +0.0 err: %v", err)
	}
	assertScalarValueEqual(t, got, record.BoolValue(true))

	nanEq := &ir.Binary{
		Op:    token.TokenEq,
		Left:  &ir.Literal{Type: ir.TypeFloat, Value: math.NaN()},
		Right: &ir.Literal{Type: ir.TypeFloat, Value: math.NaN()},
		Type:  ir.TypeBool,
	}
	got, err = eval.EvalScalar(nanEq, nil)
	if err != nil {
		t.Fatalf("NaN == NaN err: %v", err)
	}
	assertScalarValueEqual(t, got, record.BoolValue(true))

	// Overflow & division-by-zero guards
	errCases := []struct {
		name string
		expr ir.Expr
		want error
	}{
		{
			"div_i_zero",
			&ir.Binary{
				Op:    token.TokenIntDiv,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(0)},
			},
			eval.ErrDivisionByZero,
		},
		{
			"div_f_zero",
			&ir.Binary{
				Op:    token.TokenSlash,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				Right: &ir.Literal{Type: ir.TypeFloat, Value: 0.0},
			},
			eval.ErrDivisionByZero,
		},
		{
			"mod_zero",
			&ir.Binary{
				Op:    token.TokenPercent,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(0)},
			},
			eval.ErrDivisionByZero,
		},
		{
			"div_min_int64_neg1",
			&ir.Binary{
				Op:    token.TokenIntDiv,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(math.MinInt64)},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(-1)},
			},
			eval.ErrOverflow,
		},
		{
			"neg_min_int64",
			&ir.Unary{Op: token.TokenMinus, Expr: &ir.Literal{Type: ir.TypeInt, Value: int64(math.MinInt64)}},
			eval.ErrOverflow,
		},
		{
			"add_overflow",
			&ir.Binary{
				Op:    token.TokenPlus,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(math.MaxInt64)},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			},
			eval.ErrOverflow,
		},
		{
			"sub_overflow",
			&ir.Binary{
				Op:    token.TokenMinus,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(math.MinInt64)},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			},
			eval.ErrOverflow,
		},
		{
			"mul_overflow",
			&ir.Binary{
				Op:    token.TokenStar,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(math.MaxInt64)},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(2)},
			},
			eval.ErrOverflow,
		},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := eval.EvalScalar(tc.expr, nil); !errors.Is(err, tc.want) {
				t.Fatalf("got err=%v, want %v", err, tc.want)
			}
		})
	}
}

func TestEvalScalar_AllStdlibFunctions(t *testing.T) {
	fixedNow := time.Date(2026, 9, 15, 14, 30, 45, 500_000_000, time.UTC)
	cols := []ir.Column{
		{Name: "i", Type: ir.TypeInt},
		{Name: "f", Type: ir.TypeFloat},
		{Name: "s", Type: ir.TypeText},
		{Name: "ts", Type: ir.TypeTimestamp},
		{Name: "j", Type: ir.TypeJSON},
	}
	jsDoc, _ := record.JSONTextValue([]byte(`{"user":{"name":"Alice","scores":[10,20,30]}}`))
	tsCol, _ := record.TimestampValue(time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC).Unix(), 0)
	row := eval.SliceRowView{
		record.IntValue(-5),
		record.FloatValue(3.14159),
		record.TextValue("  Héllo Ghala!  "),
		tsCol,
		jsDoc,
	}

	tests := []struct {
		query string
		want  record.Value
	}{
		// math.*
		{`from t | derive { x = math.abs i }`, record.IntValue(5)},
		{`from t | derive { x = math.abs (-2.5) }`, record.FloatValue(2.5)},
		{`from t | derive { x = math.floor f }`, record.IntValue(3)},
		{`from t | derive { x = math.ceil f }`, record.IntValue(4)},
		{`from t | derive { x = math.pi }`, record.FloatValue(math.Pi)},
		{`from t | derive { x = math.exp 0 }`, record.FloatValue(1)},
		{`from t | derive { x = math.ln 1 }`, record.FloatValue(0)},
		{`from t | derive { x = math.log10 100 }`, record.FloatValue(2)},
		{`from t | derive { x = math.log 2 8 }`, record.FloatValue(3)},
		{`from t | derive { x = math.sqrt 9 }`, record.FloatValue(3)},
		{`from t | derive { x = math.degrees math.pi }`, record.FloatValue(180)},
		{`from t | derive { x = math.radians 180 }`, record.FloatValue(math.Pi)},
		{`from t | derive { x = math.cos 0 }`, record.FloatValue(1)},
		{`from t | derive { x = math.acos 1 }`, record.FloatValue(0)},
		{`from t | derive { x = math.sin 0 }`, record.FloatValue(0)},
		{`from t | derive { x = math.asin 0 }`, record.FloatValue(0)},
		{`from t | derive { x = math.tan 0 }`, record.FloatValue(0)},
		{`from t | derive { x = math.atan 0 }`, record.FloatValue(0)},
		{`from t | derive { x = math.pow 3 2 }`, record.FloatValue(8)},
		{`from t | derive { x = math.round 2 f }`, record.FloatValue(3.14)},

		// text.*
		{`from t | derive { x = text.lower "ABC" }`, record.TextValue("abc")},
		{`from t | derive { x = text.upper "abc" }`, record.TextValue("ABC")},
		{`from t | derive { x = text.ltrim s }`, record.TextValue("Héllo Ghala!  ")},
		{`from t | derive { x = text.rtrim s }`, record.TextValue("  Héllo Ghala!")},
		{`from t | derive { x = text.trim s }`, record.TextValue("Héllo Ghala!")},
		{`from t | derive { x = text.length "Héllo" }`, record.IntValue(5)},
		{`from t | derive { x = text.extract 2 3 "Héllo" }`, record.TextValue("éll")},
		{`from t | derive { x = text.replace "Ghala" "World" (text.trim s) }`, record.TextValue("Héllo World!")},
		{`from t | derive { x = text.starts_with "Hé" (text.trim s) }`, record.BoolValue(true)},
		{`from t | derive { x = text.contains "Ghala" s }`, record.BoolValue(true)},
		{`from t | derive { x = text.ends_with "!" (text.trim s) }`, record.BoolValue(true)},

		// date.* & prql.version
		{`from t | derive { x = date.now }`, func() record.Value {
			v, _ := record.TimestampValue(fixedNow.Unix(), uint32(fixedNow.Nanosecond()))
			return v
		}()},
		{`from t | derive { x = date.to_text "%Y-%m-%d %H:%M" date.now }`, record.TextValue("2026-09-15 14:30")},
		{`from t | derive { x = date.diff "day" ts date.now }`, record.IntValue(5)},
		{`from t | derive { x = date.trunc "day" date.now }`, func() record.Value {
			v, _ := record.TimestampValue(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC).Unix(), 0)
			return v
		}()},
		{`from t | derive { x = prql.version }`, record.TextValue(eval.PRQLVersion)},

		// json.get
		{`from t | derive { x = json.get "$.user.name" j }`, record.TextValue("Alice")},
		{`from t | derive { x = json.get "$.user.scores[1]" j }`, record.IntValue(20)},
		{`from t | derive { x = json.get "$.missing" j }`, record.NullValue()},

		// in (range and array)
		{`from t | derive { x = (i | in (-5)..0) }`, record.BoolValue(true)},
		{`from t | derive { x = (i | in 0..10) }`, record.BoolValue(false)},
		{`from t | derive { x = (i | in (-10)..) }`, record.BoolValue(true)},
		{`from t | derive { x = (i | in ..(-6)) }`, record.BoolValue(false)},
		{`from t | derive { x = (i | in [-5, 1, 2]) }`, record.BoolValue(true)},

		// case & fstring
		{`from t | derive { x = case [i > 0 => "pos", i < 0 => "neg", true => "zero"] }`, record.TextValue("neg")},
		{`from t | derive { x = f"i={i},neg={i < 0}" }`, record.TextValue("i=-5,neg=true")},
	}

	ectx := &eval.EvalContext{
		Row:    row,
		Now:    fixedNow,
		HasNow: true,
	}
	for _, tc := range tests {
		t.Run(tc.query, func(t *testing.T) {
			expr := compilePipelineExpr(t, cols, tc.query)
			got, err := eval.EvalScalar(expr, ectx)
			if err != nil {
				t.Fatalf("EvalScalar(%q) err: %v", tc.query, err)
			}
			assertScalarValueEqual(t, got, tc.want)
		})
	}
}

func TestEvalScalar_StdIn3VLAndStdAsCastsAndDirectCalls(t *testing.T) {
	// std.in with NULLs:
	// 1 in [1, null] == true
	inTrue := &ir.Call{
		Func: "std.in",
		Args: []ir.CallArg{
			{
				Value: &ir.Array{
					Items: []ir.Expr{
						&ir.Literal{Type: ir.TypeInt, Value: int64(2)},
						&ir.Literal{Type: ir.TypeNull},
					},
				},
			},
			{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(2)}},
		},
	}
	got, err := eval.EvalScalar(inTrue, nil)
	if err != nil {
		t.Fatalf("inTrue err: %v", err)
	}
	assertScalarValueEqual(t, got, record.BoolValue(true))

	// 1 in [2, null] == NULL
	inNull := &ir.Call{
		Func: "std.in",
		Args: []ir.CallArg{
			{
				Value: &ir.Array{
					Items: []ir.Expr{
						&ir.Literal{Type: ir.TypeInt, Value: int64(2)},
						&ir.Literal{Type: ir.TypeNull},
					},
				},
			},
			{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
		},
	}
	got, err = eval.EvalScalar(inNull, nil)
	if err != nil {
		t.Fatalf("inNull err: %v", err)
	}
	assertScalarValueEqual(t, got, record.NullValue())

	// null in [] == false
	inEmpty := &ir.Call{
		Func: "std.in",
		Args: []ir.CallArg{
			{Value: &ir.Array{Items: nil}},
			{Value: &ir.Literal{Type: ir.TypeNull}},
		},
	}
	got, err = eval.EvalScalar(inEmpty, nil)
	if err != nil {
		t.Fatalf("inEmpty err: %v", err)
	}
	assertScalarValueEqual(t, got, record.BoolValue(false))

	// std.as casts
	castCases := []struct {
		name   string
		toType string
		val    ir.Expr
		want   record.Value
	}{
		{"text_to_int", "int", &ir.Literal{Type: ir.TypeText, Value: " 42 "}, record.IntValue(42)},
		{"float_to_int", "int", &ir.Literal{Type: ir.TypeFloat, Value: -3.9}, record.IntValue(-3)},
		{"int_to_float", "float", &ir.Literal{Type: ir.TypeInt, Value: int64(5)}, record.FloatValue(5.0)},
		{"text_to_bool", "bool", &ir.Literal{Type: ir.TypeText, Value: "TRUE"}, record.BoolValue(true)},
		{"int_to_text", "text", &ir.Literal{Type: ir.TypeInt, Value: int64(123)}, record.TextValue("123")},
		{"text_to_date", "date", &ir.Literal{Type: ir.TypeText, Value: "1970-01-02"}, record.DateValue(1)},
		{"int_to_enum", "enum", &ir.Literal{Type: ir.TypeInt, Value: int64(17)}, record.EnumValue(17)},
		{"text_to_blob", "blob", &ir.Literal{Type: ir.TypeText, Value: "hi"}, record.BlobValue([]byte("hi"))},
		{"null_to_int", "int", &ir.Literal{Type: ir.TypeNull}, record.NullValue()},
	}
	for _, tc := range castCases {
		t.Run(tc.name, func(t *testing.T) {
			call := &ir.Call{
				Func: "std.as",
				Args: []ir.CallArg{
					{Value: &ir.Literal{Type: ir.TypeText, Value: tc.toType}},
					{Value: tc.val},
				},
			}
			got, err := eval.EvalScalar(call, nil)
			if err != nil {
				t.Fatalf("std.as %s err: %v", tc.name, err)
			}
			assertScalarValueEqual(t, got, tc.want)
		})
	}

	// Cast overflow error
	overflowCast := &ir.Call{
		Func: "std.as",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeText, Value: "int"}},
			{Value: &ir.Literal{Type: ir.TypeFloat, Value: 1e30}},
		},
	}
	if _, err := eval.EvalScalar(overflowCast, nil); err == nil {
		t.Fatal("expected overflow error casting 1e30 to int")
	}

	// Direct operator stdlib calls
	for _, fn := range []struct {
		name string
		args []ir.Expr
		want record.Value
	}{
		{"std.add", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(2)}, &ir.Literal{Type: ir.TypeInt, Value: int64(3)}}, record.IntValue(5)},
		{"std.sub", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(5)}, &ir.Literal{Type: ir.TypeInt, Value: int64(3)}}, record.IntValue(2)},
		{"std.mul", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(4)}, &ir.Literal{Type: ir.TypeInt, Value: int64(3)}}, record.IntValue(12)},
		{"std.div_i", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(7)}, &ir.Literal{Type: ir.TypeInt, Value: int64(2)}}, record.IntValue(3)},
		{"std.div_f", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(7)}, &ir.Literal{Type: ir.TypeInt, Value: int64(2)}}, record.FloatValue(3.5)},
		{"std.mod", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(7)}, &ir.Literal{Type: ir.TypeInt, Value: int64(4)}}, record.IntValue(3)},
		{"std.neg", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(7)}}, record.IntValue(-7)},
		{"std.not", []ir.Expr{&ir.Literal{Type: ir.TypeBool, Value: true}}, record.BoolValue(false)},
		{"std.eq", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(2)}, &ir.Literal{Type: ir.TypeInt, Value: int64(2)}}, record.BoolValue(true)},
		{"std.regex_search", []ir.Expr{&ir.Literal{Type: ir.TypeText, Value: "abc123"}, &ir.Literal{Type: ir.TypeText, Value: "[0-9]+"}}, record.BoolValue(true)},
	} {
		args := make([]ir.CallArg, len(fn.args))
		for i, a := range fn.args {
			args[i] = ir.CallArg{Value: a}
		}
		got, err := eval.EvalScalar(&ir.Call{Func: fn.name, Args: args}, nil)
		if err != nil {
			t.Fatalf("%s err: %v", fn.name, err)
		}
		assertScalarValueEqual(t, got, fn.want)
	}
}

func TestEvalBatchAndFilter_SelectionMaskingAndZeroDivSafety(t *testing.T) {
	colTypes := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeText, Nullable: true},
	}
	cols := []ir.Column{
		{Name: "x", Type: ir.TypeInt},
		{Name: "s", Type: ir.TypeText},
	}
	chunk := mustNewChunk(t, colTypes, 4)
	defer chunk.Close()

	// Row 0: x = 0 (must NOT divide by zero when masked out!)
	// Row 1: x = 2
	// Row 2: x = null
	// Row 3: x = 5
	_ = chunk.AppendRow([]record.Value{record.IntValue(0), record.TextValue("zero")})
	_ = chunk.AppendRow([]record.Value{record.IntValue(2), record.TextValue("two")})
	_ = chunk.AppendRow([]record.Value{record.NullValue(), record.NullValue()})
	_ = chunk.AppendRow([]record.Value{record.IntValue(5), record.TextValue("five")})

	// 1. EvalFilter with short-circuiting predicate: x != 0 && (10 / x > 2)
	pred := compilePipelineExpr(t, cols, `from t | filter (x != 0 && (10 / x > 2))`)
	filterEval, err := eval.NewExprEvaluator(pred, colTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator(pred) err: %v", err)
	}
	sel, err := filterEval.EvalFilter(context.Background(), chunk, nil, nil)
	if err != nil {
		t.Fatalf("EvalFilter err: %v", err)
	}
	// Row 0: 0 != 0 -> false (short-circuit); Row 1: 10/2=5 > 2 -> true; Row 2: NULL -> filtered out; Row 3: 10/5=2 > 2 -> false
	if len(sel) != 1 || sel[0] != 1 {
		t.Fatalf("sel = %v, want [1]", sel)
	}

	// 2. Chunk with active Selection Vector masking out Row 0 (x == 0)!
	if err := chunk.SetSelection([]uint32{1, 2, 3}); err != nil {
		t.Fatalf("SetSelection err: %v", err)
	}
	divExpr := compilePipelineExpr(t, cols, `from t | derive { y = 10 // x }`)
	batchEval, err := eval.NewExprEvaluator(divExpr, colTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator(div) err: %v", err)
	}
	mem := eval.NewMemoryAccount(1<<20, nil)
	outVec, err := batchEval.EvalBatch(context.Background(), chunk, mem, nil)
	if err != nil {
		t.Fatalf("EvalBatch with masked row 0 err: %v", err)
	}
	defer outVec.Close()
	if outVec.Len() != 3 {
		t.Fatalf("outVec.Len() = %d, want 3", outVec.Len())
	}
	assertScalarValueEqual(t, outVec.GetValue(0), record.IntValue(5))
	assertScalarValueEqual(t, outVec.GetValue(1), record.NullValue())
	assertScalarValueEqual(t, outVec.GetValue(2), record.IntValue(2))

	// Zero-row and all-NULL batches
	emptyChunk := mustNewChunk(t, colTypes, 0)
	defer emptyChunk.Close()
	emptyVec, err := batchEval.EvalBatch(context.Background(), emptyChunk, mem, nil)
	if err != nil {
		t.Fatalf("EvalBatch empty chunk err: %v", err)
	}
	emptyVec.Close()
}

func TestEvalBatch_MemoryCapAndCleanupOnError(t *testing.T) {
	colTypes := []eval.ColumnType{{Type: record.TypeText, Nullable: true}}
	cols := []ir.Column{{Name: "s", Type: ir.TypeText}}
	chunk := mustNewChunk(t, colTypes, 8)
	defer chunk.Close()
	longStr := strings.Repeat("a", 256)
	for range 8 {
		_ = chunk.AppendRow([]record.Value{record.TextValue(longStr)})
	}

	expr := compilePipelineExpr(t, cols, `from t | derive { out = f"{s}-{s}" }`)
	ev, err := eval.NewExprEvaluator(expr, colTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator err: %v", err)
	}
	tightMem := eval.NewMemoryAccount(512, nil)
	if vec, err := ev.EvalBatch(
		context.Background(),
		chunk,
		tightMem,
		nil,
	); !errors.Is(
		err,
		eval.ErrMemoryLimitExceeded,
	) {
		if vec != nil {
			vec.Close()
		}
		t.Fatalf("expected ErrMemoryLimitExceeded, got vec=%v err=%v", vec, err)
	}
	if tightMem.Used() != 0 {
		t.Fatalf("memory leak on error: Used() = %d, want 0", tightMem.Used())
	}
}

func TestEval_SafetyRegexDepthAndConstantFolder(t *testing.T) {
	// Invalid regex -> error, never panic
	badRegex := &ir.Binary{
		Op:    token.TokenRegex,
		Left:  &ir.Literal{Type: ir.TypeText, Value: "abc"},
		Right: &ir.Literal{Type: ir.TypeText, Value: "["},
		Type:  ir.TypeBool,
	}
	if _, err := eval.EvalScalar(badRegex, nil); !errors.Is(err, eval.ErrInvalidArgument) {
		t.Fatalf("invalid regex err = %v, want ErrInvalidArgument", err)
	}

	// Huge regex pattern -> error
	hugeRegex := &ir.Binary{
		Op:    token.TokenRegex,
		Left:  &ir.Literal{Type: ir.TypeText, Value: "abc"},
		Right: &ir.Literal{Type: ir.TypeText, Value: strings.Repeat("a", eval.MaxRegexPatternBytes+1)},
		Type:  ir.TypeBool,
	}
	if _, err := eval.EvalScalar(hugeRegex, nil); !errors.Is(err, eval.ErrInvalidArgument) {
		t.Fatalf("huge regex err = %v, want ErrInvalidArgument", err)
	}

	// Deep expression tree > MaxEvalDepth -> ErrEvalDepth
	var deep ir.Expr = &ir.Literal{Type: ir.TypeInt, Value: int64(1)}
	for range eval.MaxEvalDepth + 5 {
		deep = &ir.Unary{Op: token.TokenPlus, Expr: deep, Type: ir.TypeInt}
	}
	if _, err := eval.EvalScalar(deep, nil); !errors.Is(err, eval.ErrEvalDepth) {
		t.Fatalf("deep EvalScalar err = %v, want ErrEvalDepth", err)
	}
	if _, err := eval.NewExprEvaluator(deep, nil, nil); !errors.Is(err, eval.ErrEvalDepth) {
		t.Fatalf("deep NewExprEvaluator err = %v, want ErrEvalDepth", err)
	}

	// FoldConstant: pure const vs col/param/date.now
	pureConst := &ir.Binary{
		Op:    token.TokenPlus,
		Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(10)},
		Right: &ir.Literal{Type: ir.TypeInt, Value: int64(32)},
	}
	val, ok, err := eval.FoldConstant(pureConst)
	if err != nil || !ok {
		t.Fatalf("FoldConstant(10+32) = (%v, %v, %v)", val, ok, err)
	}
	assertScalarValueEqual(t, val, record.IntValue(42))

	for _, nonConst := range []ir.Expr{
		&ir.ColumnRef{Index: 0, Type: ir.TypeInt},
		&ir.Param{Index: 1, Type: ir.TypeInt},
		&ir.Call{Func: "std.date.now", Type: ir.TypeTimestamp},
	} {
		if _, ok, err := eval.FoldConstant(nonConst); ok || err != nil {
			t.Fatalf("FoldConstant(%T) = (%v, %v), want (false, nil)", nonConst, ok, err)
		}
		if _, err := eval.EvalScalar(nonConst, nil); err == nil {
			// Note: date.now with row == nil works for DEFAULT evaluation, while col/param must error!
			if _, isCall := nonConst.(*ir.Call); !isCall {
				t.Fatalf("EvalScalar(%T, nil) expected error", nonConst)
			}
		}
	}
}

func TestExprEvaluator_ConcurrentReuseRace(t *testing.T) {
	colTypes := []eval.ColumnType{
		{Type: record.TypeInt},
		{Type: record.TypeText},
	}
	cols := []ir.Column{
		{Name: "id", Type: ir.TypeInt},
		{Name: "pat", Type: ir.TypeText},
	}
	expr := compilePipelineExpr(t, cols, `from t | filter (id > 0 && pat ~= "^item-[0-9]+$")`)
	ev, err := eval.NewExprEvaluator(expr, colTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator err: %v", err)
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			chunk := mustNewChunk(t, colTypes, 4)
			defer chunk.Close()
			_ = chunk.AppendRow([]record.Value{record.IntValue(int64(id + 1)), record.TextValue("item-123")})
			_ = chunk.AppendRow([]record.Value{record.IntValue(-1), record.TextValue("bad")})
			sel, err := ev.EvalFilter(context.Background(), chunk, nil, nil)
			if err != nil {
				t.Errorf("EvalFilter err: %v", err)
				return
			}
			if len(sel) != 1 || sel[0] != 0 {
				t.Errorf("sel = %v, want [0]", sel)
			}
		}(g)
	}
	wg.Wait()
}

func TestEvalBatch_AllOperatorsCaseTupleFStringAndJSON(t *testing.T) {
	colTypes := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeJSON, Nullable: true},
		{
			Type:     record.TypeStruct,
			Nullable: true,
			StructFields: []eval.ColumnType{
				{Type: record.TypeText, Nullable: true},
				{Type: record.TypeInt, Nullable: true},
			},
		},
	}
	cols := []ir.Column{
		{Name: "i", Type: ir.TypeInt},
		{Name: "f", Type: ir.TypeFloat},
		{Name: "s", Type: ir.TypeText},
		{Name: "b", Type: ir.TypeBool},
		{Name: "j", Type: ir.TypeJSON},
		{
			Name:     "addr",
			Type:     ir.TypeComposite,
			TypeName: "Address",
			Fields: []ir.Column{
				{Name: "city", Type: ir.TypeText, FieldID: 1},
				{Name: "zip", Type: ir.TypeInt, FieldID: 2},
			},
		},
	}

	j0, _ := record.JSONTextValue([]byte(`{"v":10}`))
	j1, _ := record.JSONTextValue([]byte(`{"v":"hi"}`))
	j2, _ := record.JSONTextValue([]byte(`{"v":null}`))
	j3, _ := record.JSONTextValue([]byte(`{"v":{"k":1}}`))

	chunk := mustNewChunk(t, colTypes, 4)
	defer chunk.Close()
	_ = chunk.AppendRow([]record.Value{
		record.IntValue(10), record.FloatValue(2.0), record.TextValue("Alpha"), record.BoolValue(true), j0,
		record.StructValue([]record.Value{record.TextValue("NYC"), record.IntValue(10001)}),
	})
	_ = chunk.AppendRow([]record.Value{
		record.IntValue(0), record.FloatValue(0.0), record.TextValue("Beta"), record.NullValue(), j1,
		record.NullValue(),
	})
	_ = chunk.AppendRow([]record.Value{
		record.NullValue(), record.NullValue(), record.NullValue(), record.BoolValue(false), j2,
		record.StructValue([]record.Value{record.NullValue(), record.IntValue(94107)}),
	})
	_ = chunk.AppendRow([]record.Value{
		record.IntValue(3), record.FloatValue(1.5), record.TextValue("Gamma"), record.BoolValue(true), j3,
		record.StructValue([]record.Value{record.TextValue("SF"), record.NullValue()}),
	})

	mem := eval.NewMemoryAccount(1<<20, nil)
	ctx := context.Background()

	runBatch := func(expr ir.Expr) *eval.Vector {
		t.Helper()
		ev, err := eval.NewExprEvaluator(expr, colTypes, cols)
		if err != nil {
			t.Fatalf("NewExprEvaluator err: %v", err)
		}
		v, err := ev.EvalBatch(ctx, chunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch err: %v", err)
		}
		return v
	}

	// 1. Nested struct path batch (including NULL parent struct)
	vPath := runBatch(compilePipelineExpr(t, cols, `from t | select { addr.city }`))
	assertScalarValueEqual(t, vPath.GetValue(0), record.TextValue("NYC"))
	assertScalarValueEqual(t, vPath.GetValue(1), record.NullValue())
	assertScalarValueEqual(t, vPath.GetValue(2), record.NullValue())
	assertScalarValueEqual(t, vPath.GetValue(3), record.TextValue("SF"))
	vPath.Close()

	// 2. Logical OR & NOT batch + 3VL
	vOr := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = (b || (i == 0)) }`))
	assertScalarValueEqual(t, vOr.GetValue(0), record.BoolValue(true))
	assertScalarValueEqual(t, vOr.GetValue(1), record.BoolValue(true)) // NULL || true == true
	assertScalarValueEqual(t, vOr.GetValue(2), record.NullValue())     // false || NULL == NULL
	assertScalarValueEqual(t, vOr.GetValue(3), record.BoolValue(true))
	vOr.Close()

	vNot := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = !b }`))
	assertScalarValueEqual(t, vNot.GetValue(0), record.BoolValue(false))
	assertScalarValueEqual(t, vNot.GetValue(1), record.NullValue())
	assertScalarValueEqual(t, vNot.GetValue(2), record.BoolValue(true))
	vNot.Close()

	// 3. Coalesce & Case batch
	vCoal := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = coalesce i 99 }`))
	assertScalarValueEqual(t, vCoal.GetValue(0), record.IntValue(10))
	assertScalarValueEqual(t, vCoal.GetValue(2), record.IntValue(99))
	vCoal.Close()

	vCase := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = case [i == 0 => "zero", i > 5 => "big"] }`))
	assertScalarValueEqual(t, vCase.GetValue(0), record.TextValue("big"))
	assertScalarValueEqual(t, vCase.GetValue(1), record.TextValue("zero"))
	assertScalarValueEqual(t, vCase.GetValue(2), record.NullValue())
	assertScalarValueEqual(t, vCase.GetValue(3), record.NullValue())
	vCase.Close()

	// 4. Tuple & RowRef batch
	vTuple := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = { a = i, b = s } }`))
	assertScalarValueEqual(
		t,
		vTuple.GetValue(0),
		record.StructValue([]record.Value{record.IntValue(10), record.TextValue("Alpha")}),
	)
	vTuple.Close()

	vRow := runBatch(&ir.RowRef{Which: "this", Offset: 0, Names: []string{"i", "f"}, Type: ir.TypeTuple})
	assertScalarValueEqual(
		t,
		vRow.GetValue(0),
		record.StructValue([]record.Value{record.IntValue(10), record.FloatValue(2.0)}),
	)
	vRow.Close()

	// 5. FString batch with NULL propagation
	vFStr := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = f"{s}:{i}" }`))
	assertScalarValueEqual(t, vFStr.GetValue(0), record.TextValue("Alpha:10"))
	assertScalarValueEqual(t, vFStr.GetValue(2), record.NullValue())
	vFStr.Close()

	// 6. math unary & text unary batch
	vSqrt := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = math.sqrt i }`))
	assertScalarValueEqual(t, vSqrt.GetValue(1), record.FloatValue(0))
	assertScalarValueEqual(t, vSqrt.GetValue(2), record.NullValue())
	vSqrt.Close()

	vLower := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = text.lower s }`))
	assertScalarValueEqual(t, vLower.GetValue(0), record.TextValue("alpha"))
	assertScalarValueEqual(t, vLower.GetValue(2), record.NullValue())
	vLower.Close()

	// 7. Heterogeneous json.get batch + json.get == "hi"
	vJSON := runBatch(compilePipelineExpr(t, cols, `from t | derive { x = json.get "$.v" j }`))
	if vJSON.Len() != 4 || vJSON.Type() != record.TypeJSON {
		t.Fatalf("heterogeneous json.get vec = (%d, %s), want (4, json)", vJSON.Len(), vJSON.Type())
	}
	assertScalarValueEqual(t, vJSON.GetValue(2), record.NullValue())
	vJSON.Close()

	// 8. EvalBatch with canceled context
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	evCancel, _ := eval.NewExprEvaluator(compilePipelineExpr(t, cols, `from t | derive { x = i + 1 }`), colTypes, nil)
	if _, err := evCancel.EvalBatch(cancelCtx, chunk, mem, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled EvalBatch err = %v, want context.Canceled", err)
	}

	if mem.Used() != 0 {
		t.Fatalf("MemoryAccount leak: Used() = %d, want 0", mem.Used())
	}
}

func TestEval_TemporalFormatsCastsAndEdgeErrors(t *testing.T) {
	ts := time.Date(2026, 7, 8, 13, 5, 9, 123_456_000, time.UTC)
	tsVal, _ := record.TimestampValue(ts.Unix(), uint32(ts.Nanosecond()))
	tmVal, _ := record.TimeValue(13*3600*1e9 + 5*60*1e9 + 9*1e9 + 123_456_000)
	dtVal := record.DateValue(20642) // 2026-07-08
	uVal := record.UUIDValue([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})

	row := eval.SliceRowView{tsVal, tmVal, dtVal, uVal}

	// date.to_text specifiers
	fmtCall := &ir.Call{
		Func: "std.date.to_text",
		Args: []ir.CallArg{
			{
				Value: &ir.Literal{
					Type:  ir.TypeText,
					Value: "%Y/%y/%m/%-m/%b/%B/%d/%-d/%a/%A/%D/%F/%H/%-H/%I/%p/%M/%S/%f/%R/%T/%r/%t/%n/%%",
				},
			},
			{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeTimestamp}},
		},
	}
	got, err := eval.EvalScalar(fmtCall, &eval.EvalContext{Row: row})
	if err != nil {
		t.Fatalf("date.to_text err: %v", err)
	}
	wantFmt := "2026/26/07/7/Jul/July/08/8/Wed/Wednesday/07/08/26/2026-07-08/13/13/01/PM/05/09/123456/13:05/13:05:09/01:05:09 PM/\t/\n/%"
	assertScalarValueEqual(t, got, record.TextValue(wantFmt))

	// date.trunc all units on timestamp & date
	for _, unit := range []string{"year", "quarter", "month", "week", "day", "hour", "minute", "second", "millisecond", "microsecond"} {
		c := &ir.Call{
			Func: "std.date.trunc",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: unit}},
				{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeTimestamp}},
			},
		}
		if _, err := eval.EvalScalar(c, &eval.EvalContext{Row: row}); err != nil {
			t.Fatalf("date.trunc(%s) err: %v", unit, err)
		}
	}
	dateTrunc := &ir.Call{
		Func: "std.date.trunc",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeText, Value: "month"}},
			{Value: &ir.ColumnRef{Index: 2, Type: ir.TypeDate}},
		},
	}
	gotDt, err := eval.EvalScalar(dateTrunc, &eval.EvalContext{Row: row})
	if err != nil {
		t.Fatalf("date.trunc(month, date) err: %v", err)
	}
	if gotDt.Type() != record.TypeDate {
		t.Fatalf("date.trunc(date) type = %s, want date", gotDt.Type())
	}

	// date.diff units on timestamps & time
	for _, unit := range []string{"year", "quarter", "month", "week", "day", "hour", "minute", "second", "millisecond", "microsecond", "nanosecond"} {
		c := &ir.Call{
			Func: "std.date.diff",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: unit}},
				{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeTimestamp}},
				{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeTimestamp}},
			},
		}
		v, err := eval.EvalScalar(c, &eval.EvalContext{Row: row})
		if err != nil {
			t.Fatalf("date.diff(%s) err: %v", unit, err)
		}
		assertScalarValueEqual(t, v, record.IntValue(0))
	}

	// FString formatting across all types (date, time, timestamp, uuid, blob, enum, json, struct)
	fs := &ir.FString{
		Type: ir.TypeText,
		Parts: []ir.FStringPart{
			{Expr: &ir.ColumnRef{Index: 2, Type: ir.TypeDate}},
			{Text: "|"},
			{Expr: &ir.ColumnRef{Index: 1, Type: ir.TypeTime}},
			{Text: "|"},
			{Expr: &ir.ColumnRef{Index: 3, Type: ir.TypeUUID}},
			{Text: "|"},
			{Expr: &ir.BlobLit{Data: []byte{0x0a, 0xff}, Type: ir.TypeBlob}},
			{Text: "|"},
			{Expr: &ir.EnumRef{Value: 5, Type: ir.TypeEnum}},
		},
	}
	fsGot, err := eval.EvalScalar(fs, &eval.EvalContext{Row: row})
	if err != nil {
		t.Fatalf("FString all types err: %v", err)
	}
	if !strings.HasPrefix(fsGot.Text(), "2026-07-08|13:05:09.123456|01020304-0506-0708-090a-0b0c0d0e0f10|0aff|5") {
		t.Fatalf("FString text = %q", fsGot.Text())
	}

	// Additional std.as casts (time, timestamp, uuid, json, float->json, blob->uuid)
	for _, tc := range []struct {
		to string
		v  ir.Expr
	}{
		{"time", &ir.ColumnRef{Index: 0, Type: ir.TypeTimestamp}},
		{"timestamp", &ir.ColumnRef{Index: 2, Type: ir.TypeDate}},
		{"uuid", &ir.Literal{Type: ir.TypeText, Value: "01020304-0506-0708-090a-0b0c0d0e0f10"}},
		{"json", &ir.Literal{Type: ir.TypeText, Value: `{"a":1}`}},
		{"json", &ir.Literal{Type: ir.TypeInt, Value: int64(42)}},
		{"blob", &ir.ColumnRef{Index: 3, Type: ir.TypeUUID}},
		{"text", &ir.ColumnRef{Index: 3, Type: ir.TypeUUID}},
	} {
		c := &ir.Call{
			Func: "std.as",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: tc.to}},
				{Value: tc.v},
			},
		}
		if _, err := eval.EvalScalar(c, &eval.EvalContext{Row: row}); err != nil {
			t.Fatalf("cast to %s err: %v", tc.to, err)
		}
	}

	// FoldConstant error propagation
	if _, ok, err := eval.FoldConstant(
		&ir.Binary{
			Op:    token.TokenIntDiv,
			Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			Right: &ir.Literal{Type: ir.TypeInt, Value: int64(0)},
		},
	); ok ||
		!errors.Is(err, eval.ErrDivisionByZero) {
		t.Fatalf("FoldConstant(1//0) = (%v, %v), want (false, ErrDivisionByZero)", ok, err)
	}
}

func TestEval_CastMatrixAndBatchEdgePaths(t *testing.T) {
	jsInt, _ := record.JSONTextValue([]byte(`7`))
	jsFlt, _ := record.JSONTextValue([]byte(`2.5`))
	jsBool, _ := record.JSONTextValue([]byte(`true`))
	tsVal, _ := record.TimestampValue(1_700_000_000, 500_000_000)

	// Exercise remaining cast paths.
	casts := []struct {
		to   string
		val  record.Value
		want record.Value
	}{
		{"int", record.BoolValue(true), record.IntValue(1)},
		{"int", record.BoolValue(false), record.IntValue(0)},
		{"int", record.EnumValue(9), record.IntValue(9)},
		{"int", jsInt, record.IntValue(7)},
		{"int", jsFlt, record.IntValue(2)},
		{"float", record.BoolValue(true), record.FloatValue(1)},
		{"float", record.TextValue("3.5"), record.FloatValue(3.5)},
		{"float", jsInt, record.FloatValue(7)},
		{"float", jsFlt, record.FloatValue(2.5)},
		{"bool", record.IntValue(5), record.BoolValue(true)},
		{"bool", record.FloatValue(0), record.BoolValue(false)},
		{"bool", jsBool, record.BoolValue(true)},
		{"date", tsVal, record.DateValue(19675)},
		{
			"uuid",
			record.BlobValue([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
			record.UUIDValue([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
		},
		{"json", record.BoolValue(true), jsBool},
		{"json", record.FloatValue(2.5), jsFlt},
	}
	for _, tc := range casts {
		call := &ir.Call{
			Func: "std.as",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: tc.to}},
				{Value: &ir.Param{Index: 1}},
			},
		}
		got, err := eval.EvalScalar(call, &eval.EvalContext{Params: eval.Params{tc.val}})
		if err != nil {
			t.Fatalf("cast(%s -> %s) err: %v", tc.val.Type(), tc.to, err)
		}
		assertScalarValueEqual(t, got, tc.want)
	}

	// Cast error paths
	badCasts := []struct {
		to  string
		val record.Value
	}{
		{"int", record.TextValue("abc")},
		{"int", record.DateValue(1)},
		{"float", record.TextValue("nan_bad")},
		{"float", record.DateValue(1)},
		{"bool", record.TextValue("maybe")},
		{"bool", record.FloatValue(math.NaN())},
		{"bool", record.DateValue(1)},
		{"date", record.IntValue(1)},
		{"time", record.IntValue(1)},
		{"timestamp", record.IntValue(1)},
		{"uuid", record.BlobValue([]byte{1, 2})},
		{"uuid", record.IntValue(1)},
		{"json", record.FloatValue(math.NaN())},
		{"json", record.DateValue(1)},
		{"blob", record.IntValue(1)},
		{"enum", record.IntValue(1 << 20)},
		{"enum", record.TextValue("x")},
	}
	for _, tc := range badCasts {
		call := &ir.Call{
			Func: "std.as",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: tc.to}},
				{Value: &ir.Param{Index: 1}},
			},
		}
		if _, err := eval.EvalScalar(call, &eval.EvalContext{Params: eval.Params{tc.val}}); err == nil {
			t.Fatalf("expected error casting %s to %s", tc.val.Type(), tc.to)
		}
	}

	// Vectorized float arithmetic, regex match, parameter & time diff, EvalFilter
	colTypes := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeText, Nullable: true},
	}
	chunk := mustNewChunk(t, colTypes, 3)
	defer chunk.Close()
	_ = chunk.AppendRow([]record.Value{record.IntValue(4), record.FloatValue(1.5), record.TextValue("foo-42")})
	_ = chunk.AppendRow([]record.Value{record.IntValue(2), record.FloatValue(0.5), record.TextValue("bar")})
	_ = chunk.AppendRow([]record.Value{record.NullValue(), record.NullValue(), record.NullValue()})

	mem := eval.NewMemoryAccount(1<<20, nil)
	ctx := context.Background()

	// Mixed int / float batch arithmetic + OutputType
	divExpr := &ir.Binary{
		Op:    token.TokenSlash,
		Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
		Right: &ir.ColumnRef{Index: 1, Type: ir.TypeFloat},
	}
	evDiv, err := eval.NewExprEvaluator(divExpr, colTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator err: %v", err)
	}
	if evDiv.OutputType().Type != record.TypeFloat {
		t.Fatalf("OutputType = %s, want float", evDiv.OutputType().Type)
	}
	vDiv, err := evDiv.EvalBatch(ctx, chunk, mem, nil)
	if err != nil {
		t.Fatalf("EvalBatch(/) err: %v", err)
	}
	assertScalarValueEqual(t, vDiv.GetValue(1), record.FloatValue(4.0))
	assertScalarValueEqual(t, vDiv.GetValue(2), record.NullValue())
	vDiv.Close()

	// Batch regex & substring match + EvalFilter with Params
	fltExpr := &ir.Binary{
		Op: token.TokenAnd,
		Left: &ir.Binary{
			Op:    token.TokenRegex,
			Left:  &ir.ColumnRef{Index: 2, Type: ir.TypeText},
			Right: &ir.Literal{Type: ir.TypeText, Value: `-\d+$`},
		},
		Right: &ir.Binary{
			Op:    token.TokenGt,
			Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
			Right: &ir.Param{Index: 1, Type: ir.TypeInt},
		},
	}
	evFlt, err := eval.NewExprEvaluator(fltExpr, colTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator(flt) err: %v", err)
	}
	sel, err := evFlt.EvalFilter(ctx, chunk, nil, &eval.EvalContext{
		Params: eval.Params{record.IntValue(2)},
		Mem:    mem,
	})
	if err != nil {
		t.Fatalf("EvalFilter err: %v", err)
	}
	if len(sel) != 1 || sel[0] != 0 {
		t.Fatalf("sel = %v, want [0]", sel)
	}

	// Time diff units
	t1, _ := record.TimeValue(3600 * 1e9)
	t2, _ := record.TimeValue(7265 * 1e9)
	for _, u := range []string{"hour", "minute", "second", "millisecond", "microsecond", "nanosecond"} {
		c := &ir.Call{
			Func: "std.date.diff",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: u}},
				{Value: &ir.Param{Index: 1}},
				{Value: &ir.Param{Index: 2}},
			},
		}
		if _, err := eval.EvalScalar(c, &eval.EvalContext{Params: eval.Params{t1, t2}}); err != nil {
			t.Fatalf("time diff(%s) err: %v", u, err)
		}
	}

	if mem.Used() != 0 {
		t.Fatalf("MemoryAccount leak: Used() = %d, want 0", mem.Used())
	}
}

func TestEval_RegressionBlockingAndMajorCases(t *testing.T) {
	ctx := context.Background()
	mem := eval.NewMemoryAccount(1<<20, nil)
	defer func() {
		if mem.Used() != 0 {
			t.Fatalf("MemoryAccount leak: Used() = %d, want 0", mem.Used())
		}
	}()

	// 1. Empty selection (HasSel == true && Sel == nil) must NOT evaluate physical rows (e.g. 10 / 0).
	t.Run("empty_selection_nil_and_empty_slice", func(t *testing.T) {
		colTypes := []eval.ColumnType{{Type: record.TypeInt, Nullable: true}}
		emptySelChunk := mustNewChunk(t, colTypes, 0)
		defer emptySelChunk.Close()
		_ = emptySelChunk.AppendRow([]record.Value{record.IntValue(0)})
		if err := emptySelChunk.SetSelection(nil); err != nil {
			t.Fatalf("SetSelection(nil) err: %v", err)
		}
		divExpr := &ir.Binary{
			Op:    token.TokenIntDiv,
			Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(10)},
			Right: &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
		}
		evDiv, err := eval.NewExprEvaluator(divExpr, colTypes, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator err: %v", err)
		}
		outEmpty, err := evDiv.EvalBatch(ctx, emptySelChunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch with empty Sel(nil) should not evaluate physical row 0: %v", err)
		}
		if outEmpty.Len() != 0 {
			t.Fatalf("outEmpty.Len() = %d, want 0", outEmpty.Len())
		}
		outEmpty.Close()

		if err := emptySelChunk.SetSelection([]uint32{}); err != nil {
			t.Fatalf("SetSelection([]uint32{}) err: %v", err)
		}
		outEmpty2, err := evDiv.EvalBatch(ctx, emptySelChunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch with empty Sel([]uint32{}) err: %v", err)
		}
		if outEmpty2.Len() != 0 {
			t.Fatalf("outEmpty2.Len() = %d, want 0", outEmpty2.Len())
		}
		outEmpty2.Close()
	})

	textOrIntTypes := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeText, Nullable: true},
	}

	// 2. Heterogeneous batch JSONB serialization preserves TypeText values like "10", "true", "{}", "\x07\x7f" as JSON strings.
	t.Run("hetero_jsonb_text_preservation", func(t *testing.T) {
		heteroChunk := mustNewChunk(t, textOrIntTypes, 5)
		defer heteroChunk.Close()
		_ = heteroChunk.AppendRow([]record.Value{record.IntValue(1), record.TextValue("10")})
		_ = heteroChunk.AppendRow([]record.Value{record.IntValue(0), record.TextValue("true")})
		_ = heteroChunk.AppendRow([]record.Value{record.IntValue(0), record.TextValue("{}")})
		_ = heteroChunk.AppendRow([]record.Value{record.IntValue(0), record.TextValue("\x07\x7f")})
		_ = heteroChunk.AppendRow([]record.Value{record.IntValue(0), record.TextValue("plain")})

		caseHetero := &ir.Case{
			Branches: []ir.CaseBranch{
				{
					Condition: &ir.Binary{
						Op:    token.TokenEq,
						Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
						Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
					},
					Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
				},
				{
					Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
					Value:     &ir.ColumnRef{Index: 1, Type: ir.TypeText},
				},
			},
		}
		evHetero, err := eval.NewExprEvaluator(caseHetero, textOrIntTypes, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator(caseHetero) err: %v", err)
		}
		vHetero, err := evHetero.EvalBatch(ctx, heteroChunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch(caseHetero) err: %v", err)
		}
		defer vHetero.Close()
		if vHetero.Type() != record.TypeJSON {
			t.Fatalf("hetero type = %s, want json", vHetero.Type())
		}
		for r := 1; r <= 4; r++ {
			jsVal := vHetero.GetValue(r)
			res, gerr := eval.EvalScalar(&ir.Call{
				Func: "std.json.get",
				Args: []ir.CallArg{
					{Value: &ir.Literal{Type: ir.TypeText, Value: "$"}},
					{Value: &ir.Param{Index: 1}},
				},
			}, &eval.EvalContext{Params: eval.Params{jsVal}})
			if gerr != nil {
				t.Fatalf("row %d json.get err: %v", r, gerr)
			}
			if res.Type() != record.TypeText {
				t.Fatalf("row %d decoded json type = %s, want text (preserving string)", r, res.Type())
			}
		}
	})

	// 3. Differing TypeStruct shapes and nested NULL placeholder widening in buildVectorFromValues.
	t.Run("differing_struct_shapes_and_null_widening", func(t *testing.T) {
		heteroChunk := mustNewChunk(t, textOrIntTypes, 2)
		defer heteroChunk.Close()
		_ = heteroChunk.AppendRow([]record.Value{record.IntValue(1), record.TextValue("a")})
		_ = heteroChunk.AppendRow([]record.Value{record.IntValue(0), record.TextValue("b")})

		diffStructCase := &ir.Case{
			Branches: []ir.CaseBranch{
				{
					Condition: &ir.Binary{
						Op:    token.TokenEq,
						Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
						Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
					},
					Value: &ir.Tuple{Fields: []ir.TupleField{
						{Name: "a", Value: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
					}},
				},
				{
					Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
					Value: &ir.Tuple{Fields: []ir.TupleField{
						{Name: "a", Value: &ir.Literal{Type: ir.TypeInt, Value: int64(2)}},
						{Name: "b", Value: &ir.Literal{Type: ir.TypeText, Value: "x"}},
					}},
				},
			},
		}
		evDiffStruct, _ := eval.NewExprEvaluator(diffStructCase, textOrIntTypes, nil)
		vDiffStruct, err := evDiffStruct.EvalBatch(ctx, heteroChunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch(differing struct shapes) err: %v", err)
		}
		if vDiffStruct.Type() != record.TypeJSON {
			t.Fatalf("differing struct shapes type = %s, want json", vDiffStruct.Type())
		}
		vDiffStruct.Close()

		nullFieldStructCase := &ir.Case{
			Branches: []ir.CaseBranch{
				{
					Condition: &ir.Binary{
						Op:    token.TokenEq,
						Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
						Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
					},
					Value: &ir.Tuple{Fields: []ir.TupleField{
						{Name: "a", Value: &ir.Literal{Type: ir.TypeNull}},
						{Name: "b", Value: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
					}},
				},
				{
					Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
					Value: &ir.Tuple{Fields: []ir.TupleField{
						{Name: "a", Value: &ir.Literal{Type: ir.TypeText, Value: "hi"}},
						{Name: "b", Value: &ir.Literal{Type: ir.TypeFloat, Value: 2.5}},
					}},
				},
			},
		}
		evNullFieldStruct, _ := eval.NewExprEvaluator(nullFieldStructCase, textOrIntTypes, nil)
		vNullFieldStruct, err := evNullFieldStruct.EvalBatch(ctx, heteroChunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch(struct with NULL placeholder + int->float) err: %v", err)
		}
		if vNullFieldStruct.Type() != record.TypeStruct {
			t.Fatalf("struct type = %s, want struct", vNullFieldStruct.Type())
		}
		vNullFieldStruct.Close()
	})

	// 4. TOAST guards in scalar text.* and jsonGet
	t.Run("toast_guards", func(t *testing.T) {
		toastVal, err := record.ToastValue(record.TypeText, record.ToastPointer{
			FirstPageID: 2, TotalByteLen: 100, ChunkCount: 1, PlainCRC32C: 1,
		})
		if err != nil {
			t.Fatalf("ToastValue err: %v", err)
		}
		for _, fn := range []struct {
			name string
			args []ir.Expr
		}{
			{"std.text.lower", []ir.Expr{&ir.Param{Index: 1}}},
			{"std.text.length", []ir.Expr{&ir.Param{Index: 1}}},
			{"std.text.contains", []ir.Expr{&ir.Literal{Type: ir.TypeText, Value: "a"}, &ir.Param{Index: 1}}},
			{"std.text.extract", []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(1)}, &ir.Literal{Type: ir.TypeInt, Value: int64(1)}, &ir.Param{Index: 1}}},
			{"std.text.replace", []ir.Expr{&ir.Literal{Type: ir.TypeText, Value: "a"}, &ir.Literal{Type: ir.TypeText, Value: "b"}, &ir.Param{Index: 1}}},
			{"std.json.get", []ir.Expr{&ir.Literal{Type: ir.TypeText, Value: "$.a"}, &ir.Param{Index: 1}}},
		} {
			args := make([]ir.CallArg, len(fn.args))
			for i, a := range fn.args {
				args[i] = ir.CallArg{Value: a}
			}
			if _, err := eval.EvalScalar(
				&ir.Call{Func: fn.name, Args: args},
				&eval.EvalContext{Params: eval.Params{toastVal}},
			); !errors.Is(
				err,
				record.ErrInvalidArgument,
			) {
				t.Fatalf("%s on TOAST err = %v, want record.ErrInvalidArgument", fn.name, err)
			}
		}
	})

	// 5. Type inference for null ?? int, coalesce(null, int), case [b => null, true => int]
	t.Run("null_literal_type_inference", func(t *testing.T) {
		nullCoalesce := &ir.Binary{
			Op:    token.TokenCoalesce,
			Left:  &ir.Literal{Type: ir.TypeNull},
			Right: &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
		}
		evNullCoal, _ := eval.NewExprEvaluator(nullCoalesce, textOrIntTypes, nil)
		if evNullCoal.OutputType().Type != record.TypeInt {
			t.Fatalf("null ?? int OutputType = %s, want int", evNullCoal.OutputType().Type)
		}
		nullCase := &ir.Case{
			Branches: []ir.CaseBranch{
				{
					Condition: &ir.Literal{Type: ir.TypeBool, Value: false},
					Value:     &ir.Literal{Type: ir.TypeNull},
				},
				{
					Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
					Value:     &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
				},
			},
		}
		evNullCase, _ := eval.NewExprEvaluator(nullCase, textOrIntTypes, nil)
		if evNullCase.OutputType().Type != record.TypeInt {
			t.Fatalf("case [false=>null, true=>int] OutputType = %s, want int", evNullCase.OutputType().Type)
		}
	})

	// 6. Missing FieldID in schema must error (not silently fall back to fid-1)
	t.Run("missing_field_id_errors", func(t *testing.T) {
		schemaWithNonSeq := []ir.Column{{
			Name: "s",
			Type: ir.TypeComposite,
			Fields: []ir.Column{
				{Name: "x", Type: ir.TypeInt, FieldID: 10},
			},
		}}
		badFieldExpr := &ir.ColumnRef{Index: 0, Path: []int{1}, Type: ir.TypeInt}
		if _, err := eval.EvalScalar(badFieldExpr, &eval.EvalContext{
			Row:    eval.SliceRowView{record.StructValue([]record.Value{record.IntValue(5)})},
			Schema: schemaWithNonSeq,
		}); err == nil {
			t.Fatal("expected error for missing FieldID 1 when schema defines FieldID 10")
		}
	})

	// 7. Invalid UTF-8 in text->text cast, untyped param, date.to_text format
	t.Run("utf8_guards", func(t *testing.T) {
		invalidUTF8 := string([]byte{0xff, 0xfe})
		if _, err := eval.EvalScalar(&ir.Call{
			Func: "std.as",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: "text"}},
				{Value: &ir.Param{Index: 1}},
			},
		}, &eval.EvalContext{Params: eval.Params{record.TextValue(invalidUTF8)}}); !errors.Is(err, record.ErrInvalidUTF8) {
			t.Fatalf("text->text invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
		}
		if _, err := eval.EvalScalar(
			&ir.Param{Index: 1, Type: ir.TypeUnknown},
			&eval.EvalContext{Params: eval.Params{record.TextValue(invalidUTF8)}},
		); !errors.Is(
			err,
			record.ErrInvalidUTF8,
		) {
			t.Fatalf("untyped param invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
		}
		if _, err := eval.EvalScalar(&ir.Call{
			Func: "std.date.to_text",
			Args: []ir.CallArg{
				{Value: &ir.Param{Index: 1}},
				{Value: &ir.Literal{Type: ir.TypeNull}},
			},
		}, &eval.EvalContext{Params: eval.Params{record.TextValue(invalidUTF8)}}); !errors.Is(err, record.ErrInvalidUTF8) {
			t.Fatalf("date.to_text invalid UTF-8 format err = %v, want ErrInvalidUTF8", err)
		}
	})

	// 8. textExtract & dateDiff signed int64 overflow guards
	t.Run("overflow_guards", func(t *testing.T) {
		extRes, err := eval.EvalScalar(&ir.Call{
			Func: "std.text.extract",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(math.MinInt64)}},
				{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(math.MaxInt64)}},
				{Value: &ir.Literal{Type: ir.TypeText, Value: "abc"}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("text.extract MinInt64/MaxInt64 err: %v", err)
		}
		assertScalarValueEqual(t, extRes, record.TextValue(""))

		extSat, err := eval.EvalScalar(&ir.Call{
			Func: "std.text.extract",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(2)}},
				{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(math.MaxInt64)}},
				{Value: &ir.Literal{Type: ir.TypeText, Value: "abcd"}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("text.extract saturation err: %v", err)
		}
		assertScalarValueEqual(t, extSat, record.TextValue("bcd"))

		minTS, _ := record.TimestampValue(math.MinInt64+10, 0)
		maxTS, _ := record.TimestampValue(math.MaxInt64-10, 0)
		for _, unit := range []string{"second", "week", "millisecond", "microsecond"} {
			if _, err := eval.EvalScalar(&ir.Call{
				Func: "std.date.diff",
				Args: []ir.CallArg{
					{Value: &ir.Literal{Type: ir.TypeText, Value: unit}},
					{Value: &ir.Param{Index: 1}},
					{Value: &ir.Param{Index: 2}},
				},
			}, &eval.EvalContext{Params: eval.Params{minTS, maxTS}}); err != nil && !errors.Is(err, eval.ErrOverflow) {
				t.Fatalf("date.diff(%s) unexpected err = %v", unit, err)
			}
		}
		if _, err := eval.EvalScalar(&ir.Call{
			Func: "std.date.diff",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: "second"}},
				{Value: &ir.Param{Index: 1}},
				{Value: &ir.Param{Index: 2}},
			},
		}, &eval.EvalContext{Params: eval.Params{minTS, maxTS}}); !errors.Is(err, eval.ErrOverflow) {
			t.Fatalf("date.diff(second) overflow err = %v, want ErrOverflow", err)
		}
	})

	// 9. Compiled invalid regex errors even when LHS is NULL & enum mismatch in std.in
	t.Run("regex_null_and_in_enum_opts", func(t *testing.T) {
		nullRegex := &ir.Binary{
			Op:    token.TokenRegex,
			Left:  &ir.ColumnRef{Index: 1, Type: ir.TypeText},
			Right: &ir.Literal{Type: ir.TypeText, Value: "["},
		}
		if _, err := eval.EvalScalar(
			nullRegex,
			&eval.EvalContext{Row: eval.SliceRowView{record.IntValue(0), record.NullValue()}},
		); !errors.Is(
			err,
			eval.ErrInvalidArgument,
		) {
			t.Fatalf("null ~= '[' err = %v, want ErrInvalidArgument", err)
		}
		badEnumIn := &ir.Call{
			Func: "std.in",
			Args: []ir.CallArg{
				{Value: &ir.Array{Items: []ir.Expr{&ir.EnumRef{EnumID: 2, Value: 1, Type: ir.TypeEnum}}}},
				{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeEnum, EnumID: 1}},
			},
		}
		if _, err := eval.EvalScalar(
			badEnumIn,
			&eval.EvalContext{Row: eval.SliceRowView{record.EnumValue(1)}},
		); !errors.Is(
			err,
			record.ErrTypeMismatch,
		) {
			t.Fatalf("std.in enum mismatch err = %v, want ErrTypeMismatch", err)
		}
	})

	// 10. Concurrent >=2-goroutine dynamic regex cache compilation + >256 eviction under -race
	t.Run("concurrent_dynamic_regex_eviction", func(t *testing.T) {
		dynRegexExpr := &ir.Binary{
			Op:    token.TokenRegex,
			Left:  &ir.ColumnRef{Index: 1, Type: ir.TypeText},
			Right: &ir.ColumnRef{Index: 0, Type: ir.TypeText},
		}
		dynTypes := []eval.ColumnType{{Type: record.TypeText}, {Type: record.TypeText}}
		dynEval, err := eval.NewExprEvaluator(dynRegexExpr, dynTypes, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator(dynRegex) err: %v", err)
		}
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				c := mustNewChunk(t, dynTypes, 80)
				defer c.Close()
				for k := range 80 {
					pat := "^val-" + string(
						rune('a'+(worker%26)),
					) + "-" + string(
						rune('0'+(k%10)),
					) + "-" + strings.Repeat(
						"x",
						k%12,
					) + "$"
					val := "val-" + string(
						rune('a'+(worker%26)),
					) + "-" + string(
						rune('0'+(k%10)),
					) + "-" + strings.Repeat(
						"x",
						k%12,
					)
					_ = c.AppendRow([]record.Value{record.TextValue(pat), record.TextValue(val)})
				}
				v, err := dynEval.EvalBatch(ctx, c, nil, nil)
				if err != nil {
					t.Errorf("concurrent dynEval.EvalBatch err: %v", err)
					return
				}
				v.Close()
			}(g)
		}
		wg.Wait()
	})
}

func TestEval_ComprehensiveBatchAndScalarPaths(t *testing.T) {
	ctx := context.Background()
	mem := eval.NewMemoryAccount(1<<20, nil)
	defer func() {
		if mem.Used() != 0 {
			t.Fatalf("MemoryAccount leak: Used() = %d, want 0", mem.Used())
		}
	}()

	// 1. ConflictRowView methods & ExcludedRef in EvalBatch
	crv := eval.ConflictRowView{
		Existing: eval.SliceRowView{record.IntValue(10)},
		Excluded: eval.SliceRowView{record.IntValue(20)},
	}
	if crv.NumCols() != 1 || crv.NumExcludedCols() != 1 {
		t.Fatalf("ConflictRowView counts = (%d, %d)", crv.NumCols(), crv.NumExcludedCols())
	}
	if v, err := crv.Col(0); err != nil || v.Int64() != 10 {
		t.Fatalf("crv.Col(0) = (%v, %v)", v, err)
	}
	if v, err := crv.ExcludedCol(0); err != nil || v.Int64() != 20 {
		t.Fatalf("crv.ExcludedCol(0) = (%v, %v)", v, err)
	}
	emptyCRV := eval.ConflictRowView{}
	if emptyCRV.NumCols() != 0 || emptyCRV.NumExcludedCols() != 0 {
		t.Fatalf("empty ConflictRowView counts non-zero")
	}
	if _, err := emptyCRV.Col(0); err == nil {
		t.Fatal("expected error on nil Existing Col")
	}
	if _, err := emptyCRV.ExcludedCol(0); err == nil {
		t.Fatal("expected error on nil Excluded Col")
	}

	colTypes := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeText, Nullable: true},
	}
	chunk := mustNewChunk(t, colTypes, 3)
	defer chunk.Close()
	_ = chunk.AppendRow(
		[]record.Value{record.IntValue(10), record.FloatValue(4.0), record.BoolValue(true), record.TextValue("abc")},
	)
	_ = chunk.AppendRow([]record.Value{record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue()})
	_ = chunk.AppendRow(
		[]record.Value{record.IntValue(-5), record.FloatValue(9.0), record.BoolValue(false), record.TextValue("xyz")},
	)

	runBatchCtx := func(expr ir.Expr, ectx *eval.EvalContext) *eval.Vector {
		t.Helper()
		ev, err := eval.NewExprEvaluator(expr, colTypes, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator(%T) err: %v", expr, err)
		}
		v, err := ev.EvalBatch(ctx, chunk, mem, ectx)
		if err != nil {
			t.Fatalf("EvalBatch(%T) err: %v", expr, err)
		}
		return v
	}

	// 2. IsNull batch (== null and != null)
	vIsNull := runBatchCtx(&ir.IsNull{Expr: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}, Not: false}, nil)
	assertScalarValueEqual(t, vIsNull.GetValue(0), record.BoolValue(false))
	assertScalarValueEqual(t, vIsNull.GetValue(1), record.BoolValue(true))
	vIsNull.Close()

	vNotNull := runBatchCtx(&ir.IsNull{Expr: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}, Not: true}, nil)
	assertScalarValueEqual(t, vNotNull.GetValue(0), record.BoolValue(true))
	assertScalarValueEqual(t, vNotNull.GetValue(1), record.BoolValue(false))
	vNotNull.Close()

	// 3. Unary batch (+, -, std.neg, std.not)
	vPlus := runBatchCtx(&ir.Unary{Op: token.TokenPlus, Expr: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}, nil)
	assertScalarValueEqual(t, vPlus.GetValue(0), record.IntValue(10))
	assertScalarValueEqual(t, vPlus.GetValue(1), record.NullValue())
	vPlus.Close()

	vNeg := runBatchCtx(
		&ir.Call{Func: "std.neg", Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}}},
		nil,
	)
	assertScalarValueEqual(t, vNeg.GetValue(0), record.IntValue(-10))
	assertScalarValueEqual(t, vNeg.GetValue(1), record.NullValue())
	vNeg.Close()

	vNot := runBatchCtx(
		&ir.Call{Func: "std.not", Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}}}},
		nil,
	)
	assertScalarValueEqual(t, vNot.GetValue(0), record.BoolValue(false))
	assertScalarValueEqual(t, vNot.GetValue(1), record.NullValue())
	vNot.Close()

	// 4. Coalesce Call (scalar & batch) including null-leading and all-null
	coalCall := &ir.Call{
		Func: "std.coalesce",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeNull}},
			{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}},
			{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(99)}},
		},
	}
	scCoal, err := eval.EvalScalar(coalCall, &eval.EvalContext{Row: eval.SliceRowView{record.NullValue()}})
	if err != nil {
		t.Fatalf("EvalScalar(std.coalesce) err: %v", err)
	}
	assertScalarValueEqual(t, scCoal, record.IntValue(99))
	vCoalCall := runBatchCtx(coalCall, nil)
	assertScalarValueEqual(t, vCoalCall.GetValue(0), record.IntValue(10))
	assertScalarValueEqual(t, vCoalCall.GetValue(1), record.IntValue(99))
	vCoalCall.Close()

	// 5. CallBatch: std.add, std.eq, std.date.now, std.math.pi, std.prql.version, math.sqrt(float), ExcludedRef
	vAdd := runBatchCtx(&ir.Call{Func: "std.add", Args: []ir.CallArg{
		{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}},
		{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
	}}, nil)
	assertScalarValueEqual(t, vAdd.GetValue(0), record.IntValue(11))
	vAdd.Close()

	vEq := runBatchCtx(&ir.Call{Func: "std.eq", Args: []ir.CallArg{
		{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}},
		{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(10)}},
	}}, nil)
	assertScalarValueEqual(t, vEq.GetValue(0), record.BoolValue(true))
	vEq.Close()

	fixedNow := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	vNow := runBatchCtx(&ir.Call{Func: "std.date.now"}, &eval.EvalContext{Now: fixedNow, HasNow: true})
	wantNow, _ := record.TimestampValue(fixedNow.Unix(), 0)
	assertScalarValueEqual(t, vNow.GetValue(0), wantNow)
	vNow.Close()

	vPi := runBatchCtx(&ir.Call{Func: "std.math.pi"}, nil)
	assertScalarValueEqual(t, vPi.GetValue(0), record.FloatValue(math.Pi))
	vPi.Close()

	vVer := runBatchCtx(&ir.Call{Func: "std.prql.version"}, nil)
	assertScalarValueEqual(t, vVer.GetValue(0), record.TextValue(eval.PRQLVersion))
	vVer.Close()

	vSqrtFlt := runBatchCtx(&ir.Call{Func: "std.math.sqrt", Args: []ir.CallArg{
		{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeFloat}},
	}}, nil)
	assertScalarValueEqual(t, vSqrtFlt.GetValue(0), record.FloatValue(2.0))
	assertScalarValueEqual(t, vSqrtFlt.GetValue(1), record.NullValue())
	vSqrtFlt.Close()

	vExcl := runBatchCtx(&ir.ExcludedRef{Index: 0, Type: ir.TypeInt}, &eval.EvalContext{
		Excluded: eval.SliceRowView{record.IntValue(77)},
	})
	assertScalarValueEqual(t, vExcl.GetValue(0), record.IntValue(77))
	vExcl.Close()

	// 6. Match binary (~ and ~=) batch & scalar NULL/type-mismatch coverage
	vTilde := runBatchCtx(&ir.Binary{
		Op:    token.TokenTilde,
		Left:  &ir.ColumnRef{Index: 3, Type: ir.TypeText},
		Right: &ir.Literal{Type: ir.TypeText, Value: "b"},
	}, nil)
	assertScalarValueEqual(t, vTilde.GetValue(0), record.BoolValue(true))
	assertScalarValueEqual(t, vTilde.GetValue(1), record.NullValue())
	assertScalarValueEqual(t, vTilde.GetValue(2), record.BoolValue(false))
	vTilde.Close()

	if _, err := eval.EvalScalar(&ir.Binary{
		Op:    token.TokenTilde,
		Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
		Right: &ir.Literal{Type: ir.TypeText, Value: "a"},
	}, nil); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("int ~ text err = %v, want ErrTypeMismatch", err)
	}
	gotNullMatch, err := eval.EvalScalar(&ir.Binary{
		Op:    token.TokenTilde,
		Left:  &ir.Literal{Type: ir.TypeText, Value: "abc"},
		Right: &ir.Literal{Type: ir.TypeNull},
	}, nil)
	if err != nil {
		t.Fatalf("text ~ null err: %v", err)
	}
	assertScalarValueEqual(t, gotNullMatch, record.NullValue())

	// 7. Param coercions, parseDateString RFC3339, parseTimestampString variants, mathRound edges
	tsPrm := &ir.Param{Index: 1, Type: ir.TypeTimestamp}
	for _, tsStr := range []string{"2026-09-15T12:00:00Z", "2026-09-15", "2026-09-15 12:00:00"} {
		if _, err := eval.EvalScalar(
			tsPrm,
			&eval.EvalContext{Params: eval.Params{record.TextValue(" " + tsStr + " ")}},
		); err != nil {
			t.Fatalf("coerce timestamp %q err: %v", tsStr, err)
		}
	}
	if _, err := eval.EvalScalar(
		&ir.Param{Index: 1, Type: ir.TypeDate},
		&eval.EvalContext{Params: eval.Params{record.TextValue("2026-09-15T12:00:00Z")}},
	); err != nil {
		t.Fatalf("coerce date RFC3339 err: %v", err)
	}
	if _, err := eval.EvalScalar(
		&ir.Param{Index: 1, Type: ir.TypeTime},
		&eval.EvalContext{Params: eval.Params{record.TextValue(" 12:30:00 ")}},
	); err != nil {
		t.Fatalf("coerce time err: %v", err)
	}
	if _, err := eval.EvalScalar(
		&ir.Param{Index: 1, Type: ir.TypeUUID},
		&eval.EvalContext{Params: eval.Params{record.TextValue("01020304-0506-0708-090a-0b0c0d0e0f10")}},
	); err != nil {
		t.Fatalf("coerce uuid err: %v", err)
	}
	if _, err := eval.EvalScalar(
		&ir.Param{Index: 1, Type: ir.TypeJSON},
		&eval.EvalContext{Params: eval.Params{record.TextValue(`{"a":1}`)}},
	); err != nil {
		t.Fatalf("coerce json err: %v", err)
	}
	if _, err := eval.EvalScalar(tsPrm, &eval.EvalContext{Params: eval.Params{record.DateValue(1)}}); err != nil {
		t.Fatalf("coerce date->timestamp err: %v", err)
	}
	if _, err := eval.EvalScalar(
		&ir.Param{Index: 1, Type: ir.TypeDate},
		&eval.EvalContext{Params: eval.Params{wantNow}},
	); err != nil {
		t.Fatalf("coerce timestamp->date err: %v", err)
	}
	if _, err := eval.EvalScalar(
		&ir.Param{Index: 1, Type: ir.TypeInt},
		&eval.EvalContext{Params: eval.Params{record.BoolValue(true)}},
	); !errors.Is(
		err,
		record.ErrTypeMismatch,
	) {
		t.Fatalf("coerce bool->int err = %v, want ErrTypeMismatch", err)
	}

	// mathRound edge digits (0, -1, 400, -400, NaN)
	for _, tc := range []struct {
		digits int64
		val    float64
		want   float64
	}{
		{0, 2.6, 3},
		{-1, 16, 20},
		{400, 1.25, 1.25},
		{-400, 12345, 0},
		{2, math.NaN(), math.NaN()},
	} {
		c := &ir.Call{
			Func: "std.math.round",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeInt, Value: tc.digits}},
				{Value: &ir.Literal{Type: ir.TypeFloat, Value: tc.val}},
			},
		}
		got, err := eval.EvalScalar(c, nil)
		if err != nil {
			t.Fatalf("math.round(%d, %v) err: %v", tc.digits, tc.val, err)
		}
		assertScalarValueEqual(t, got, record.FloatValue(tc.want))
	}
}

func TestEval_RemainingBranchesAndAllNullChunks(t *testing.T) {
	ctx := context.Background()
	mem := eval.NewMemoryAccount(1<<20, nil)
	defer func() {
		if mem.Used() != 0 {
			t.Fatalf("MemoryAccount leak: Used() = %d, want 0", mem.Used())
		}
	}()

	// All-NULL chunk exercising allNullVector paths in unary, math, text, logical, filter
	nullTypes := []eval.ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeText, Nullable: true},
	}
	nullChunk := mustNewChunk(t, nullTypes, 2)
	defer nullChunk.Close()
	_ = nullChunk.AppendRow(
		[]record.Value{record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue()},
	)
	_ = nullChunk.AppendRow(
		[]record.Value{record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue()},
	)

	for _, e := range []ir.Expr{
		&ir.Unary{Op: token.TokenNot, Expr: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}},
		&ir.Unary{Op: token.TokenMinus, Expr: &ir.ColumnRef{Index: 1, Type: ir.TypeFloat}},
		&ir.Binary{Op: token.TokenAnd, Left: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}, Right: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}},
		&ir.Binary{Op: token.TokenOr, Left: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}, Right: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}},
		&ir.Call{Func: "std.math.sqrt", Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 3, Type: ir.TypeText}}}},
		&ir.Call{Func: "std.text.lower", Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}}},
	} {
		ev, err := eval.NewExprEvaluator(e, nullTypes, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator(%T) err: %v", e, err)
		}
		v, err := ev.EvalBatch(ctx, nullChunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch(allNull %T) err: %v", e, err)
		}
		if v.Len() != 2 || !v.IsNull(0) || !v.IsNull(1) {
			t.Fatalf("allNull vector unexpected: len=%d", v.Len())
		}
		v.Close()
	}

	// Non-null arithmetic & comparison batch branches
	numChunk := mustNewChunk(t, nullTypes, 2)
	defer numChunk.Close()
	_ = numChunk.AppendRow(
		[]record.Value{record.IntValue(7), record.FloatValue(2.5), record.BoolValue(true), record.TextValue("a")},
	)
	_ = numChunk.AppendRow(
		[]record.Value{record.IntValue(3), record.FloatValue(1.5), record.BoolValue(false), record.TextValue("b")},
	)

	for _, op := range []token.Type{
		token.TokenMinus, token.TokenStar, token.TokenPercent, token.TokenPow,
		token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte,
	} {
		ev, _ := eval.NewExprEvaluator(&ir.Binary{
			Op:    op,
			Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
			Right: &ir.Literal{Type: ir.TypeInt, Value: int64(3)},
		}, nullTypes, nil)
		v, err := ev.EvalBatch(ctx, numChunk, mem, nil)
		if err != nil {
			t.Fatalf("int batch op %s err: %v", op, err)
		}
		v.Close()
	}
	for _, op := range []token.Type{token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenPercent, token.TokenLt} {
		ev, _ := eval.NewExprEvaluator(&ir.Binary{
			Op:    op,
			Left:  &ir.ColumnRef{Index: 1, Type: ir.TypeFloat},
			Right: &ir.Literal{Type: ir.TypeFloat, Value: 1.5},
		}, nullTypes, nil)
		v, err := ev.EvalBatch(ctx, numChunk, mem, nil)
		if err != nil {
			t.Fatalf("float batch op %s err: %v", op, err)
		}
		v.Close()
	}

	// EvalFilter errors on non-bool non-null column & nil guards
	evNonBool, _ := eval.NewExprEvaluator(&ir.ColumnRef{Index: 0, Type: ir.TypeInt}, nullTypes, nil)
	if _, err := evNonBool.EvalFilter(ctx, numChunk, nil, nil); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("EvalFilter(int col) err = %v, want ErrTypeMismatch", err)
	}
	var nilEv *eval.ExprEvaluator
	if _, err := nilEv.EvalBatch(ctx, numChunk, mem, nil); err == nil {
		t.Fatal("nil evaluator EvalBatch expected error")
	}
	if _, err := nilEv.EvalFilter(ctx, numChunk, nil, nil); err == nil {
		t.Fatal("nil evaluator EvalFilter expected error")
	}
	if _, err := evNonBool.EvalBatch(ctx, nil, mem, nil); err == nil {
		t.Fatal("nil chunk EvalBatch expected error")
	}
	if _, err := evNonBool.EvalFilter(ctx, nil, nil, nil); err == nil {
		t.Fatal("nil chunk EvalFilter expected error")
	}
	if !nilEv.OutputType().Equal(eval.ColumnType{}) {
		t.Fatal("nil evaluator OutputType expected empty")
	}

	// evalLiteral variants & formatValueText(Struct/JSON) & dateToText(Time)
	u := [16]byte{1, 2, 3}
	for _, lit := range []*ir.Literal{
		{Type: ir.TypeInt, Value: int(5)},
		{Type: ir.TypeInt, Value: int32(6)},
		{Type: ir.TypeFloat, Value: float32(1.5)},
		{Type: ir.TypeFloat, Value: int64(2)},
		{Type: ir.TypeFloat, Value: int(3)},
		{Type: ir.TypeBlob, Value: []byte{1, 2}},
		{Type: ir.TypeBlob, Value: "ab"},
		{Type: ir.TypeDate, Value: int32(10)},
		{Type: ir.TypeDate, Value: int64(11)},
		{Type: ir.TypeTime, Value: int64(1000)},
		{Type: ir.TypeUUID, Value: u},
		{Type: ir.TypeEnum, Value: int16(4)},
		{Type: ir.TypeEnum, Value: int64(5)},
		{Type: ir.TypeJSON, Value: []byte(`{"x":1}`)},
		{Type: ir.TypeUnknown, Value: int64(9)},
	} {
		if _, err := eval.EvalScalar(lit, nil); err != nil {
			t.Fatalf("EvalScalar(%+v) err: %v", lit, err)
		}
	}

	jsVal, _ := record.JSONTextValue([]byte(`{"k":1}`))
	stVal := record.StructValue([]record.Value{record.NullValue(), record.IntValue(42)})
	fsMixed := &ir.FString{
		Type: ir.TypeText,
		Parts: []ir.FStringPart{
			{Expr: &ir.Param{Index: 1}},
			{Text: "|"},
			{Expr: &ir.Param{Index: 2}},
		},
	}
	fsGot, err := eval.EvalScalar(fsMixed, &eval.EvalContext{Params: eval.Params{jsVal, stVal}})
	if err != nil {
		t.Fatalf("FString(json+struct) err: %v", err)
	}
	if !strings.Contains(fsGot.Text(), "{null, 42}") {
		t.Fatalf("FString(struct) = %q", fsGot.Text())
	}

	// date.to_text on TypeTime and bad formats
	tmVal, _ := record.TimeValue(3661_000_000_000)
	tFmt, err := eval.EvalScalar(&ir.Call{
		Func: "std.date.to_text",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeText, Value: "%T"}},
			{Value: &ir.Param{Index: 1}},
		},
	}, &eval.EvalContext{Params: eval.Params{tmVal}})
	if err != nil || tFmt.Text() != "01:01:01" {
		t.Fatalf("date.to_text(time) = (%v, %v)", tFmt, err)
	}
	for _, badFmt := range []string{"%", "%-", "%-z", "%q"} {
		if _, err := eval.EvalScalar(&ir.Call{
			Func: "std.date.to_text",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: badFmt}},
				{Value: &ir.Param{Index: 1}},
			},
		}, &eval.EvalContext{Params: eval.Params{tmVal}}); err == nil {
			t.Fatalf("expected error for bad date format %q", badFmt)
		}
	}

	// json.get on TypeText and error cases
	jTxt, err := eval.EvalScalar(&ir.Call{
		Func: "std.json.get",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeText, Value: "$.a"}},
			{Value: &ir.Literal{Type: ir.TypeText, Value: `{"a":123}`}},
		},
	}, nil)
	if err != nil || jTxt.Int64() != 123 {
		t.Fatalf("json.get on text = (%v, %v)", jTxt, err)
	}
	if _, err := eval.EvalScalar(&ir.Call{
		Func: "std.json.get",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeText, Value: "$.a"}},
			{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
		},
	}, nil); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("json.get(int) err = %v, want ErrTypeMismatch", err)
	}
}

func TestEval_DateToastEmptyStructAndEnumMetadata(t *testing.T) {
	ctx := context.Background()
	mem := eval.NewMemoryAccount(1<<20, nil)
	defer func() {
		if mem.Used() != 0 {
			t.Fatalf("MemoryAccount leak: Used() = %d, want 0", mem.Used())
		}
	}()

	// 1. Empty / all-NULL batches with empty StructFields expressions (ExcludedRef{TypeComposite}, Param{TypeComposite}, Tuple wrapping empty composite, Case all-NULL).
	t.Run("empty_struct_fields_fallback", func(t *testing.T) {
		baseTypes := []eval.ColumnType{{Type: record.TypeInt, Nullable: true}}
		emptyChunk := mustNewChunk(t, baseTypes, 0)
		defer emptyChunk.Close()

		allNullChunk := mustNewChunk(t, baseTypes, 2)
		defer allNullChunk.Close()
		_ = allNullChunk.AppendRow([]record.Value{record.NullValue()})
		_ = allNullChunk.AppendRow([]record.Value{record.NullValue()})

		exclComp := &ir.ExcludedRef{Index: 0, Type: ir.TypeComposite}
		paramComp := &ir.Param{Index: 1, Type: ir.TypeComposite}
		tupleEmptyComp := &ir.Tuple{
			Type: ir.TypeTuple,
			Fields: []ir.TupleField{
				{Name: "nested", Value: exclComp},
			},
		}
		caseAllNull := &ir.Case{
			Branches: []ir.CaseBranch{
				{Condition: &ir.Literal{Type: ir.TypeBool, Value: false}, Value: exclComp},
				{Condition: &ir.Literal{Type: ir.TypeBool, Value: true}, Value: &ir.Literal{Type: ir.TypeNull}},
			},
		}

		for _, expr := range []ir.Expr{exclComp, paramComp, tupleEmptyComp, caseAllNull} {
			ev, err := eval.NewExprEvaluator(expr, baseTypes, nil)
			if err != nil {
				t.Fatalf("NewExprEvaluator(%T) err: %v", expr, err)
			}
			v, err := ev.EvalBatch(ctx, emptyChunk, mem, &eval.EvalContext{
				Excluded: eval.SliceRowView{record.NullValue()},
				Params:   eval.Params{record.NullValue()},
			})
			if err != nil {
				t.Fatalf("EvalBatch(emptyChunk, %T) err: %v", expr, err)
			}
			v.Close()
		}

		// All-NULL rows with Case over ExcludedRef{TypeComposite} and Param{TypeComposite}
		for _, expr := range []ir.Expr{exclComp, paramComp, caseAllNull} {
			ev, err := eval.NewExprEvaluator(expr, baseTypes, nil)
			if err != nil {
				t.Fatalf("NewExprEvaluator(%T) err: %v", expr, err)
			}
			v, err := ev.EvalBatch(ctx, allNullChunk, mem, &eval.EvalContext{
				Excluded: eval.SliceRowView{record.NullValue()},
				Params:   eval.Params{record.NullValue()},
			})
			if err != nil {
				t.Fatalf("EvalBatch(allNullChunk, %T) err: %v", expr, err)
			}
			if v.Len() != 2 || !v.IsNull(0) || !v.IsNull(1) {
				t.Fatalf("allNull result = (%d, %v)", v.Len(), v.IsNull(0))
			}
			v.Close()
		}
	})

	// 2. EnumID preservation across Case/Coalesce and mismatch handling in combineColumnTypes.
	t.Run("enum_id_preservation_and_mismatch", func(t *testing.T) {
		enumTypes := []eval.ColumnType{
			{Type: record.TypeEnum, Nullable: true, EnumID: 7},
			{Type: record.TypeEnum, Nullable: true, EnumID: 9},
		}
		chunk := mustNewChunk(t, enumTypes, 2)
		defer chunk.Close()
		_ = chunk.AppendRow([]record.Value{record.NullValue(), record.EnumValue(1)})
		_ = chunk.AppendRow([]record.Value{record.EnumValue(2), record.EnumValue(3)})

		coalEnum := &ir.Binary{
			Op:    token.TokenCoalesce,
			Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeEnum, EnumID: 7},
			Right: &ir.EnumRef{EnumID: 7, Value: 42, Type: ir.TypeEnum},
		}
		evCoal, err := eval.NewExprEvaluator(coalEnum, enumTypes, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator(coalEnum) err: %v", err)
		}
		if evCoal.OutputType().EnumID != 7 {
			t.Fatalf("OutputType().EnumID = %d, want 7", evCoal.OutputType().EnumID)
		}
		vCoal, err := evCoal.EvalBatch(ctx, chunk, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch(coalEnum) err: %v", err)
		}
		if vCoal.ColumnType().EnumID != 7 {
			vCoal.Close()
			t.Fatalf("vCoal.ColumnType().EnumID = %d, want 7", vCoal.ColumnType().EnumID)
		}
		vCoal.Close()

		// Mismatched EnumIDs (7 vs 9) in Case must not report EnumID 7 as unified output type.
		mismatchCase := &ir.Case{
			Branches: []ir.CaseBranch{
				{
					Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
					Value:     &ir.ColumnRef{Index: 0, Type: ir.TypeEnum, EnumID: 7},
				},
				{
					Condition: &ir.Literal{Type: ir.TypeBool, Value: false},
					Value:     &ir.ColumnRef{Index: 1, Type: ir.TypeEnum, EnumID: 9},
				},
			},
		}
		evMis, _ := eval.NewExprEvaluator(mismatchCase, enumTypes, nil)
		if evMis.OutputType().Type == record.TypeEnum {
			t.Fatalf("mismatched enum Case OutputType = %+v, expected non-TypeEnum fallback", evMis.OutputType())
		}
	})

	// 3. Invalid UTF-8 path in json.get (via ColumnRef bypassing Param validation)
	t.Run("json_get_invalid_utf8_path", func(t *testing.T) {
		badPath := string([]byte{0xff, 0xfe})
		if _, err := eval.EvalScalar(&ir.Call{
			Func: "std.json.get",
			Args: []ir.CallArg{
				{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeText}},
				{Value: &ir.Literal{Type: ir.TypeJSON, Value: `{"a":1}`}},
			},
		}, &eval.EvalContext{Row: eval.SliceRowView{record.TextValue(badPath)}}); !errors.Is(err, record.ErrInvalidUTF8) {
			t.Fatalf("json.get invalid UTF-8 path err = %v, want ErrInvalidUTF8", err)
		}
	})
}

func mustNewChunk(t *testing.T, types []eval.ColumnType, cap int) *eval.Chunk {
	t.Helper()
	c, err := eval.NewChunk(types, cap, nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	return c
}

func TestEvalBatch_LogicalBinaryShortCircuitAnd3VL(t *testing.T) {
	ctx := context.Background()
	mem := eval.NewMemoryAccount(1<<20, nil)
	schema := []eval.ColumnType{
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeInt, Nullable: true},
	}

	bVal := func(v *bool) record.Value {
		if v == nil {
			return record.NullValue()
		}
		return record.BoolValue(*v)
	}
	ptrB := func(b bool) *bool { return &b }
	T, F := ptrB(true), ptrB(false)

	type ttCase struct {
		l, r    *bool
		wantAnd *bool
		wantOr  *bool
	}
	cases := []ttCase{
		{T, T, T, T},
		{T, F, F, T},
		{T, nil, nil, T},
		{F, T, F, T},
		{F, F, F, F},
		{F, nil, F, nil},
		{nil, T, nil, T},
		{nil, F, F, nil},
		{nil, nil, nil, nil},
	}

	ch := mustNewChunk(t, schema, len(cases))
	defer ch.Close()
	for _, tc := range cases {
		if err := ch.AppendRow([]record.Value{bVal(tc.l), bVal(tc.r), record.IntValue(1)}); err != nil {
			t.Fatalf("AppendRow: %v", err)
		}
	}

	colL := &ir.ColumnRef{Index: 0, Type: ir.TypeBool}
	colR := &ir.ColumnRef{Index: 1, Type: ir.TypeBool}
	colDiv := &ir.ColumnRef{Index: 2, Type: ir.TypeInt}

	checkBoolVec := func(name string, op token.Type, tcIdx int, want *bool, vec *eval.Vector) {
		t.Helper()
		if want == nil {
			if !vec.IsNull(tcIdx) {
				t.Fatalf("%s[%d] (%v): got %v, want NULL", name, tcIdx, op, vec.GetValue(tcIdx))
			}
			return
		}
		if vec.IsNull(tcIdx) || vec.Bools()[tcIdx] != *want {
			t.Fatalf("%s[%d] (%v): got %v, want %v", name, tcIdx, op, vec.GetValue(tcIdx), *want)
		}
	}

	for _, op := range []token.Type{token.TokenAnd, token.TokenOr} {
		ev, err := eval.NewExprEvaluator(&ir.Binary{Op: op, Left: colL, Right: colR}, schema, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator(%v): %v", op, err)
		}
		vec, err := ev.EvalBatch(ctx, ch, mem, nil)
		if err != nil {
			t.Fatalf("EvalBatch(%v): %v", op, err)
		}
		for i, tc := range cases {
			want := tc.wantAnd
			if op == token.TokenOr {
				want = tc.wantOr
			}
			checkBoolVec("3VL", op, i, want, vec)
		}
		vec.Close()
	}

	// Short-circuit skipping RHS errors: (1 / colDiv) == 0 fails if evaluated when colDiv == 0.
	rhsDiv := &ir.Binary{
		Op: token.TokenEq,
		Left: &ir.Binary{
			Op:    token.TokenSlash,
			Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			Right: colDiv,
		},
		Right: &ir.Literal{Type: ir.TypeFloat, Value: 1.0},
	}

	for _, scCase := range []struct {
		name string
		op   token.Type
		lhs  record.Value
		want bool
	}{
		{"all_false_and", token.TokenAnd, record.BoolValue(false), false},
		{"all_true_or", token.TokenOr, record.BoolValue(true), true},
	} {
		scChunk := mustNewChunk(t, schema, 2)
		for range 2 {
			if err := scChunk.AppendRow([]record.Value{
				scCase.lhs,
				record.NullValue(),
				record.IntValue(0),
			}); err != nil {
				scChunk.Close()
				t.Fatalf("AppendRow: %v", err)
			}
		}
		ev, err := eval.NewExprEvaluator(&ir.Binary{Op: scCase.op, Left: colL, Right: rhsDiv}, schema, nil)
		if err != nil {
			scChunk.Close()
			t.Fatalf("NewExprEvaluator(%s): %v", scCase.name, err)
		}
		vec, err := ev.EvalBatch(ctx, scChunk, mem, nil)
		scChunk.Close()
		if err != nil {
			t.Fatalf("EvalBatch(%s) unexpected error: %v", scCase.name, err)
		}
		for i := range vec.Len() {
			if vec.IsNull(i) || vec.Bools()[i] != scCase.want {
				vec.Close()
				t.Fatalf("%s[%d] = %v, want %v", scCase.name, i, vec.GetValue(i), scCase.want)
			}
		}
		vec.Close()
	}

	// Partial short-circuit chunk: row 0 short-circuits with colDiv=0, row 1 evaluates RHS with colDiv=1.
	partChunk := mustNewChunk(t, schema, 3)
	defer partChunk.Close()
	if err := partChunk.AppendRow([]record.Value{
		record.BoolValue(false),
		record.NullValue(),
		record.IntValue(0),
	}); err != nil {
		t.Fatalf("AppendRow 0: %v", err)
	}
	if err := partChunk.AppendRow([]record.Value{
		record.BoolValue(true),
		record.NullValue(),
		record.IntValue(1),
	}); err != nil {
		t.Fatalf("AppendRow 1: %v", err)
	}
	partChunk.HasSel = true
	partChunk.Sel = []uint32{1, 0}

	evPart, err := eval.NewExprEvaluator(&ir.Binary{Op: token.TokenAnd, Left: colL, Right: rhsDiv}, schema, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator(part): %v", err)
	}
	vPart, err := evPart.EvalBatch(ctx, partChunk, mem, nil)
	if err != nil {
		t.Fatalf("EvalBatch(part): %v", err)
	}
	defer vPart.Close()
	if vPart.IsNull(0) || !vPart.Bools()[0] {
		t.Fatalf("part[0] = %v, want true (1/1 == 1.0)", vPart.GetValue(0))
	}
	if vPart.IsNull(1) || vPart.Bools()[1] {
		t.Fatalf("part[1] = %v, want false", vPart.GetValue(1))
	}
}

func TestEvalCompiledInSet_BatchAndFilterParity(t *testing.T) {
	ctx := context.Background()
	mem := eval.NewMemoryAccount(1<<20, nil)
	u1 := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	u2 := [16]byte{9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9}
	tm1, _ := record.TimeValue(3600 * 1e9)
	tm2, _ := record.TimeValue(7200 * 1e9)
	ts1, _ := record.TimestampValue(1700000000, 500)
	ts2, _ := record.TimestampValue(1700000100, 999)
	jsonRaw, err := record.JSONTextValue([]byte(`{"k":"bravo"}`))
	if err != nil {
		t.Fatalf("JSONTextValue: %v", err)
	}

	schema := []eval.ColumnType{
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeBlob, Nullable: true},
		{Type: record.TypeDate, Nullable: true},
		{Type: record.TypeTime, Nullable: true},
		{Type: record.TypeTimestamp, Nullable: true},
		{Type: record.TypeUUID, Nullable: true},
		{Type: record.TypeEnum, Nullable: true, EnumID: 3},
		{Type: record.TypeJSON, Nullable: true},
	}

	ch := mustNewChunk(t, schema, 3)
	defer ch.Close()
	// Row 0: hits across all 10 IN types.
	if err := ch.AppendRow([]record.Value{
		record.BoolValue(true),
		record.IntValue(10),
		record.FloatValue(2.5),
		record.TextValue("alpha"),
		record.BlobValue([]byte{0x01, 0x02}),
		record.DateValue(100),
		tm1,
		ts1,
		record.UUIDValue(u1),
		record.EnumValue(4),
		jsonRaw,
	}); err != nil {
		t.Fatalf("AppendRow 0: %v", err)
	}
	// Row 1: misses (including NaN for float!).
	if err := ch.AppendRow([]record.Value{
		record.BoolValue(false),
		record.IntValue(99),
		record.FloatValue(math.NaN()),
		record.TextValue("omega"),
		record.BlobValue([]byte{0xff}),
		record.DateValue(200),
		tm2,
		ts2,
		record.UUIDValue(u2),
		record.EnumValue(8),
		jsonRaw,
	}); err != nil {
		t.Fatalf("AppendRow 1: %v", err)
	}
	// Row 2: all NULLs.
	nullRow := make([]record.Value, len(schema))
	for i := range nullRow {
		nullRow[i] = record.NullValue()
	}
	if err := ch.AppendRow(nullRow); err != nil {
		t.Fatalf("AppendRow 2: %v", err)
	}

	type inCase struct {
		name     string
		colIdx   int
		colType  ir.Type
		needle   ir.Expr
		arrElems []ir.Expr
		row1Want *bool
	}
	fPtr := func(b bool) *bool { return &b }
	arr := func(elems ...ir.Expr) *ir.Array { return &ir.Array{Items: elems} }

	inCases := []inCase{
		{
			name:     "bool",
			colIdx:   0,
			colType:  ir.TypeBool,
			arrElems: []ir.Expr{&ir.Literal{Type: ir.TypeBool, Value: true}},
			row1Want: fPtr(false),
		},
		{
			name:     "int",
			colIdx:   1,
			colType:  ir.TypeInt,
			arrElems: []ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(10)}},
			row1Want: fPtr(false),
		},
		{
			name:   "int_computed_with_null_set",
			colIdx: 1,
			needle: &ir.Binary{
				Op:    token.TokenPlus,
				Left:  &ir.ColumnRef{Index: 1, Type: ir.TypeInt},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(0)},
			},
			arrElems: []ir.Expr{
				&ir.Literal{Type: ir.TypeInt, Value: int64(10)},
				&ir.Literal{Type: ir.TypeNull},
			},
			row1Want: nil,
		},
		{
			name:    "float_nan_miss",
			colIdx:  2,
			colType: ir.TypeFloat,
			arrElems: []ir.Expr{
				&ir.Literal{Type: ir.TypeFloat, Value: 2.5},
				&ir.Literal{Type: ir.TypeFloat, Value: 3.0},
			},
			row1Want: fPtr(false),
		},
		{
			name:     "text",
			colIdx:   3,
			colType:  ir.TypeText,
			arrElems: []ir.Expr{&ir.Literal{Type: ir.TypeText, Value: "alpha"}},
			row1Want: fPtr(false),
		},
		{
			name:     "blob",
			colIdx:   4,
			colType:  ir.TypeBlob,
			arrElems: []ir.Expr{&ir.Literal{Type: ir.TypeBlob, Value: []byte{0x01, 0x02}}},
			row1Want: fPtr(false),
		},
		{
			name:     "date",
			colIdx:   5,
			colType:  ir.TypeDate,
			arrElems: []ir.Expr{&ir.Literal{Type: ir.TypeDate, Value: "1970-04-11"}},
			row1Want: fPtr(false),
		},
		{
			name:     "time",
			colIdx:   6,
			colType:  ir.TypeTime,
			arrElems: []ir.Expr{&ir.Literal{Type: ir.TypeTime, Value: "01:00:00"}},
			row1Want: fPtr(false),
		},
		{
			name:     "timestamp",
			colIdx:   7,
			colType:  ir.TypeTimestamp,
			arrElems: []ir.Expr{&ir.Literal{Type: ir.TypeTimestamp, Value: "2023-11-14T22:13:20.000000500Z"}},
			row1Want: fPtr(false),
		},
		{
			name:    "uuid",
			colIdx:  8,
			colType: ir.TypeUUID,
			arrElems: []ir.Expr{
				&ir.Literal{Type: ir.TypeUUID, Value: "01020304-0506-0708-090a-0b0c0d0e0f10"},
			},
			row1Want: fPtr(false),
		},
		{
			name:    "enum",
			colIdx:  9,
			colType: ir.TypeEnum,
			needle:  &ir.ColumnRef{Index: 9, Type: ir.TypeEnum, EnumID: 3},
			arrElems: []ir.Expr{
				&ir.EnumRef{EnumID: 3, Member: "a", Value: 4, Type: ir.TypeEnum},
			},
			row1Want: fPtr(false),
		},
	}

	for _, tc := range inCases {
		t.Run(tc.name, func(t *testing.T) {
			needle := tc.needle
			if needle == nil {
				needle = &ir.ColumnRef{Index: tc.colIdx, Type: tc.colType}
			}
			call := &ir.Call{
				Func: "std.in",
				Args: []ir.CallArg{
					{Value: arr(tc.arrElems...)},
					{Value: needle},
				},
			}
			ev, err := eval.NewExprEvaluator(call, schema, nil)
			if err != nil {
				t.Fatalf("NewExprEvaluator(%s): %v", tc.name, err)
			}

			// Verify both un-selected and non-identity HasSel chunks match across EvalBatch and EvalFilter.
			for _, useSel := range []bool{false, true} {
				var hitLog, missLog, nullLog int
				if useSel {
					ch.HasSel = true
					ch.Sel = []uint32{2, 0, 1}
					nullLog, hitLog, missLog = 0, 1, 2
				} else {
					ch.HasSel = false
					ch.Sel = nil
					hitLog, missLog, nullLog = 0, 1, 2
				}
				vec, err := ev.EvalBatch(ctx, ch, mem, nil)
				if err != nil {
					t.Fatalf("EvalBatch(%s, sel=%v): %v", tc.name, useSel, err)
				}
				if vec.IsNull(hitLog) || !vec.Bools()[hitLog] {
					got := vec.GetValue(hitLog)
					vec.Close()
					t.Fatalf("%s hit row = %v, want true", tc.name, got)
				}
				if tc.row1Want == nil {
					if !vec.IsNull(missLog) {
						got := vec.GetValue(missLog)
						vec.Close()
						t.Fatalf("%s miss row = %v, want NULL", tc.name, got)
					}
				} else if vec.IsNull(missLog) || vec.Bools()[missLog] != *tc.row1Want {
					got := vec.GetValue(missLog)
					vec.Close()
					t.Fatalf("%s miss row = %v, want %v", tc.name, got, *tc.row1Want)
				}
				if !vec.IsNull(nullLog) {
					got := vec.GetValue(nullLog)
					vec.Close()
					t.Fatalf("%s null row = %v, want NULL", tc.name, got)
				}
				vec.Close()

				selOut, err := ev.EvalFilter(ctx, ch, nil, nil)
				if err != nil {
					t.Fatalf("EvalFilter(%s, sel=%v): %v", tc.name, useSel, err)
				}
				if len(selOut) != 1 || selOut[0] != 0 {
					t.Fatalf("EvalFilter(%s, sel=%v) = %v, want [0]", tc.name, useSel, selOut)
				}
			}
		})
	}

	// Verify text ordering (<) and json.get param comparison with nil and populated EvalContext.
	ch.HasSel = false
	ch.Sel = nil
	txtLt := &ir.Binary{
		Op:    token.TokenLt,
		Left:  &ir.ColumnRef{Index: 3, Type: ir.TypeText},
		Right: &ir.Literal{Type: ir.TypeText, Value: "charlie"},
	}
	evTxt, err := eval.NewExprEvaluator(txtLt, schema, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator(txtLt): %v", err)
	}
	selTxt, err := evTxt.EvalFilter(ctx, ch, nil, nil)
	if err != nil || len(selTxt) != 1 || selTxt[0] != 0 {
		t.Fatalf("EvalFilter(txtLt) = (%v, %v), want ([0], nil)", selTxt, err)
	}

	jsonCmp := &ir.Binary{
		Op: token.TokenLt,
		Left: &ir.Call{
			Func: "std.json.get",
			Args: []ir.CallArg{
				{Value: &ir.Literal{Type: ir.TypeText, Value: "$.k"}},
				{Value: &ir.ColumnRef{Index: 10, Type: ir.TypeJSON}},
			},
		},
		Right: &ir.Param{Index: 1},
	}
	evJSON, err := eval.NewExprEvaluator(jsonCmp, schema, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator(jsonCmp): %v", err)
	}
	vecJSON, err := evJSON.EvalBatch(ctx, ch, mem, &eval.EvalContext{
		Params: eval.Params{record.TextValue("charlie")},
	})
	if err != nil {
		t.Fatalf("EvalBatch(jsonCmp): %v", err)
	}
	defer vecJSON.Close()
	if vecJSON.IsNull(0) || !vecJSON.Bools()[0] || !vecJSON.IsNull(2) {
		t.Fatalf("jsonCmp rows = [%v, %v]", vecJSON.GetValue(0), vecJSON.GetValue(2))
	}
	if _, err := evJSON.EvalBatch(ctx, ch, mem, nil); err == nil {
		t.Fatal("jsonCmp nil ectx expected error, got nil")
	}
}
