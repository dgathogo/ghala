package parser

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
)

// Contract tests for s-strings, type expressions, and type annotations. These
// are grammar, not capability: the parser encodes them faithfully and the
// backend decides what runs.

func TestParseSString(t *testing.T) {
	expr, err := ParseExpr(`s"AVG({col})"`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sstr, ok := expr.(*ast.SStringExpr)
	if !ok {
		t.Fatalf("expected *ast.SStringExpr, got %T", expr)
	}
	if len(sstr.Parts) != 3 {
		t.Fatalf("parts = %#v, want 3", sstr.Parts)
	}
	if sstr.Parts[0].Text != "AVG(" || sstr.Parts[0].Expr != nil {
		t.Errorf("part 0 = %#v, want literal text AVG(", sstr.Parts[0])
	}
	if sstr.Parts[1].Expr == nil {
		t.Errorf("part 1 = %#v, want an interpolation", sstr.Parts[1])
	}
	if sstr.Parts[2].Text != ")" {
		t.Errorf("part 2 = %#v, want literal text )", sstr.Parts[2])
	}
}

func TestParseSStringBraces(t *testing.T) {
	// `{{` and `}}` are literal braces, as in f-strings.
	expr, err := ParseExpr(`s"regexp_contains(title, '([a-z0-9]*-){{2,}}')"`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sstr := expr.(*ast.SStringExpr)
	if len(sstr.Parts) != 1 || sstr.Parts[0].Expr != nil {
		t.Fatalf("parts = %#v, want a single literal part", sstr.Parts)
	}
	if sstr.Parts[0].Text != "regexp_contains(title, '([a-z0-9]*-){2,}')" {
		t.Errorf("text = %q", sstr.Parts[0].Text)
	}
}

func TestParseSStringErrors(t *testing.T) {
	for _, input := range []string{`s"{a + b}"`, `s"{unclosed"`, `s"stray }"`} {
		if _, err := ParseExpr(input); err == nil {
			t.Errorf("expected error for %q", input)
		}
	}
}

func TestParseTypeAnnotation(t *testing.T) {
	tests := []struct {
		name  string
		input string
		check func(t *testing.T, ann *ast.TypeAnnotation)
	}{
		{
			name:  "named",
			input: "let x <int> = 1",
			check: func(t *testing.T, ann *ast.TypeAnnotation) {
				named, ok := ann.Type.(*ast.NamedType)
				if !ok || named.Name != "int" {
					t.Fatalf("type = %#v, want named int", ann.Type)
				}
			},
		},
		{
			name:  "array",
			input: "let x <[int]> = 1",
			check: func(t *testing.T, ann *ast.TypeAnnotation) {
				arr, ok := ann.Type.(*ast.ArrayType)
				if !ok {
					t.Fatalf("type = %T, want *ast.ArrayType", ann.Type)
				}
				if elem, ok := arr.Elem.(*ast.NamedType); !ok || elem.Name != "int" {
					t.Fatalf("elem = %#v, want named int", arr.Elem)
				}
			},
		},
		{
			name:  "tuple named",
			input: "let x <{a = int, b = text}> = 1",
			check: func(t *testing.T, ann *ast.TypeAnnotation) {
				tup, ok := ann.Type.(*ast.TupleType)
				if !ok {
					t.Fatalf("type = %T, want *ast.TupleType", ann.Type)
				}
				if len(tup.Fields) != 2 || tup.Fields[0].Name != "a" || tup.Fields[1].Name != "b" {
					t.Fatalf("fields = %#v, want named a and b", tup.Fields)
				}
			},
		},
		{
			name:  "tuple positional",
			input: "let x <{int, text}> = 1",
			check: func(t *testing.T, ann *ast.TypeAnnotation) {
				tup, ok := ann.Type.(*ast.TupleType)
				if !ok {
					t.Fatalf("type = %T, want *ast.TupleType", ann.Type)
				}
				if len(tup.Fields) != 2 || tup.Fields[0].Name != "" || tup.Fields[1].Name != "" {
					t.Fatalf("fields = %#v, want positional", tup.Fields)
				}
			},
		},
		{
			name:  "function",
			input: "let x <func int -> int> = f",
			check: func(t *testing.T, ann *ast.TypeAnnotation) {
				fn, ok := ann.Type.(*ast.FuncType)
				if !ok {
					t.Fatalf("type = %T, want *ast.FuncType", ann.Type)
				}
				if p, ok := fn.Param.(*ast.NamedType); !ok || p.Name != "int" {
					t.Fatalf("param = %#v, want named int", fn.Param)
				}
				if r, ok := fn.Ret.(*ast.NamedType); !ok || r.Name != "int" {
					t.Fatalf("ret = %#v, want named int", fn.Ret)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := ParseStatement(tt.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			let, ok := stmt.(*ast.LetStmt)
			if !ok {
				t.Fatalf("expected *ast.LetStmt, got %T", stmt)
			}
			if let.Annotation == nil {
				t.Fatal("expected an annotation")
			}
			tt.check(t, let.Annotation)
		})
	}
}

func TestParseFuncParamAnnotation(t *testing.T) {
	// Both the explicit `func` form and the arrow form accept parameter
	// annotations.
	for _, input := range []string{
		"let f = func x <int> -> x",
		"let f = x <int> -> x",
	} {
		t.Run(input, func(t *testing.T) {
			stmt, err := ParseStatement(input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			fn, ok := stmt.(*ast.LetStmt).Value.(*ast.FuncExpr)
			if !ok {
				t.Fatalf("value = %T, want *ast.FuncExpr", stmt.(*ast.LetStmt).Value)
			}
			if len(fn.Params) != 1 || fn.Params[0].Annotation == nil {
				t.Fatalf("params = %#v, want one annotated param", fn.Params)
			}
			if named, ok := fn.Params[0].Annotation.Type.(*ast.NamedType); !ok ||
				named.Name != "int" {
				t.Fatalf("annotation = %#v, want named int", fn.Params[0].Annotation.Type)
			}
		})
	}
}

func TestParseTypeAnnotationErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"unclosed annotation", "let x <int = 1"},
		{"empty annotation", "let x <> = 1"},
		{"unclosed array type", "let x <[int> = 1"},
		{"unclosed tuple type", "let x <{a = int> = 1"},
		{"func type missing arrow", "let x <func int> = f"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseStatement(tt.input); err == nil {
				t.Fatalf("expected error for %q", tt.input)
			}
		})
	}
}
