package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

func compileJoinTest(t *testing.T, src string, tables map[string][]ir.Column) (*ir.Pipeline, error) {
	t.Helper()
	stmt, err := parser.ParsePipeline(src)
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	return Resolve(stmt, fakeProvider(tables))
}

func TestSema_JoinConditionArrayLowersToAnd(t *testing.T) {
	tables := map[string][]ir.Column{
		"a": {{Name: "x", Type: ir.TypeInt}, {Name: "y", Type: ir.TypeInt}},
		"b": {{Name: "x", Type: ir.TypeInt}, {Name: "y", Type: ir.TypeInt}},
	}
	p, err := compileJoinTest(t, `from a | join b [==x, ==y]`, tables)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	j, ok := p.Transforms[0].(*ir.Join)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Join", p.Transforms[0])
	}
	bin, ok := j.On.(*ir.Binary)
	if !ok || bin.Op != token.TokenAnd {
		t.Fatalf("join.On = %T (%v), want Binary AND", j.On, j.On)
	}
}

func TestSema_JoinConditionValidation(t *testing.T) {
	tables := map[string][]ir.Column{
		"a": {{Name: "id", Type: ir.TypeInt}},
		"b": {{Name: "id", Type: ir.TypeInt}},
	}
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"empty_array", `from a | join b []`},
		{"non_bool_int", `from a | join b 42`},
		{"invalid_side", `from a | join side:bogus b (==id)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compileJoinTest(t, tc.src, tables)
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("err = %v, want ErrInvalidArgument", err)
			}
		})
	}
}

func TestSema_SelfEqualityThirdTable(t *testing.T) {
	tables := map[string][]ir.Column{
		"a": {{Name: "id", Type: ir.TypeInt}},
		"b": {{Name: "id", Type: ir.TypeInt}, {Name: "c_id", Type: ir.TypeInt}},
		"c": {{Name: "c_id", Type: ir.TypeInt}},
	}
	p, err := compileJoinTest(t, `from a | join b (==id) | join c (==c_id)`, tables)
	if err != nil {
		t.Fatalf("3-way ==c_id resolve failed: %v", err)
	}
	j2, ok := p.Transforms[1].(*ir.Join)
	if !ok {
		t.Fatalf("transform 1 = %T, want *ir.Join", p.Transforms[1])
	}
	bin, ok := j2.On.(*ir.Binary)
	if !ok || bin.Op != token.TokenEq {
		t.Fatalf("join2.On = %T, want Binary Eq", j2.On)
	}
	lref, ok := bin.Left.(*ir.ColumnRef)
	if !ok || lref.Index != 2 {
		t.Fatalf("left ref = %+v, want index 2 (b.c_id)", bin.Left)
	}
	rref, ok := bin.Right.(*ir.ColumnRef)
	if !ok || rref.Index != 3 {
		t.Fatalf("right ref = %+v, want index 3 (c.c_id)", bin.Right)
	}
}

func TestSema_SourcePrefixDoesNotMatchJoinedColumns(t *testing.T) {
	tables := map[string][]ir.Column{
		"a": {{Name: "id", Type: ir.TypeInt}},
		"b": {{Name: "id", Type: ir.TypeInt}, {Name: "val", Type: ir.TypeInt}},
	}
	_, err := compileJoinTest(t, `from a | join b (==id) | select { a.b.val }`, tables)
	if !errors.Is(err, ErrColumnNotFound) {
		t.Fatalf("select a.b.val: err = %v, want ErrColumnNotFound", err)
	}
}

func TestSema_ExprTypeCoversFStringAndCase(t *testing.T) {
	if got := exprType(&ir.FString{Type: ir.TypeText}); got != ir.TypeText {
		t.Errorf("exprType(FString) = %v, want TypeText", got)
	}
	if got := exprType(&ir.Case{Type: ir.TypeInt}); got != ir.TypeInt {
		t.Errorf("exprType(Case) = %v, want TypeInt", got)
	}
	if got := exprType(&ir.EnumRef{Type: ir.TypeEnum}); got != ir.TypeEnum {
		t.Errorf("exprType(EnumRef) = %v, want TypeEnum", got)
	}
	if got := exprType(&ir.Array{Type: ir.TypeArray}); got != ir.TypeArray {
		t.Errorf("exprType(Array) = %v, want TypeArray", got)
	}
	if got := exprType(&ir.Tuple{Type: ir.TypeTuple}); got != ir.TypeTuple {
		t.Errorf("exprType(Tuple) = %v, want TypeTuple", got)
	}
}
