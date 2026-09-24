package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

func TestEvalExpressions(t *testing.T) {
	schema := []string{"id", "price", "active", "discount", "location.city"}
	tuple := &Tuple{
		Values: []any{int64(10), 20.5, true, int64(2), "Paris"},
	}
	ctx := &EvalContext{
		Schema: schema,
		Tuple:  tuple,
		Params: []any{int64(99), "param_val"},
	}

	// 1. Params
	val, err := Eval(&prql.ParamExpr{Index: 1}, ctx)
	if err != nil || val != int64(99) {
		t.Errorf("param 1 failed: %v, err: %v", val, err)
	}
	_, err = Eval(&prql.ParamExpr{Index: 5}, ctx)
	if err == nil {
		t.Error("expected error for param out of range")
	}

	// 2. Dotted field access
	val, err = Eval(&prql.FieldAccessExpr{
		Parent: &prql.IdentExpr{Name: "location"},
		Field:  "city",
	}, ctx)
	if err != nil || val != "Paris" {
		t.Errorf("dotted field access failed: %v, err: %v", val, err)
	}

	// 3. Unary minus and not
	val, err = Eval(&prql.UnaryExpr{
		Op:   prql.TokenMinus,
		Expr: &prql.IdentExpr{Name: "id"},
	}, ctx)
	if err != nil || val != int64(-10) {
		t.Errorf("unary minus int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.UnaryExpr{
		Op:   prql.TokenMinus,
		Expr: &prql.IdentExpr{Name: "price"},
	}, ctx)
	if err != nil || val != -20.5 {
		t.Errorf("unary minus float failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.UnaryExpr{
		Op:   prql.TokenNot,
		Expr: &prql.IdentExpr{Name: "active"},
	}, ctx)
	if err != nil || val != false {
		t.Errorf("unary not failed: %v, err: %v", val, err)
	}

	// 4. Binary math: +, -, *, /
	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenPlus,
		Right: &prql.IdentExpr{Name: "discount"},
	}, ctx)
	if err != nil || val != int64(12) {
		t.Errorf("add int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenMinus,
		Right: &prql.IdentExpr{Name: "discount"},
	}, ctx)
	if err != nil || val != int64(8) {
		t.Errorf("sub int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenSlash,
		Right: &prql.IdentExpr{Name: "discount"},
	}, ctx)
	if err != nil || val != int64(5) {
		t.Errorf("div int failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "price"},
		Op:    prql.TokenSlash,
		Right: &prql.IdentExpr{Name: "discount"},
	}, ctx)
	if err != nil || val != 10.25 {
		t.Errorf("div float failed: %v, err: %v", val, err)
	}

	// 5. Binary comparisons: <, <=, >, >=, !=, or
	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenLt,
		Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "20"},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("lt failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenLte,
		Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "10"},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("lte failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenGt,
		Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "5"},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("gt failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenGte,
		Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "10"},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("gte failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.IdentExpr{Name: "id"},
		Op:    prql.TokenNeq,
		Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "99"},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("neq failed: %v, err: %v", val, err)
	}

	val, err = Eval(&prql.BinaryExpr{
		Left:  &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "false"},
		Op:    prql.TokenOr,
		Right: &prql.IdentExpr{Name: "active"},
	}, ctx)
	if err != nil || val != true {
		t.Errorf("or failed: %v, err: %v", val, err)
	}

	// 6. Literals: null, date, blob
	val, err = Eval(&prql.LiteralExpr{Type: prql.TokenKeyword, Value: "null"}, ctx)
	if err != nil || val != nil {
		t.Errorf("null failed: %v, err: %v", val, err)
	}
	val, err = Eval(&prql.LiteralExpr{Type: prql.TokenDate, Value: "2026-09-15"}, ctx)
	if err != nil || val != "2026-09-15" {
		t.Errorf("date failed: %v, err: %v", val, err)
	}
	val, err = Eval(&prql.LiteralExpr{Type: prql.TokenBlob, Value: "deadbeef"}, ctx)
	if err != nil || val != "deadbeef" {
		t.Errorf("blob failed: %v, err: %v", val, err)
	}

	// 7. IsNullExpr: is null, is not null
	val, err = Eval(&prql.IsNullExpr{
		Expr: &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "null"},
		Not:  false,
	}, ctx)
	if err != nil || val != true {
		t.Errorf("null is null: got %v (err %v), want true", val, err)
	}

	val, err = Eval(&prql.IsNullExpr{
		Expr: &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "null"},
		Not:  true,
	}, ctx)
	if err != nil || val != false {
		t.Errorf("null is not null: got %v (err %v), want false", val, err)
	}

	val, err = Eval(&prql.IsNullExpr{
		Expr: &prql.IdentExpr{Name: "id"},
		Not:  false,
	}, ctx)
	if err != nil || val != false {
		t.Errorf("id is null: got %v (err %v), want false", val, err)
	}

	val, err = Eval(&prql.IsNullExpr{
		Expr: &prql.IdentExpr{Name: "id"},
		Not:  true,
	}, ctx)
	if err != nil || val != true {
		t.Errorf("id is not null: got %v (err %v), want true", val, err)
	}
}

func TestEvalErrors(t *testing.T) {
	ctx := &EvalContext{
		Schema: []string{"id"},
		Tuple:  &Tuple{Values: []any{int64(1)}},
	}

	// Nil expr
	_, err := Eval(nil, ctx)
	if err == nil {
		t.Error("expected error on nil expr")
	}

	// Column not found
	_, err = Eval(&prql.IdentExpr{Name: "non_existent"}, ctx)
	if err == nil {
		t.Error("expected error on unknown column")
	}

	// Unary minus on string
	_, err = Eval(&prql.UnaryExpr{
		Op:   prql.TokenMinus,
		Expr: &prql.LiteralExpr{Type: prql.TokenString, Value: "abc"},
	}, ctx)
	if err == nil {
		t.Error("expected error applying minus to string")
	}

	// Unary not on int
	_, err = Eval(&prql.UnaryExpr{
		Op:   prql.TokenNot,
		Expr: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "123"},
	}, ctx)
	if err == nil {
		t.Error("expected error applying not to number")
	}

	// And on non-booleans
	_, err = Eval(&prql.BinaryExpr{
		Left:  &prql.LiteralExpr{Type: prql.TokenNumber, Value: "1"},
		Op:    prql.TokenAnd,
		Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "2"},
	}, ctx)
	if err == nil {
		t.Error("expected error applying and to numbers")
	}

	// Math on strings
	_, err = Eval(&prql.BinaryExpr{
		Left:  &prql.LiteralExpr{Type: prql.TokenString, Value: "a"},
		Op:    prql.TokenPlus,
		Right: &prql.LiteralExpr{Type: prql.TokenString, Value: "b"},
	}, ctx)
	if err == nil {
		t.Error("expected error adding strings")
	}
}
