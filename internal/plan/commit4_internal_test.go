package plan

import (
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
)

func TestHasWidenedField_UsesFieldID(t *testing.T) {
	outCol := ir.Column{
		Name: "s",
		Type: ir.TypeComposite,
		Fields: []ir.Column{
			{FieldID: 1, Name: "a", Type: ir.TypeFloat},
			{FieldID: 2, Name: "b", Type: ir.TypeText},
		},
	}
	brCol := ir.Column{
		Name: "s",
		Type: ir.TypeComposite,
		Fields: []ir.Column{
			{FieldID: 1, Name: "a", Type: ir.TypeInt},
			{FieldID: 2, Name: "b", Type: ir.TypeText},
		},
	}
	if !hasWidenedField(outCol, brCol, []int{1}) {
		t.Fatal("expected FieldID 1 (int->float) to report widened")
	}
	if hasWidenedField(outCol, brCol, []int{2}) {
		t.Fatal("expected FieldID 2 (text==text) NOT to report widened")
	}
	if !hasWidenedField(outCol, brCol, []int{99}) {
		t.Fatal("expected missing FieldID to fail closed (true)")
	}
	if !hasWidenedField(outCol, brCol, []int{0}) {
		t.Fatal("expected FieldID 0 to fail closed (true)")
	}
	if !hasWidenedField(outCol, brCol, nil) {
		t.Fatal("expected whole-struct comparison with widened nested field to return true")
	}
}

func TestExprTypeIdentity_Reconciliation(t *testing.T) {
	schema := []ir.Column{
		{Name: "i", Type: ir.TypeInt},
		{Name: "f", Type: ir.TypeFloat},
		{Name: "e1", Type: ir.TypeEnum, EnumID: 1},
		{Name: "e2", Type: ir.TypeEnum, EnumID: 2},
	}
	iRef := &ir.ColumnRef{Index: 0, Type: ir.TypeInt}
	fRef := &ir.ColumnRef{Index: 1, Type: ir.TypeFloat}
	e1Ref := &ir.ColumnRef{Index: 2, Type: ir.TypeEnum, EnumID: 1}
	e2Ref := &ir.ColumnRef{Index: 3, Type: ir.TypeEnum, EnumID: 2}

	if typ, _, eid, _ := exprTypeIdentity(&ir.Binary{
		Op: token.TokenCoalesce, Left: iRef, Right: fRef, Type: ir.TypeFloat,
	}, schema); typ != ir.TypeFloat || eid != 0 {
		t.Fatalf("coalesce(int, float) = (%s, %d), want (float, 0)", typ, eid)
	}
	conflict := &ir.Binary{Op: token.TokenCoalesce, Left: e1Ref, Right: e2Ref, Type: ir.TypeEnum}
	if typ, _, eid, _ := exprTypeIdentity(conflict, schema); typ != ir.TypeUnknown || eid != 0 {
		t.Fatalf("coalesce(enum1, enum2) = (%s, %d), want (unknown, 0)", typ, eid)
	}
	// Outer coalesce/case must propagate inner TypeUnknown instead of treating it as NULL.
	if typ, _, eid, _ := exprTypeIdentity(&ir.Binary{
		Op: token.TokenCoalesce, Left: conflict, Right: e1Ref, Type: ir.TypeEnum,
	}, schema); typ != ir.TypeUnknown || eid != 0 {
		t.Fatalf("nested coalesce conflict = (%s, %d), want (unknown, 0)", typ, eid)
	}
	if typ, _, eid, _ := exprTypeIdentity(&ir.Case{
		Type: ir.TypeFloat,
		Branches: []ir.CaseBranch{
			{Condition: &ir.Literal{Type: ir.TypeBool, Value: true}, Value: iRef},
			{Condition: &ir.Literal{Type: ir.TypeBool, Value: true}, Value: fRef},
		},
	}, schema); typ != ir.TypeFloat || eid != 0 {
		t.Fatalf("case(int, float) = (%s, %d), want (float, 0)", typ, eid)
	}
	// 3-arg std.lag keeps Args[0] identity so window.go validates Args[2] strictly.
	if typ, _, eid, _ := exprTypeIdentity(&ir.Call{
		Func: "std.lag",
		Args: []ir.CallArg{{Value: e1Ref}, {Value: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}}, {Value: e2Ref}},
		Type: ir.TypeEnum,
	}, schema); typ != ir.TypeEnum || eid != 1 {
		t.Fatalf("lag(enum1, 1, enum2) = (%s, %d), want (enum, 1)", typ, eid)
	}
}
