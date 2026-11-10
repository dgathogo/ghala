package exec

import (
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

func TestEvalExpressions(t *testing.T) {
	tuple := &Tuple{
		Values: []any{int64(10), 20.5, true, int64(2), "Paris"},
	}
	ctx := &EvalContext{
		Tuple:  tuple,
		Params: []any{int64(99), "param_val"},
	}

	id := &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}
	price := &prql.ColumnRef{Index: 1, Name: "price", Type: prql.TypeFloat}
	active := &prql.ColumnRef{Index: 2, Name: "active", Type: prql.TypeBool}
	discount := &prql.ColumnRef{Index: 3, Name: "discount", Type: prql.TypeInt}
	city := &prql.ColumnRef{Index: 4, Name: "location.city", Type: prql.TypeText}

	// 1. Params
	val, err := Eval(&prql.Param{Index: 1}, ctx)
	if err != nil || val != int64(99) {
		t.Errorf("param 1 failed: %v, err: %v", val, err)
	}
	_, err = Eval(&prql.Param{Index: 5}, ctx)
	if err == nil {
		t.Error("expected error for param out of range")
	}

	// 2. Dotted field access (a flattened column)
	val, err = Eval(city, ctx)
	if err != nil || val != "Paris" {
		t.Errorf("dotted field access failed: %v, err: %v", val, err)
	}

	// 3. Unary minus and not
	val, err = Eval(&prql.Unary{Op: token.TokenMinus, Expr: id}, ctx)
	if err != nil || val != int64(-10) {
		t.Errorf("unary minus int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Unary{Op: token.TokenMinus, Expr: price}, ctx)
	if err != nil || val != -20.5 {
		t.Errorf("unary minus float failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Unary{Op: token.TokenNot, Expr: active}, ctx)
	if err != nil || val != false {
		t.Errorf("unary not failed: %v, err: %v", val, err)
	}

	// 4. Binary math: +, -, *, /
	val, err = Eval(&prql.Binary{Left: id, Op: token.TokenPlus, Right: discount}, ctx)
	if err != nil || val != int64(12) {
		t.Errorf("add int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{Left: id, Op: token.TokenMinus, Right: discount}, ctx)
	if err != nil || val != int64(8) {
		t.Errorf("sub int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{Left: id, Op: token.TokenSlash, Right: discount}, ctx)
	if err != nil || val != int64(5) {
		t.Errorf("div int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{Left: price, Op: token.TokenSlash, Right: discount}, ctx)
	if err != nil || val != 10.25 {
		t.Errorf("div float failed: %v, err: %v", val, err)
	}

	// 5. Binary comparisons: <, <=, >, >=, !=, or
	val, err = Eval(&prql.Binary{
		Left:  id,
		Op:    token.TokenLt,
		Right: &prql.Literal{Value: int64(20), Type: prql.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("lt failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{
		Left:  id,
		Op:    token.TokenLte,
		Right: &prql.Literal{Value: int64(10), Type: prql.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("lte failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{
		Left:  id,
		Op:    token.TokenGt,
		Right: &prql.Literal{Value: int64(5), Type: prql.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("gt failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{
		Left:  id,
		Op:    token.TokenGte,
		Right: &prql.Literal{Value: int64(10), Type: prql.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("gte failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{
		Left:  id,
		Op:    token.TokenNeq,
		Right: &prql.Literal{Value: int64(99), Type: prql.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("neq failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.Binary{
		Left:  &prql.Literal{Value: false, Type: prql.TypeBool},
		Op:    token.TokenOr,
		Right: active,
	}, ctx)
	if err != nil || val != true {
		t.Errorf("or failed: %v, err: %v", val, err)
	}

	// 6. Literals: null, date
	val, err = Eval(&prql.Literal{Value: nil, Type: prql.TypeNull}, ctx)
	if err != nil || val != nil {
		t.Errorf("null failed: %v, err: %v", val, err)
	}
	val, err = Eval(&prql.Literal{Value: "2026-09-15", Type: prql.TypeTimestamp}, ctx)
	if err != nil {
		t.Errorf("date failed: %v, err: %v", val, err)
	}
	ts, ok := val.(encoding.TimestampTZ)
	if !ok {
		t.Errorf("date literal materialized as %T, want TimestampTZ", val)
	} else if want := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)); ts.Nanos != want.Nanos {
		t.Errorf("date literal instant = %d, want %d", ts.Nanos, want.Nanos)
	}

	// 7. IsNull: is null, is not null
	val, err = Eval(
		&prql.IsNull{Expr: &prql.Literal{Value: nil, Type: prql.TypeNull}, Not: false},
		ctx,
	)
	if err != nil || val != true {
		t.Errorf("null is null: got %v (err %v), want true", val, err)
	}

	val, err = Eval(
		&prql.IsNull{Expr: &prql.Literal{Value: nil, Type: prql.TypeNull}, Not: true},
		ctx,
	)
	if err != nil || val != false {
		t.Errorf("null is not null: got %v (err %v), want false", val, err)
	}

	val, err = Eval(&prql.IsNull{Expr: id, Not: false}, ctx)
	if err != nil || val != false {
		t.Errorf("id is null: got %v (err %v), want false", val, err)
	}

	val, err = Eval(&prql.IsNull{Expr: id, Not: true}, ctx)
	if err != nil || val != true {
		t.Errorf("id is not null: got %v (err %v), want true", val, err)
	}
}

func TestEvalArrayAndTuple(t *testing.T) {
	ctx := &EvalContext{}
	lit := func(v any) prql.Expr { return &prql.Literal{Value: v, Type: prql.TypeInt} }

	arr, err := Eval(&prql.Array{Items: []prql.Expr{lit(int64(1)), lit(int64(2))}}, ctx)
	if err != nil {
		t.Fatalf("eval array: %v", err)
	}
	items, ok := arr.([]any)
	if !ok || len(items) != 2 || items[0] != int64(1) || items[1] != int64(2) {
		t.Fatalf("got %#v, want [1 2]", arr)
	}

	tup, err := Eval(&prql.Tuple{Fields: []prql.TupleField{{Name: "a", Value: lit(int64(1))}}}, ctx)
	if err != nil {
		t.Fatalf("eval tuple: %v", err)
	}
	tv, ok := tup.(*TupleValue)
	if !ok || len(tv.Fields) != 1 || tv.Fields[0].Name != "a" || tv.Fields[0].Value != int64(1) {
		t.Fatalf("got %#v, want {a = 1}", tup)
	}

	// Equality is structural; ordering is rejected.
	eq := &prql.Binary{
		Left:  &prql.Array{Items: []prql.Expr{lit(int64(1))}},
		Op:    token.TokenEq,
		Right: &prql.Array{Items: []prql.Expr{lit(int64(1))}},
	}
	got, err := Eval(eq, ctx)
	if err != nil || got != true {
		t.Errorf("array equality: got %v err %v, want true", got, err)
	}
	if _, err := Eval(
		&prql.Binary{Left: eq.Left, Op: token.TokenLt, Right: eq.Right},
		ctx,
	); err == nil {
		t.Error("expected an error ordering arrays")
	}
}

func TestEvalFString(t *testing.T) {
	tuple := &Tuple{Values: []any{"Ada", int64(36), nil}}
	ctx := &EvalContext{Tuple: tuple}
	col := func(i int) prql.Expr { return &prql.ColumnRef{Index: i, Name: "c", Type: prql.TypeText} }

	got, err := Eval(&prql.FString{Parts: []prql.FStringPart{
		{Expr: col(0)},
		{Text: " is "},
		{Expr: col(1)},
	}}, ctx)
	if err != nil || got != "Ada is 36" {
		t.Errorf("got %v err %v, want %q", got, err, "Ada is 36")
	}

	// A NULL interpolation propagates, yielding NULL.
	got, err = Eval(&prql.FString{Parts: []prql.FStringPart{
		{Text: "x"},
		{Expr: col(2)},
	}}, ctx)
	if err != nil || got != nil {
		t.Errorf("null interpolation: got %v err %v, want nil", got, err)
	}
}

func TestEvalErrors(t *testing.T) {
	ctx := &EvalContext{Tuple: &Tuple{Values: []any{int64(1)}}}

	// Nil expr
	_, err := Eval(nil, ctx)
	if err == nil {
		t.Error("expected error on nil expr")
	}

	// Unary minus on string
	_, err = Eval(
		&prql.Unary{Op: token.TokenMinus, Expr: &prql.Literal{Value: "abc", Type: prql.TypeText}},
		ctx,
	)
	if err == nil {
		t.Error("expected error applying minus to string")
	}

	// Unary not on int
	_, err = Eval(
		&prql.Unary{Op: token.TokenNot, Expr: &prql.Literal{Value: int64(123), Type: prql.TypeInt}},
		ctx,
	)
	if err == nil {
		t.Error("expected error applying not to number")
	}

	// And on non-booleans
	_, err = Eval(&prql.Binary{
		Left:  &prql.Literal{Value: int64(1), Type: prql.TypeInt},
		Op:    token.TokenAnd,
		Right: &prql.Literal{Value: int64(2), Type: prql.TypeInt},
	}, ctx)
	if err == nil {
		t.Error("expected error applying and to numbers")
	}

	// Math on strings
	_, err = Eval(&prql.Binary{
		Left:  &prql.Literal{Value: "a", Type: prql.TypeText},
		Op:    token.TokenPlus,
		Right: &prql.Literal{Value: "b", Type: prql.TypeText},
	}, ctx)
	if err == nil {
		t.Error("expected error adding strings")
	}
}

func TestEvalNewOperators(t *testing.T) {
	ctx := &EvalContext{}
	lit := func(v any) prql.Expr { return &prql.Literal{Value: v, Type: prql.TypeInt} }
	bin := func(op token.Type, l, r any) prql.Expr {
		return &prql.Binary{Left: lit(l), Op: op, Right: lit(r)}
	}
	str := func(v string) prql.Expr { return &prql.Literal{Value: v, Type: prql.TypeText} }

	tests := []struct {
		name string
		expr prql.Expr
		want any
	}{
		{"mod", bin(token.TokenPercent, int64(7), int64(3)), int64(1)},
		{"intdiv", bin(token.TokenIntDiv, int64(7), int64(2)), int64(3)},
		{"pow", bin(token.TokenPow, int64(2), int64(10)), int64(1024)},
		{"coalesce null", &prql.Binary{
			Left:  &prql.Literal{Value: nil, Type: prql.TypeNull},
			Op:    token.TokenCoalesce,
			Right: lit(int64(5)),
		}, int64(5)},
		{"coalesce value", bin(token.TokenCoalesce, int64(3), int64(5)), int64(3)},
		{
			"regex match",
			&prql.Binary{Left: str("abc"), Op: token.TokenRegex, Right: str("b")},
			true,
		},
		{
			"regex no match",
			&prql.Binary{Left: str("abc"), Op: token.TokenRegex, Right: str("^b")},
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Eval(tt.expr, ctx)
			if err != nil {
				t.Fatalf("eval: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %v (%T), want %v (%T)", got, got, tt.want, tt.want)
			}
		})
	}

	if _, err := Eval(bin(token.TokenRegex, int64(1), int64(2)), ctx); err == nil {
		t.Error("expected error for '~=' on non-strings")
	}
	if _, err := Eval(
		&prql.Binary{Left: str("a"), Op: token.TokenRegex, Right: str("(")},
		ctx,
	); err == nil {
		t.Error("expected error for an invalid regex")
	}

	// Zero divisors and non-numeric operands.
	zeroCases := []struct {
		name string
		expr prql.Expr
		want any
	}{
		{"mod by zero", bin(token.TokenPercent, int64(7), int64(0)), int64(0)},
		{"intdiv by zero", bin(token.TokenIntDiv, int64(7), int64(0)), int64(0)},
		{"pow negative exponent", bin(token.TokenPow, int64(2), int64(-1)), int64(0)},
	}
	for _, tt := range zeroCases {
		got, err := Eval(tt.expr, ctx)
		if err != nil || got != tt.want {
			t.Errorf("%s: got %v err %v, want %v", tt.name, got, err, tt.want)
		}
	}
	if _, err := Eval(bin(token.TokenPow, "a", "b"), ctx); err == nil {
		t.Error("expected error for '**' on non-numbers")
	}

	// Coalesce treats a null composite as null.
	nullComp := &composite.Record{Null: true}
	got, err := Eval(&prql.Binary{
		Left:  &prql.Literal{Value: nullComp, Type: prql.TypeComposite},
		Op:    token.TokenCoalesce,
		Right: lit(int64(9)),
	}, ctx)
	if err != nil || got != int64(9) {
		t.Errorf("coalesce null composite: got %v err %v, want 9", got, err)
	}
	nonNullComp := &composite.Record{}
	got, err = Eval(&prql.Binary{
		Left:  &prql.Literal{Value: nonNullComp, Type: prql.TypeComposite},
		Op:    token.TokenCoalesce,
		Right: lit(int64(9)),
	}, ctx)
	if err != nil || got != nonNullComp {
		t.Errorf("coalesce non-null composite: got %v err %v, want the composite", got, err)
	}
}

// TestCompareValues_Blob pins bytewise blob ordering: equal bytes compare
// equal, a shorter prefix sorts first, and a differing byte decides the order.
func TestCompareValues_Blob(t *testing.T) {
	if CompareValues([]byte{1, 2, 3}, []byte{1, 2, 3}) != 0 {
		t.Error("equal blobs must compare equal")
	}
	if CompareValues([]byte{1, 2}, []byte{1, 2, 3}) != -1 {
		t.Error("a shorter blob must compare less")
	}
	if CompareValues([]byte{1, 3}, []byte{1, 2, 9}) != 1 {
		t.Error("a larger byte must compare greater")
	}
}
