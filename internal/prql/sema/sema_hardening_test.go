package sema

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

type diamondTypeProvider struct {
	fakeProvider
	types map[string][]ir.Column
	calls atomic.Int64
}

func (d *diamondTypeProvider) Composite(name string) ([]ir.Column, bool) {
	d.calls.Add(1)
	cols, ok := d.types[strings.ToLower(name)]
	return cols, ok
}

func TestCheckTypeCycle_DiamondDAG(t *testing.T) {
	const levels = 30
	p := &diamondTypeProvider{
		fakeProvider: fakeProvider{},
		types:        make(map[string][]ir.Column, levels+1),
	}
	p.types["t0"] = []ir.Column{{Name: "x", Type: ir.TypeInt}}
	for i := 1; i <= levels; i++ {
		prev := fmt.Sprintf("t%d", i-1)
		p.types[fmt.Sprintf("t%d", i)] = []ir.Column{
			{Name: "a", Type: ir.TypeComposite, TypeName: prev},
			{Name: "b", Type: ir.TypeComposite, TypeName: prev},
		}
	}

	stmt, err := syntax.ParseStatement(fmt.Sprintf("create type top = { a = t%d, b = t%d }", levels, levels))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// Run with a timeout channel so exponential traversal fails fast instead of hanging.
	done := make(chan error, 1)
	go func() {
		_, lerr := LowerStatement(stmt, p)
		done <- lerr
	}()
	select {
	case lerr := <-done:
		if lerr != nil {
			t.Fatalf("LowerStatement diamond DAG failed: %v", lerr)
		}
		if got := p.calls.Load(); got > 100 {
			t.Fatalf("diamond DAG made %d Composite calls, want <= 100 (memoized)", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("LowerStatement diamond DAG timed out (calls so far: %d)", p.calls.Load())
	}

	// Verify real cycle is still rejected.
	p.types["cyc_a"] = []ir.Column{{Name: "b", Type: ir.TypeComposite, TypeName: "cyc_b"}}
	p.types["cyc_b"] = []ir.Column{{Name: "a", Type: ir.TypeComposite, TypeName: "cyc_a"}}
	cycStmt, err := syntax.ParseStatement("create type cyc_a = { b = cyc_b }")
	if err != nil {
		t.Fatalf("parse cycle: %v", err)
	}
	if _, err := LowerStatement(cycStmt, p); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("cycle err = %v, want ErrInvalidArgument", err)
	}
}

func TestSharedScalarBudgetAndInlineCount(t *testing.T) {
	prov := fakeProvider{
		"t": {{Name: "x", Type: ir.TypeInt}},
	}

	compile := func(script string) (*Env, error) {
		stmts, err := syntax.ParseStatements(script)
		if err != nil {
			return nil, fmt.Errorf("parse: %w", err)
		}
		env := NewEnv()
		for _, st := range stmts {
			if _, err := LowerStatementEnv(st, prov, env); err != nil {
				return env, err
			}
		}
		return env, nil
	}

	// Build a valid near-cap scalar chain (s10 = 4095 nodes <= MaxExpandedASTNodes).
	var chain strings.Builder
	chain.WriteString("let s0 = 1 + 1;\n")
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&chain, "let s%d = s%d + s%d;\n", i, i-1, i-1)
	}
	if _, err := compile(chain.String()); err != nil {
		t.Fatalf("valid near-cap let chain failed: %v", err)
	}

	// Repeat s10 twice in each entry point: 2 * 4095 = 8190 > MaxExpandedASTNodes.
	for _, tc := range []struct {
		name string
		stmt string
	}{
		{"select", "from t | select { a = s10, b = s10 }"},
		{"derive", "from t | derive { a = s10, b = s10 }"},
		{"aggregate", "from t | aggregate { a = count + s10, b = count + s10 }"},
		{"create_index", "create index idx on t { (s10 + s10) }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compile(chain.String() + tc.stmt)
			if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "MaxExpandedASTNodes") {
				t.Fatalf("%s err = %v, want MaxExpandedASTNodes error", tc.name, err)
			}
		})
	}

	// inlineFunc must not double-charge a non-duplicated near-cap argument.
	t.Run("inlineFunc_wrap_near_cap_succeeds", func(t *testing.T) {
		script := chain.String() + "let wrap = v -> v;\n" +
			"from t | filter (wrap s10) == 1"
		if _, err := compile(script); err != nil {
			t.Fatalf("wrap s10 unexpectedly failed: %v", err)
		}
	})

	// inlineFunc duplicating a half-budget scalar must charge the duplicate against shared scalarBudget.
	t.Run("inlineFunc_filter_shared_budget", func(t *testing.T) {
		script := chain.String() + "let dup = v -> v + v;\n" +
			"from t | filter (dup s9) == s9"
		_, err := compile(script)
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "MaxExpandedASTNodes") {
			t.Fatalf("inlineFunc dup filter err = %v, want MaxExpandedASTNodes error", err)
		}
	})

	// Zero-arg user func returning a near-cap scalar must not double-charge it.
	t.Run("inlineFunc_zero_arg_scalar_no_double_charge", func(t *testing.T) {
		script := chain.String() + "let get_s10 = -> s10;\n" +
			"from t | filter get_s10 == 1"
		if _, err := compile(script); err != nil {
			t.Fatalf("get_s10 unexpectedly failed: %v", err)
		}
	})

	// Function combining a param and a bound scalar must not double-charge either.
	t.Run("inlineFunc_param_plus_scalar_no_double_charge", func(t *testing.T) {
		script := chain.String() + "let add_s9 = v -> v + s9;\n" +
			"from t | filter (add_s9 s8) == 1"
		if _, err := compile(script); err != nil {
			t.Fatalf("add_s9 s8 unexpectedly failed: %v", err)
		}
	})

	// Nested inlineFunc calls must account for exact IR nodes without double-charging.
	t.Run("inlineFunc_nested_dup_exact_budget", func(t *testing.T) {
		script := chain.String() + "let dup = x -> x + x;\n" +
			"let f = v -> (dup v) + 1;\n" +
			"from t | select { a = (f s8), b = s8, c = s8 }"
		if _, err := compile(script); err != nil {
			t.Fatalf("nested dup select unexpectedly failed: %v", err)
		}
	})

	// Unpaid literal arguments discarded by a helper must not offset newly introduced body literals.
	t.Run("inlineFunc_discarded_literal_arg_no_free_credit", func(t *testing.T) {
		var lit strings.Builder
		lit.WriteString("1")
		for range 1000 {
			lit.WriteString(" + 1")
		}
		script := "let discard = x -> 1;\n" +
			"let f = v -> (discard v) + " + lit.String() + ";\n" +
			"from t | select { a1 = (f (" + lit.String() + ")), a2 = (f (" + lit.String() + ")), a3 = (f (" + lit.String() + ")) }"
		_, err := compile(script)
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "MaxExpandedASTNodes") {
			t.Fatalf("discarded literal arg err = %v, want MaxExpandedASTNodes error", err)
		}
	})

	// A scalar let RHS calling a user function with 80 nested macro expansions must not double-charge MaxInlineExpansions (128).
	t.Run("let_scalar_no_double_inline_count", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("let one = -> 1;\n")
		sb.WriteString("let add_ones = x -> x")
		for range 80 {
			sb.WriteString(" + one")
		}
		sb.WriteString(";\nlet total = add_ones 0;\n")
		if _, err := compile(sb.String()); err != nil {
			t.Fatalf("let scalar with 80 macro expansions failed: %v", err)
		}
	})

	// Speculative pipeline probe inside relationValue must not double-charge inlineCount on non-pipeline calls.
	t.Run("let_non_pipeline_call_no_double_inline_count", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("let one = -> 1;\n")
		sb.WriteString("let add_ones = x -> x")
		for range 80 {
			sb.WriteString(" + one")
		}
		sb.WriteString(";\nlet total = coalesce null (add_ones 0);\n")
		if _, err := compile(sb.String()); err != nil {
			t.Fatalf("coalesce with 80 macro expansions failed: %v", err)
		}
	})
}

func TestInsertSegmentKeysAndDuplicates(t *testing.T) {
	prov := fakeProvider{
		"csv_dots": {
			{Name: "a.b", Type: ir.TypeText, Segments: []string{"a.b"}},
			{Name: "a", Type: ir.TypeComposite, Fields: []ir.Column{
				{Name: "b", Type: ir.TypeInt, FieldID: 1},
			}},
		},
		"items": {
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "name", Type: ir.TypeText},
		},
	}

	t.Run("distinct_quoted_vs_composite_across_rows", func(t *testing.T) {
		stmt, err := syntax.ParseStatement(
			"insert csv_dots [{ `a.b` = \"txt\", a.b = 1 }, { a.b = 2, `a.b` = \"txt2\" }]",
		)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		res, err := LowerStatement(stmt, prov)
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		ins := res.(*ir.InsertStmt)
		if len(ins.Columns) != 2 {
			t.Fatalf("len(Columns) = %d (%v), want 2", len(ins.Columns), ins.Columns)
		}
		// Verify column segments stay distinct.
		segLens := []int{len(ins.ColumnSegments[0]), len(ins.ColumnSegments[1])}
		if segLens[0] == segLens[1] {
			t.Fatalf("ColumnSegments collapsed: %v", ins.ColumnSegments)
		}
		for ri, row := range ins.Rows {
			for ci, segs := range ins.ColumnSegments {
				if len(segs) == 1 {
					if lit, ok := row[ci].(*ir.Literal); !ok || lit.Type != ir.TypeText {
						t.Fatalf("row %d quoted `a.b` = %#v, want text literal", ri, row[ci])
					}
				} else {
					if lit, ok := row[ci].(*ir.Literal); !ok || lit.Type != ir.TypeInt {
						t.Fatalf("row %d composite a.b = %#v, want int literal", ri, row[ci])
					}
				}
			}
		}
	})

	t.Run("duplicate_column_in_single_row", func(t *testing.T) {
		stmt, err := syntax.ParseStatement("insert items [{ id = 1, id = 2 }]")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := LowerStatement(stmt, prov); !errors.Is(err, ErrDuplicateName) {
			t.Fatalf("err = %v, want ErrDuplicateName", err)
		}
	})

	t.Run("case_folded_across_rows", func(t *testing.T) {
		stmt, err := syntax.ParseStatement("insert items [{ id = 1, name = \"a\" }, { ID = 2, NAME = \"b\" }]")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		res, err := LowerStatement(stmt, prov)
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		ins := res.(*ir.InsertStmt)
		if len(ins.Columns) != 2 {
			t.Fatalf("Columns = %v, want 2 merged columns", ins.Columns)
		}
		for ri, row := range ins.Rows {
			for ci, cell := range row {
				if cell == nil {
					t.Fatalf("row %d col %d (%s) is nil", ri, ci, ins.Columns[ci])
				}
			}
		}
	})

	t.Run("conflict_targets_distinct_quoted_vs_composite", func(t *testing.T) {
		stmt, err := syntax.ParseStatement(
			"insert csv_dots [{ `a.b` = \"x\", a.b = 1 }] on conflict { `a.b`, a.b } do nothing",
		)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, err = LowerStatement(stmt, prov)
		if errors.Is(err, ErrDuplicateName) {
			t.Fatalf("conflict target falsely reported ErrDuplicateName: %v", err)
		}
	})

	t.Run("constraint_set_matches_rejects_duplicate_target_keys", func(t *testing.T) {
		if constraintSetMatches([]string{"a.b", "c"}, []string{"a.b", "a.b"}) {
			t.Fatal("constraintSetMatches falsely matched (a.b, c) with [a.b, a.b]")
		}
	})
}

func TestNullNormalizationBoundAndParam(t *testing.T) {
	prov := usersProvider()
	cases := []struct {
		name   string
		script string
		check  func(t *testing.T, tr ir.Transform)
	}{
		{
			name:   "let_null_eq",
			script: "let n = null;\nfrom users | filter name == n",
			check: func(t *testing.T, tr ir.Transform) {
				f := tr.(*ir.Filter)
				isn, ok := f.Predicate.(*ir.IsNull)
				if !ok || isn.Not {
					t.Fatalf("predicate = %#v, want *ir.IsNull{Not:false}", f.Predicate)
				}
			},
		},
		{
			name:   "let_null_neq",
			script: "let n = null;\nfrom users | filter name != n",
			check: func(t *testing.T, tr ir.Transform) {
				f := tr.(*ir.Filter)
				isn, ok := f.Predicate.(*ir.IsNull)
				if !ok || !isn.Not {
					t.Fatalf("predicate = %#v, want *ir.IsNull{Not:true}", f.Predicate)
				}
			},
		},
		{
			name:   "let_null_eq_self",
			script: "let n = null;\nfrom users | filter n == n",
			check: func(t *testing.T, tr ir.Transform) {
				f := tr.(*ir.Filter)
				lit, ok := f.Predicate.(*ir.Literal)
				if !ok || lit.Type != ir.TypeBool || lit.Value != true {
					t.Fatalf("predicate = %#v, want literal true", f.Predicate)
				}
			},
		},
		{
			name:   "syntax_null_eq_let_null",
			script: "let n = null;\nfrom users | filter null == n",
			check: func(t *testing.T, tr ir.Transform) {
				f := tr.(*ir.Filter)
				lit, ok := f.Predicate.(*ir.Literal)
				if !ok || lit.Type != ir.TypeBool || lit.Value != true {
					t.Fatalf("predicate = %#v, want literal true", f.Predicate)
				}
			},
		},
		{
			name:   "let_null_neq_syntax_null",
			script: "let n = null;\nfrom users | filter n != null",
			check: func(t *testing.T, tr ir.Transform) {
				f := tr.(*ir.Filter)
				lit, ok := f.Predicate.(*ir.Literal)
				if !ok || lit.Type != ir.TypeBool || lit.Value != false {
					t.Fatalf("predicate = %#v, want literal false", f.Predicate)
				}
			},
		},
		{
			name:   "func_param_null_eq",
			script: "let my_eq = a b -> a == b;\nfrom users | filter (my_eq name null)",
			check: func(t *testing.T, tr ir.Transform) {
				f := tr.(*ir.Filter)
				isn, ok := f.Predicate.(*ir.IsNull)
				if !ok || isn.Not {
					t.Fatalf("predicate = %#v, want *ir.IsNull{Not:false}", f.Predicate)
				}
			},
		},
		{
			name:   "func_param_null_eq_syntax_null",
			script: "let my_eq = a b -> a == b;\nfrom users | filter (my_eq null null)",
			check: func(t *testing.T, tr ir.Transform) {
				f := tr.(*ir.Filter)
				lit, ok := f.Predicate.(*ir.Literal)
				if !ok || lit.Type != ir.TypeBool || lit.Value != true {
					t.Fatalf("predicate = %#v, want literal true", f.Predicate)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := syntax.ParseStatements(tc.script)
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
			p := last.(*ir.PipelineStmt).Pipeline
			if len(p.Transforms) != 1 {
				t.Fatalf("len(Transforms) = %d, want 1", len(p.Transforms))
			}
			tc.check(t, p.Transforms[0])
		})
	}
}

func TestInlineFuncLexicalParamScoping(t *testing.T) {
	// Table has column x only (no column a), so g's free reference to a must NOT capture f's parameter a.
	prov := fakeProvider{
		"nums": {{Name: "x", Type: ir.TypeInt}},
	}
	script := "let g = b -> a + b;\nlet f = a -> (g 1);\nfrom nums | filter (f 10) == 11"
	stmts, err := syntax.ParseStatements(script)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	env := NewEnv()
	for i, st := range stmts {
		_, err = LowerStatementEnv(st, prov, env)
		if i < len(stmts)-1 && err != nil {
			t.Fatalf("lower stmt %d: %v", i, err)
		}
	}
	if !errors.Is(err, ErrColumnNotFound) {
		t.Fatalf("err = %v, want ErrColumnNotFound (f's param a leaked into g)", err)
	}
}

func TestWindowCallShadowingAndFieldAccess(t *testing.T) {
	prov := fakeProvider{
		"t": {
			{Name: "count", Type: ir.TypeInt},
			{Name: "addr", Type: ir.TypeComposite, Fields: []ir.Column{
				{Name: "city", Type: ir.TypeText, FieldID: 1},
			}},
		},
	}

	t.Run("unquoted_column_shadows_count_in_derive", func(t *testing.T) {
		st, err := syntax.ParsePipeline("from t | derive { d = count * 2 }")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		p, err := Resolve(st, prov)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if _, ok := p.Transforms[0].(*ir.Derive); !ok {
			t.Fatalf("transform = %T, want *ir.Derive", p.Transforms[0])
		}
	})

	t.Run("quoted_column_shadows_count_in_derive", func(t *testing.T) {
		st, err := syntax.ParsePipeline("from t | derive { d = `count` * 2 }")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		p, err := Resolve(st, prov)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if _, ok := p.Transforms[0].(*ir.Derive); !ok {
			t.Fatalf("transform = %T, want *ir.Derive", p.Transforms[0])
		}
	})

	t.Run("create_index_on_count_column", func(t *testing.T) {
		st, err := syntax.ParseStatement("create index idx_c on t { (count) }")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := LowerStatement(st, prov); err != nil {
			t.Fatalf("lower: %v", err)
		}
	})

	t.Run("resolve_table_expr_on_count_column", func(t *testing.T) {
		e, err := ResolveTableExpr(&syntax.IdentExpr{Name: "count"}, "t", prov["t"], prov)
		if err != nil {
			t.Fatalf("ResolveTableExpr: %v", err)
		}
		if _, ok := e.(*ir.ColumnRef); !ok {
			t.Fatalf("expr = %T, want *ir.ColumnRef", e)
		}
	})

	t.Run("field_access_on_window_call_is_window_derive", func(t *testing.T) {
		st, err := syntax.ParsePipeline("from t | derive { c = (lag addr).city }")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		sc := &scope{provider: prov, columns: prov["t"], source: "t", sourceCols: prov["t"]}
		call := st.Calls[1].(*syntax.CallExpr)
		assigns, err := assignmentsFromArgs(call.Args)
		if err != nil {
			t.Fatalf("assignmentsFromArgs: %v", err)
		}
		if !sc.isWindowCall(assigns[0].Value) {
			t.Fatalf("isWindowCall((lag addr).city) = false, want true")
		}
		// create index and ResolveTableExpr must reject (lag addr).city as a window expression.
		idxStmt, err := syntax.ParseStatement("create index idx_w on t { ((lag addr).city) }")
		if err != nil {
			t.Fatalf("parse index: %v", err)
		}
		if _, err := LowerStatement(
			idxStmt, prov,
		); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "window") {
			t.Fatalf("create index err = %v, want window ErrInvalidArgument", err)
		}
		if _, err := ResolveTableExpr(
			assigns[0].Value, "t", prov["t"], prov,
		); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "window") {
			t.Fatalf("ResolveTableExpr err = %v, want window ErrInvalidArgument", err)
		}
	})
}

func TestWindowDeriveSyntheticColumnCollision(t *testing.T) {
	for _, tc := range []struct {
		name string
		cols []ir.Column
		want int
	}{
		{
			name: "lowercase_win_0",
			cols: []ir.Column{{Name: "__win_0", Type: ir.TypeInt}, {Name: "x", Type: ir.TypeInt}},
			want: 2,
		},
		{
			name: "uppercase_WIN_0",
			cols: []ir.Column{{Name: "__WIN_0", Type: ir.TypeInt}, {Name: "x", Type: ir.TypeInt}},
			want: 2,
		},
		{
			name: "duplicate_win_0",
			cols: []ir.Column{
				{Name: "__win_0", Type: ir.TypeInt},
				{Name: "__win_0", Type: ir.TypeInt},
				{Name: "x", Type: ir.TypeInt},
			},
			want: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := fakeProvider{"t": tc.cols}
			st, err := syntax.ParsePipeline("from t | derive { d = x - (lag x) }")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			p, err := Resolve(st, prov)
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			win, ok := p.Transforms[0].(*ir.Window)
			if !ok {
				t.Fatalf("transform[0] = %T, want *ir.Window", p.Transforms[0])
			}
			if strings.EqualFold(win.Assignments[0].Name, "__win_0") {
				t.Fatalf("synthetic window column collided with existing column: %q", win.Assignments[0].Name)
			}
			sel, ok := p.Transforms[1].(*ir.Select)
			if !ok {
				t.Fatalf("transform[1] = %T, want *ir.Select", p.Transforms[1])
			}
			bin, ok := sel.Fields[tc.want].(*ir.Binary)
			if !ok || bin.Op != token.TokenMinus {
				t.Fatalf("sel.Fields[%d] = %#v, want Binary minus", tc.want, sel.Fields[tc.want])
			}
			ref, ok := bin.Right.(*ir.ColumnRef)
			if !ok || ref.Index != tc.want || strings.EqualFold(ref.Name, "__win_0") {
				t.Fatalf("lag ref = %#v, want ColumnRef{Index:%d, Name!=__win_0}", bin.Right, tc.want)
			}
		})
	}
}

func TestFromInvalidFieldAccessPath(t *testing.T) {
	prov := usersProvider()
	for _, q := range []string{
		"from (1).users",
		"from [1].users",
	} {
		t.Run(q, func(t *testing.T) {
			st, err := syntax.ParsePipeline(q)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if _, err := Resolve(st, prov); !errors.Is(err, ErrPipelineSource) {
				t.Fatalf("err = %v, want ErrPipelineSource", err)
			}
		})
	}
}
