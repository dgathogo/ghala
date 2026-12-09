package ast

import (
	"testing"

	"ghala.dev/internal/prql/token"
)

// Contract tests for the full-language AST surface. The AST must model the whole
// PRQL grammar — including constructs the backend will never execute — so the
// parser can encode valid PRQL faithfully and the backend gate can decide
// capability. These tests pin the node shapes and the interfaces they satisfy.

func TestASTDeclarationNodes(t *testing.T) {
	pos := token.Pos{Offset: 1, Line: 1, Column: 2}
	body := &IdentExpr{Name: "x", Position: pos}

	// let name = expr, optionally annotated.
	let := &LetStmt{
		Name: "top_50",
		Annotation: &TypeAnnotation{
			Type:     &NamedType{Name: "relation", Position: pos},
			Position: pos,
		},
		Value:    body,
		Position: pos,
	}
	let.statementNode()
	if let.Pos() != pos {
		t.Errorf("let pos mismatch: %v", let.Pos())
	}

	// func name params -> body (named function declaration).
	fn := &FuncStmt{
		Name:     "interp",
		Params:   []FuncParam{{Name: "high"}, {Name: "x"}, {Name: "low", Default: body}},
		Body:     body,
		Position: pos,
	}
	fn.statementNode()
	if fn.Pos() != pos {
		t.Errorf("func stmt pos mismatch: %v", fn.Pos())
	}
}

func TestASTExpressionNodes(t *testing.T) {
	pos := token.Pos{Offset: 1, Line: 1, Column: 2}
	cond := &IdentExpr{Name: "city", Position: pos}

	// case [ cond => value, ... ]
	cse := &CaseExpr{
		Branches: []CaseBranch{
			{
				Condition: cond,
				Value:     &LiteralExpr{Type: token.TokenNumber, Value: "0", Position: pos},
			},
		},
		Position: pos,
	}
	cse.exprNode()
	if cse.Pos() != pos {
		t.Errorf("case pos mismatch: %v", cse.Pos())
	}

	// x y -> body / func x y -> body
	fn := &FuncExpr{Params: []FuncParam{{Name: "temp"}}, Body: cond, Position: pos}
	fn.exprNode()
	if fn.Pos() != pos {
		t.Errorf("func expr pos mismatch: %v", fn.Pos())
	}
}

func TestASTTypeExpressions(t *testing.T) {
	pos := token.Pos{Offset: 1, Line: 1, Column: 2}

	named := &NamedType{Name: "int", Position: pos}
	named.typeExprNode()
	if named.Pos() != pos {
		t.Errorf("named type pos mismatch: %v", named.Pos())
	}

	arr := &ArrayType{Elem: named, Position: pos}
	arr.typeExprNode()
	if arr.Pos() != pos {
		t.Errorf("array type pos mismatch: %v", arr.Pos())
	}

	tup := &TupleType{
		Fields:   []TypeField{{Name: "street", Type: &NamedType{Name: "text", Position: pos}}},
		Position: pos,
	}
	tup.typeExprNode()
	if tup.Pos() != pos {
		t.Errorf("tuple type pos mismatch: %v", tup.Pos())
	}

	fn := &FuncType{Param: named, Ret: &NamedType{Name: "float", Position: pos}, Position: pos}
	fn.typeExprNode()
	if fn.Pos() != pos {
		t.Errorf("func type pos mismatch: %v", fn.Pos())
	}

	// Every type expression satisfies the TypeExpr interface.
	var _ TypeExpr = named
	var _ TypeExpr = arr
	var _ TypeExpr = tup
	var _ TypeExpr = fn

	ann := &TypeAnnotation{Type: tup, Position: pos}
	if ann.Pos() != pos {
		t.Errorf("annotation pos mismatch: %v", ann.Pos())
	}
	if ann.Type != TypeExpr(tup) {
		t.Errorf("annotation should carry its type expression")
	}
}

func TestTypeExprString(t *testing.T) {
	pos := token.Pos{Offset: 1, Line: 1, Column: 2}
	intT := &NamedType{Name: "int", Position: pos}
	if got := intT.String(); got != "int" {
		t.Errorf("NamedType.String() = %q, want %q", got, "int")
	}

	arr := &ArrayType{Elem: intT, Position: pos}
	if got := arr.String(); got != "[int]" {
		t.Errorf("ArrayType.String() = %q, want %q", got, "[int]")
	}

	tup := &TupleType{
		Fields: []TypeField{
			{Name: "a", Type: intT},
			{Type: &NamedType{Name: "text", Position: pos}},
		},
		Position: pos,
	}
	if got := tup.String(); got != "{a = int, text}" {
		t.Errorf("TupleType.String() = %q, want %q", got, "{a = int, text}")
	}

	fn := &FuncType{Param: intT, Ret: &NamedType{Name: "float", Position: pos}, Position: pos}
	if got := fn.String(); got != "func int -> float" {
		t.Errorf("FuncType.String() = %q, want %q", got, "func int -> float")
	}
}
