package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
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

	id := &ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeInt}
	price := &ir.ColumnRef{Index: 1, Name: "price", Type: ir.TypeFloat}
	active := &ir.ColumnRef{Index: 2, Name: "active", Type: ir.TypeBool}
	discount := &ir.ColumnRef{Index: 3, Name: "discount", Type: ir.TypeInt}
	city := &ir.ColumnRef{Index: 4, Name: "location.city", Type: ir.TypeText}

	// 1. Params
	val, err := Eval(&ir.Param{Index: 1}, ctx)
	if err != nil || val != int64(99) {
		t.Errorf("param 1 failed: %v, err: %v", val, err)
	}
	_, err = Eval(&ir.Param{Index: 5}, ctx)
	if err == nil {
		t.Error("expected error for param out of range")
	}

	// 2. Dotted field access (a flattened column)
	val, err = Eval(city, ctx)
	if err != nil || val != "Paris" {
		t.Errorf("dotted field access failed: %v, err: %v", val, err)
	}

	// 3. Unary minus and not
	val, err = Eval(&ir.Unary{Op: token.TokenMinus, Expr: id}, ctx)
	if err != nil || val != int64(-10) {
		t.Errorf("unary minus int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Unary{Op: token.TokenMinus, Expr: price}, ctx)
	if err != nil || val != -20.5 {
		t.Errorf("unary minus float failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Unary{Op: token.TokenNot, Expr: active}, ctx)
	if err != nil || val != false {
		t.Errorf("unary not failed: %v, err: %v", val, err)
	}

	// 4. Binary math: +, -, *, /
	val, err = Eval(&ir.Binary{Left: id, Op: token.TokenPlus, Right: discount}, ctx)
	if err != nil || val != int64(12) {
		t.Errorf("add int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{Left: id, Op: token.TokenMinus, Right: discount}, ctx)
	if err != nil || val != int64(8) {
		t.Errorf("sub int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{Left: id, Op: token.TokenSlash, Right: discount}, ctx)
	if err != nil || val != int64(5) {
		t.Errorf("div int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{Left: price, Op: token.TokenSlash, Right: discount}, ctx)
	if err != nil || val != 10.25 {
		t.Errorf("div float failed: %v, err: %v", val, err)
	}

	// 5. Binary comparisons: <, <=, >, >=, !=, or
	val, err = Eval(&ir.Binary{
		Left:  id,
		Op:    token.TokenLt,
		Right: &ir.Literal{Value: int64(20), Type: ir.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("lt failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{
		Left:  id,
		Op:    token.TokenLte,
		Right: &ir.Literal{Value: int64(10), Type: ir.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("lte failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{
		Left:  id,
		Op:    token.TokenGt,
		Right: &ir.Literal{Value: int64(5), Type: ir.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("gt failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{
		Left:  id,
		Op:    token.TokenGte,
		Right: &ir.Literal{Value: int64(10), Type: ir.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("gte failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{
		Left:  id,
		Op:    token.TokenNeq,
		Right: &ir.Literal{Value: int64(99), Type: ir.TypeInt},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("neq failed: %v, err: %v", val, err)
	}

	val, err = Eval(&ir.Binary{
		Left:  &ir.Literal{Value: false, Type: ir.TypeBool},
		Op:    token.TokenOr,
		Right: active,
	}, ctx)
	if err != nil || val != true {
		t.Errorf("or failed: %v, err: %v", val, err)
	}

	// 6. Literals: null, date, blob
	val, err = Eval(&ir.Literal{Value: nil, Type: ir.TypeNull}, ctx)
	if err != nil || val != nil {
		t.Errorf("null failed: %v, err: %v", val, err)
	}
	val, err = Eval(&ir.Literal{Value: "2026-09-15", Type: ir.TypeTimestamp}, ctx)
	if err != nil || val != "2026-09-15" {
		t.Errorf("date failed: %v, err: %v", val, err)
	}
	val, err = Eval(&ir.Literal{Value: "deadbeef", Type: ir.TypeBlob}, ctx)
	if err != nil || val != "deadbeef" {
		t.Errorf("blob failed: %v, err: %v", val, err)
	}

	// 7. IsNull: is null, is not null
	val, err = Eval(&ir.IsNull{Expr: &ir.Literal{Value: nil, Type: ir.TypeNull}, Not: false}, ctx)
	if err != nil || val != true {
		t.Errorf("null is null: got %v (err %v), want true", val, err)
	}

	val, err = Eval(&ir.IsNull{Expr: &ir.Literal{Value: nil, Type: ir.TypeNull}, Not: true}, ctx)
	if err != nil || val != false {
		t.Errorf("null is not null: got %v (err %v), want false", val, err)
	}

	val, err = Eval(&ir.IsNull{Expr: id, Not: false}, ctx)
	if err != nil || val != false {
		t.Errorf("id is null: got %v (err %v), want false", val, err)
	}

	val, err = Eval(&ir.IsNull{Expr: id, Not: true}, ctx)
	if err != nil || val != true {
		t.Errorf("id is not null: got %v (err %v), want true", val, err)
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
	_, err = Eval(&ir.Unary{Op: token.TokenMinus, Expr: &ir.Literal{Value: "abc", Type: ir.TypeText}}, ctx)
	if err == nil {
		t.Error("expected error applying minus to string")
	}

	// Unary not on int
	_, err = Eval(&ir.Unary{Op: token.TokenNot, Expr: &ir.Literal{Value: int64(123), Type: ir.TypeInt}}, ctx)
	if err == nil {
		t.Error("expected error applying not to number")
	}

	// And on non-booleans
	_, err = Eval(&ir.Binary{
		Left:  &ir.Literal{Value: int64(1), Type: ir.TypeInt},
		Op:    token.TokenAnd,
		Right: &ir.Literal{Value: int64(2), Type: ir.TypeInt},
	}, ctx)
	if err == nil {
		t.Error("expected error applying and to numbers")
	}

	// Math on strings
	_, err = Eval(&ir.Binary{
		Left:  &ir.Literal{Value: "a", Type: ir.TypeText},
		Op:    token.TokenPlus,
		Right: &ir.Literal{Value: "b", Type: ir.TypeText},
	}, ctx)
	if err == nil {
		t.Error("expected error adding strings")
	}
}
