package sema

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

func TestEnvCrossKindRebinding(t *testing.T) {
	prov := fakeProvider{
		"t": {{Name: "id", Type: ir.TypeInt}},
	}
	compile := func(script string) (*ir.Pipeline, error) {
		stmts, err := syntax.ParseStatements(script)
		if err != nil {
			t.Fatalf("parse %q: %v", script, err)
		}
		env := NewEnv()
		var last ir.Statement
		for _, st := range stmts {
			last, err = LowerStatementEnv(st, prov, env)
			if err != nil {
				return nil, err
			}
		}
		return last.(*ir.PipelineStmt).Pipeline, nil
	}

	t.Run("func_then_scalar", func(t *testing.T) {
		p, err := compile("let x = -> 1;\nlet x = 2;\nfrom t | derive { y = x }")
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		der := p.Transforms[0].(*ir.Derive)
		lit, ok := der.Assignments[0].Value.(*ir.Literal)
		if !ok || lit.Value != int64(2) {
			t.Fatalf("derive y = %#v, want literal 2", der.Assignments[0].Value)
		}
	})

	t.Run("scalar_then_func", func(t *testing.T) {
		p, err := compile("let x = 2;\nlet x = -> 1;\nfrom t | filter x == 1")
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		f := p.Transforms[0].(*ir.Filter)
		bin := f.Predicate.(*ir.Binary)
		lit, ok := bin.Left.(*ir.Literal)
		if !ok || lit.Value != int64(1) {
			t.Fatalf("filter left = %#v, want literal 1", bin.Left)
		}
	})

	t.Run("relation_then_func", func(t *testing.T) {
		p, err := compile("let x = [{ a = 1 }];\nlet x = -> 99;\nfrom t | derive { y = x }")
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		der := p.Transforms[0].(*ir.Derive)
		lit, ok := der.Assignments[0].Value.(*ir.Literal)
		if !ok || lit.Value != int64(99) {
			t.Fatalf("derive y = %#v, want literal 99", der.Assignments[0].Value)
		}
		// Stale relation must also be cleared so `from x` no longer resolves to [{ a = 1 }].
		if _, err := compile("let x = [{ a = 1 }];\nlet x = -> 99;\nfrom x"); err == nil {
			t.Fatal("from x unexpectedly resolved to stale relation binding")
		}
	})

	t.Run("func_then_relation", func(t *testing.T) {
		p, err := compile("let x = -> 99;\nlet x = [{ a = 1 }];\nfrom x")
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if p.Subquery == nil || p.Subquery.Relation == nil {
			t.Fatalf("from x = %#v, want inlined relation subquery", p)
		}
	})

	t.Run("scalar_then_relation", func(t *testing.T) {
		if _, err := compile("let x = 2;\nlet x = [{ a = 1 }];\nfrom t | derive { y = x }"); !errors.Is(
			err,
			ErrColumnNotFound,
		) {
			t.Fatalf("stale scalar should be cleared after relation rebind, got err = %v", err)
		}
	})
}

func TestExpandUserFuncsRespectsScalarAndParamPrecedence(t *testing.T) {
	prov := fakeProvider{
		"t": {{Name: "id", Type: ir.TypeInt}},
	}

	// Direct check: s.params shadows a zero-arg user function during AST expansion.
	t.Run("param_shadows_zero_arg_func", func(t *testing.T) {
		env := NewEnv()
		env.bindFunc("x", &userFunc{body: &syntax.LiteralExpr{Type: token.TokenNumber, Value: "99"}})
		ident := &syntax.IdentExpr{Name: "x"}
		sc := &scope{
			env:    env,
			params: map[string]ir.Expr{"x": &ir.Literal{Value: int64(5), Type: ir.TypeInt}},
		}
		got, err := sc.expandUserFuncsAST(ident)
		if err != nil {
			t.Fatalf("expandUserFuncsAST: %v", err)
		}
		if got != ident {
			t.Fatalf("expanded = %#v, want original ident x", got)
		}
	})

	// Direct check: s.env.scalar shadows a zero-arg user function during AST expansion.
	t.Run("scalar_shadows_zero_arg_func", func(t *testing.T) {
		env := NewEnv()
		env.funcs["x"] = &userFunc{body: &syntax.LiteralExpr{Type: token.TokenNumber, Value: "99"}}
		env.scalars["x"] = &ir.Literal{Value: int64(7), Type: ir.TypeInt}
		ident := &syntax.IdentExpr{Name: "x"}
		sc := &scope{env: env}
		got, err := sc.expandUserFuncsAST(ident)
		if err != nil {
			t.Fatalf("expandUserFuncsAST: %v", err)
		}
		if got != ident {
			t.Fatalf("expanded = %#v, want original ident x", got)
		}
	})

	// Sequential derive must let a later assignment reference an earlier derived column
	// instead of expanding a zero-arg `let` function of the same name.
	t.Run("sequential_derive_shadows_zero_arg_func", func(t *testing.T) {
		script := "let d = -> 99;\nfrom t | derive { d = 1, e = d + 1 }"
		stmts, err := syntax.ParseStatements(script)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		env := NewEnv()
		var last ir.Statement
		for _, st := range stmts {
			last, err = LowerStatementEnv(st, prov, env)
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
		}
		der := last.(*ir.PipelineStmt).Pipeline.Transforms[0].(*ir.Derive)
		bin := der.Assignments[1].Value.(*ir.Binary)
		if _, ok := bin.Left.(*ir.ColumnRef); !ok {
			t.Fatalf("sequential derive e left = %#v, want *ir.ColumnRef(d)", bin.Left)
		}
	})

	// Window derives evaluate against the input scope, so earlier assignments
	// must NOT suppress zero-arg user-function expansion in later assignments.
	t.Run("window_derive_does_not_sequential_shadow", func(t *testing.T) {
		for _, tc := range []struct {
			script string
			check  func(t *testing.T, p *ir.Pipeline)
		}{
			{
				script: "let d = -> 99;\nfrom t | derive { d = 1, w = row_number, y = d }",
				check: func(t *testing.T, p *ir.Pipeline) {
					win := p.Transforms[0].(*ir.Window)
					lit, ok := win.Assignments[2].Value.(*ir.Literal)
					if !ok || lit.Value != int64(99) {
						t.Fatalf("y = %#v, want literal 99", win.Assignments[2].Value)
					}
				},
			},
			{
				script: "let d = -> 99;\nfrom t | derive { d = 1, w = sum d }",
				check: func(t *testing.T, p *ir.Pipeline) {
					win := p.Transforms[0].(*ir.Window)
					call := win.Assignments[1].Value.(*ir.Call)
					lit, ok := call.Args[0].Value.(*ir.Literal)
					if !ok || lit.Value != int64(99) {
						t.Fatalf("sum arg = %#v, want literal 99", call.Args[0].Value)
					}
				},
			},
			{
				script: "let wfn = -> row_number;\nlet d = -> 99;\nfrom t | derive { d = 1, w = wfn, y = d }",
				check: func(t *testing.T, p *ir.Pipeline) {
					win := p.Transforms[0].(*ir.Window)
					lit, ok := win.Assignments[2].Value.(*ir.Literal)
					if !ok || lit.Value != int64(99) {
						t.Fatalf("y = %#v, want literal 99", win.Assignments[2].Value)
					}
				},
			},
		} {
			stmts, err := syntax.ParseStatements(tc.script)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.script, err)
			}
			env := NewEnv()
			var last ir.Statement
			for _, st := range stmts {
				last, err = LowerStatementEnv(st, prov, env)
				if err != nil {
					t.Fatalf("lower %q: %v", tc.script, err)
				}
			}
			tc.check(t, last.(*ir.PipelineStmt).Pipeline)
		}
	})

	// When a user function shadows a stdlib aggregate name and an earlier
	// assignment also binds that name, sequential derive must not flip back
	// into window mode and emit a stdlib window call.
	t.Run("user_func_shadowing_window_name_reassigned_in_derive", func(t *testing.T) {
		env := NewEnv()
		env.funcs["row_number"] = &userFunc{body: &syntax.LiteralExpr{Type: token.TokenNumber, Value: "1"}}
		st, err := syntax.ParsePipeline("from t | derive { row_number = 1, y = row_number }")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		p, err := resolvePipelineWithCount(st, prov, env, new(int), nil)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		der, ok := p.Transforms[0].(*ir.Derive)
		if !ok {
			t.Fatalf("transform = %T, want *ir.Derive", p.Transforms[0])
		}
		if _, ok := der.Assignments[1].Value.(*ir.ColumnRef); !ok {
			t.Fatalf("y = %#v, want *ir.ColumnRef(row_number)", der.Assignments[1].Value)
		}
	})

	// When a user function shadows a stdlib aggregate name (non-window after
	// expansion), sequential derive shadowing must still apply.
	t.Run("user_func_shadowing_aggregate_keeps_sequential_shadow", func(t *testing.T) {
		env := NewEnv()
		env.funcs["count"] = &userFunc{body: &syntax.LiteralExpr{Type: token.TokenNumber, Value: "42"}}
		env.bindFunc("d", &userFunc{body: &syntax.LiteralExpr{Type: token.TokenNumber, Value: "99"}})
		st, err := syntax.ParsePipeline("from t | derive { d = 1, w = count, y = d }")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		p, err := resolvePipelineWithCount(st, prov, env, new(int), nil)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		der, ok := p.Transforms[0].(*ir.Derive)
		if !ok {
			t.Fatalf("transform = %T, want *ir.Derive", p.Transforms[0])
		}
		if _, ok := der.Assignments[2].Value.(*ir.ColumnRef); !ok {
			t.Fatalf("y = %#v, want *ir.ColumnRef(d)", der.Assignments[2].Value)
		}
	})
}

func TestExternalStringValueRejectsDateLiteral(t *testing.T) {
	if _, ok := stringValue(&syntax.LiteralExpr{Type: syntax.LiteralExpr{}.Type, Value: "x"}); ok {
		t.Fatal("zero-type literal should not pass stringValue")
	}
	if _, ok := boolValue(&syntax.LiteralExpr{Type: syntax.LiteralExpr{}.Type, Value: "true"}); ok {
		t.Fatal("zero-type literal should not pass boolValue")
	}
	if _, ok := boolValue(&syntax.LiteralExpr{Type: token.TokenString, Value: "true"}); ok {
		t.Fatal("string literal should not pass boolValue")
	}
	if b, ok := boolValue(&syntax.LiteralExpr{Type: token.TokenKeyword, Value: "true"}); !ok || !b {
		t.Fatalf("boolValue(true) = (%v, %v), want (true, true)", b, ok)
	}
	if b, ok := boolValue(&syntax.LiteralExpr{Type: token.TokenKeyword, Value: "false"}); !ok || b {
		t.Fatalf("boolValue(false) = (%v, %v), want (false, true)", b, ok)
	}
	stmt, err := syntax.ParseStatement("create table t from_csv @2024-01-01")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, fakeProvider{}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("from_csv @2024-01-01 err = %v, want ErrInvalidArgument", err)
	}
}

func TestInsertPositionalCompositeTuple(t *testing.T) {
	prov := fakeProvider{
		"users": {
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "addr", Type: ir.TypeComposite, Fields: []ir.Column{
				{Name: "city", Type: ir.TypeText, FieldID: 1},
				{Name: "zip", Type: ir.TypeInt, FieldID: 2},
			}},
		},
	}

	t.Run("valid_positional", func(t *testing.T) {
		stmt, err := syntax.ParseStatement(`insert users [{ id = 1, addr = { "Nairobi", 100 } }]`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := LowerStatement(stmt, prov); err != nil {
			t.Fatalf("valid positional composite tuple failed: %v", err)
		}
	})

	t.Run("positional_out_of_range", func(t *testing.T) {
		stmt, err := syntax.ParseStatement(`insert users [{ id = 1, addr = { "Nairobi", 100, "extra" } }]`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := LowerStatement(stmt, prov); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("err = %v, want ErrInvalidArgument", err)
		}
	})

	t.Run("positional_and_named_duplicate", func(t *testing.T) {
		stmt, err := syntax.ParseStatement(`insert users [{ id = 1, addr = { "Nairobi", city = "Kisumu" } }]`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := LowerStatement(stmt, prov); !errors.Is(err, ErrDuplicateName) {
			t.Fatalf("err = %v, want ErrDuplicateName", err)
		}
	})
}

func TestSourceColsShadowingAndEmptyFallback(t *testing.T) {
	prov := fakeProvider{
		"u": {
			{Name: "id", Type: ir.TypeInt},
			{Name: "score", Type: ir.TypeText},
		},
		"p": {
			{Name: "pid", Type: ir.TypeInt},
		},
	}

	t.Run("derive_updates_sourceCols_type", func(t *testing.T) {
		st, err := syntax.ParsePipeline(`from u | derive { id = "abc" } | select { u.id }`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		p, err := Resolve(st, prov)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		sel := p.Transforms[1].(*ir.Select)
		if got := ir.ExprType(sel.Fields[0]); got != ir.TypeText {
			t.Fatalf("u.id type after derive shadow = %v, want TypeText", got)
		}
	})

	t.Run("window_derive_updates_sourceCols_type", func(t *testing.T) {
		for _, tc := range []struct {
			query string
			want  ir.Type
		}{
			{"from u | derive { score = row_number } | select { u.score }", ir.TypeInt},
			{"from u | derive { score = average id } | select { u.score }", ir.TypeFloat},
			{"from u | derive { score = (lag id) + 1 } | select { u.score }", ir.TypeInt},
			{`from u | derive { u.id = "abc" } | select { u.id }`, ir.TypeText},
			{"from u | derive { u.id = row_number } | select { u.id }", ir.TypeInt},
			{"from u | group {id} (derive { score = row_number }) | select { u.score }", ir.TypeInt},
			{"from u | group {id} (window rolling:2 (derive { score = average id })) | select { u.score }", ir.TypeFloat},
			{"from u | group {id} (derive { score = (lag id) + 1 }) | select { u.score }", ir.TypeInt},
		} {
			st, err := syntax.ParsePipeline(tc.query)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.query, err)
			}
			p, err := Resolve(st, prov)
			if err != nil {
				t.Fatalf("resolve %q: %v", tc.query, err)
			}
			sel := p.Transforms[len(p.Transforms)-1].(*ir.Select)
			if got := ir.ExprType(sel.Fields[0]); got != tc.want {
				t.Fatalf("%q: selected type = %v, want %v", tc.query, got, tc.want)
			}
		}
	})

	t.Run("source_qualified_derive_preserves_exclude_star", func(t *testing.T) {
		st, err := syntax.ParsePipeline(`from u | derive { u.id = "abc" } | select !{ u.* }`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		p, err := Resolve(st, prov)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if len(p.Columns) != 0 {
			t.Fatalf("columns after select !{ u.* } = %+v, want empty (no leaked source id)", p.Columns)
		}
	})

	t.Run("select_drops_source_no_fallback_to_joined_cols", func(t *testing.T) {
		st, err := syntax.ParsePipeline("from u | derive { extra = 1 } | select !{ u.* } | select { u.extra }")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := Resolve(st, prov); !errors.Is(err, ErrColumnNotFound) {
			t.Fatalf("u.extra after excluding u cols err = %v, want ErrColumnNotFound", err)
		}
	})

	t.Run("search_score_updates_sourceCols_type", func(t *testing.T) {
		st, err := syntax.ParsePipeline(`from u | search "hi" on:score score:score | select { u.score }`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		p, err := Resolve(st, prov)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		sel := p.Transforms[1].(*ir.Select)
		if got := ir.ExprType(sel.Fields[0]); got != ir.TypeFloat {
			t.Fatalf("u.score type after search score = %v, want TypeFloat", got)
		}
	})

	t.Run("on_conflict_do_update_sets_sourceCols", func(t *testing.T) {
		itemsProv := fakeProvider{
			"items": {
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "qty", Type: ir.TypeInt},
			},
		}
		stmt, err := syntax.ParseStatement(
			"insert items [{ id = 1, qty = 2 }] on conflict id " +
				"do update { qty = excluded.qty + items.qty } filter items.qty < 10",
		)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := LowerStatement(stmt, itemsProv); err != nil {
			t.Fatalf("on conflict do update with qualified table column failed: %v", err)
		}
	})
}

func TestUnnamedCompositeAggregateRejected(t *testing.T) {
	prov := fakeProvider{
		"t": {{Name: "x", Type: ir.TypeInt}},
	}
	st, err := syntax.ParsePipeline("from t | aggregate { count + 1 }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = Resolve(st, prov)
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "alias") {
		t.Fatalf("unnamed composite aggregate err = %v, want alias ErrInvalidArgument", err)
	}
}

func TestBinaryTypeNumericParity(t *testing.T) {
	cols := usersProvider()["users"]
	tests := []struct {
		expr string
		typ  ir.Type
	}{
		{"1 / 2", ir.TypeFloat},
		{"2 ** 3", ir.TypeFloat},
		{"1.0 // 2", ir.TypeInt},
		{"1 + 2.0", ir.TypeFloat},
		{"1.0 - 2", ir.TypeFloat},
		{"1 * 2.0", ir.TypeFloat},
		{"1 % 2.0", ir.TypeFloat},
		{"1 ?? 2.0", ir.TypeFloat},
		{"id / $1", ir.TypeFloat},
		{"null ?? 1", ir.TypeInt},
		{"null ?? 1.5", ir.TypeFloat},
		{"1 ?? null", ir.TypeInt},
	}
	for _, tt := range tests {
		e, err := syntax.ParseExpr(tt.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tt.expr, err)
		}
		r, err := ResolveExpr(e, cols)
		if err != nil {
			t.Fatalf("resolve %q: %v", tt.expr, err)
		}
		if got := ir.ExprType(r); got != tt.typ {
			t.Errorf("expr %q: type = %v, want %v", tt.expr, got, tt.typ)
		}
		if tt.expr == "1 ?? 2.0" {
			idTyp, _, _ := exprTypeIdentity(r)
			if idTyp != ir.TypeFloat {
				t.Errorf("exprTypeIdentity(%q) = %v, want TypeFloat", tt.expr, idTyp)
			}
		}
	}
}
