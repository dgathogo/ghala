package sema

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// Contract: a dotted reference to an enum member carries the member's
// DECLARED 16-bit value, resolved by the schema provider at compile time —
// the backend materializes enum literals without a member-table lookup.
// Non-contiguous declarations resolve to their real values.

type declaredEnumProvider struct{}

func (declaredEnumProvider) Schema(name string) ([]ir.Column, error) {
	if name == "users" {
		return []ir.Column{
			{Name: "id", Type: ir.TypeInt},
			{Name: "level", Type: ir.TypeEnum},
		}, nil
	}
	return nil, errNoTable
}

var errNoTable = errors.New("table not found in provider")

func (declaredEnumProvider) Enum(name string) (ir.EnumType, bool) {
	if name == "tier" {
		return ir.EnumType{
			ID: 7,
			Members: []ir.EnumMember{
				{Name: "bronze", Value: 3},
				{Name: "silver", Value: -2},
				{Name: "gold", Value: 300},
			},
		}, true
	}
	return ir.EnumType{}, false
}

func (declaredEnumProvider) UniqueConstraints(string) ([][]string, bool) { return nil, false }
func (declaredEnumProvider) Composite(string) ([]ir.Column, bool)        { return nil, false }

func findEnumRef(t *testing.T, row []ir.Expr) *ir.EnumRef {
	t.Helper()
	for _, e := range row {
		if ref, ok := e.(*ir.EnumRef); ok {
			return ref
		}
	}
	t.Fatal("no EnumRef in lowered row")
	return nil
}

func TestEnumRefCarriesDeclaredValue(t *testing.T) {
	stmt, err := syntax.ParseStatement(`insert users [ { id = 1, level = tier.gold } ]`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := LowerStatement(stmt, declaredEnumProvider{})
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	ins, ok := out.(*ir.InsertStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.InsertStmt", out)
	}

	ref := findEnumRef(t, ins.Rows[0])
	if ref.EnumID != 7 || ref.Member != "gold" {
		t.Fatalf("EnumRef identity = {EnumID:%d Member:%q}, want {7 gold}", ref.EnumID, ref.Member)
	}
	if ref.Value != 300 {
		t.Fatalf("EnumRef.Value = %d, want 300 (the declared member value)", ref.Value)
	}
}

func TestEnumRefUnknownMemberIsHardError(t *testing.T) {
	stmt, err := syntax.ParseStatement(`insert users [ { id = 1, level = tier.platinum } ]`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = LowerStatement(stmt, declaredEnumProvider{})
	if !errors.Is(err, ErrFieldNotFound) {
		t.Fatalf("unknown member = %v, want ErrFieldNotFound", err)
	}
}
