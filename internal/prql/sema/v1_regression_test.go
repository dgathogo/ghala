package sema

import (
	"errors"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/parser"
)

type errorSchemaProvider struct {
	*v1Provider
	schemaErr error
}

func (e *errorSchemaProvider) Schema(name string) ([]ir.Column, error) {
	if e.schemaErr != nil {
		return nil, e.schemaErr
	}
	return e.v1Provider.Schema(name)
}

// Regression test for exponential DAG expansion in AST/IR macro inlining.
func TestRegressionExponentialMacroDAGBounded(t *testing.T) {
	prov := richV1Provider()
	env := NewEnv()
	decl, err := parser.ParseStatement(`let d = x -> x + x`)
	if err != nil {
		t.Fatalf("parse decl: %v", err)
	}
	if _, err := LowerStatementEnv(decl, prov, env); err != nil {
		t.Fatalf("lower decl: %v", err)
	}

	// Build 22-deep nested calls: d (d (... id ...)) -> 2^22 = 4M nodes if unguarded.
	expr := "id"
	for range 22 {
		expr = "(d " + expr + ")"
	}

	for _, q := range []string{
		"from users | derive { y = " + expr + " }",
		"from users | filter " + expr + " > 0",
	} {
		st, err := parser.ParseStatement(q)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		start := time.Now()
		_, err = LowerStatementEnv(st, prov, env)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for exponential DAG, got %v", err)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("exponential DAG took %v (>200ms), guard failed to short-circuit", elapsed)
		}
	}
}

// Regression tests for composite window & aggregate expressions.
func TestRegressionCompositeWindowAndAggregateTyping(t *testing.T) {
	prov := richV1Provider()

	for _, bad := range []string{
		`from users | sort { id } | derive { bad = (role == (lag ticket_state)) }`,
		`from users | aggregate { bad = ((min role) == (max ticket_state)) }`,
		`from users | derive { bad = (id ~ "1" || count > 0) }`,
		`from users | aggregate { bad = ((min id) ~ "1") }`,
	} {
		st, err := parser.ParsePipeline(bad)
		if err != nil {
			t.Fatalf("parse %q: %v", bad, err)
		}
		if _, err := Resolve(st, prov); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%q: err = %v, want ErrTypeMismatch", bad, err)
		}
	}

	// Coerced enum literal and IsNull inside composite window & aggregate expressions.
	p, err := Resolve(
		mustParsePipeline(
			t,
			`from users | derive { ok = (role == "admin" || count > 0), n = (name == null && count > 0) }`,
		),
		prov,
	)
	if err != nil {
		t.Fatalf("resolve composite window: %v", err)
	}
	sel := p.Transforms[1].(*ir.Select)
	// Field 14 is `ok`: (role == EnumRef("admin")) || (__win_0 > 0)
	okBin := sel.Fields[len(sel.Fields)-2].(*ir.Binary)
	eqBin := okBin.Left.(*ir.Binary)
	if _, ok := eqBin.Right.(*ir.EnumRef); !ok {
		t.Errorf("composite window enum literal = %T, want *ir.EnumRef", eqBin.Right)
	}
	// Field 15 is `n`: (IsNull(name)) && (__win_1 > 0)
	nBin := sel.Fields[len(sel.Fields)-1].(*ir.Binary)
	if _, ok := nBin.Left.(*ir.IsNull); !ok {
		t.Errorf("composite window == null = %T, want *ir.IsNull", nBin.Left)
	}

	// Aggregate == null -> *ir.IsNull and synthetic TypeName/EnumID propagation.
	pa, err := Resolve(
		mustParsePipeline(t, `from users | aggregate { n = ((sum id) == null), r = ((min role) == "admin") }`),
		prov,
	)
	if err != nil {
		t.Fatalf("resolve composite agg: %v", err)
	}
	aggSel := pa.Transforms[1].(*ir.Select)
	if _, ok := aggSel.Fields[0].(*ir.IsNull); !ok {
		t.Errorf("composite agg == null = %T, want *ir.IsNull", aggSel.Fields[0])
	}
	rEq := aggSel.Fields[1].(*ir.Binary)
	if _, ok := rEq.Right.(*ir.EnumRef); !ok {
		t.Errorf("composite agg enum literal = %T, want *ir.EnumRef", rEq.Right)
	}
}

// Regression tests for coalesce type-family enforcement.
func TestRegressionCoalesceTypeFamily(t *testing.T) {
	prov := richV1Provider()
	for _, bad := range []string{
		`from users | derive { x = role ?? 42 }`,
		`from users | derive { x = id ?? "hello" }`,
		`from users | derive { x = coalesce role 42 }`,
	} {
		if _, err := Resolve(mustParsePipeline(t, bad), prov); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%q: err = %v, want ErrTypeMismatch", bad, err)
		}
	}
}

// Regression tests for insert, on conflict do update, and update type identity & coercion.
func TestRegressionDMLTypeIdentityAndCompositeConflict(t *testing.T) {
	prov := richV1Provider()

	for _, bad := range []string{
		`insert users [ { id = 1, role = 42 } ]`,
		`insert users [ { id = 1, role = ticketstate.open } ]`,
		`insert users [ { id = 1 } ] on conflict id do update { role = 42 }`,
		`insert users [ { id = 1 } ] on conflict id do update { role = ticketstate.open }`,
		`from users | filter id == 1 | update { role = 42 }`,
		`from users | filter id == 1 | update { role = ticketstate.open }`,
	} {
		st, err := parser.ParseStatement(bad)
		if err != nil {
			t.Fatalf("parse %q: %v", bad, err)
		}
		if _, err := LowerStatement(st, prov); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%q: err = %v, want ErrTypeMismatch", bad, err)
		}
	}

	// Composite field in on conflict do update + enum literal & Param propagation.
	insSt, err := parser.ParseStatement(
		`insert users [ { id = 1, role = $1 } ] on conflict id do update { addr.city = excluded.addr.city, role = "admin" }`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	insIR, err := LowerStatement(insSt, prov)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	ins := insIR.(*ir.InsertStmt)
	p := ins.Rows[0][1].(*ir.Param)
	if p.Type != ir.TypeEnum || p.TypeName != "userrole" || p.EnumID != 10 {
		t.Errorf("insert param = %+v, want TypeEnum/userrole/10", p)
	}
	if _, ok := ins.Conflict.Assignments[1].Value.(*ir.EnumRef); !ok {
		t.Errorf("do update enum literal = %T, want *ir.EnumRef", ins.Conflict.Assignments[1].Value)
	}

	updSt, err := parser.ParseStatement(`from users | filter id == 1 | update { role = "member", backup_role = $1 }`)
	if err != nil {
		t.Fatalf("parse update: %v", err)
	}
	updIR, err := LowerStatement(updSt, prov)
	if err != nil {
		t.Fatalf("lower update: %v", err)
	}
	upd := updIR.(*ir.UpdateStmt)
	if _, ok := upd.Assignments[0].Value.(*ir.EnumRef); !ok {
		t.Errorf("update enum literal = %T, want *ir.EnumRef", upd.Assignments[0].Value)
	}
	up := upd.Assignments[1].Value.(*ir.Param)
	if up.Type != ir.TypeEnum || up.TypeName != "userrole" || up.EnumID != 10 {
		t.Errorf("update param = %+v, want TypeEnum/userrole/10", up)
	}
}

// Regression tests for create index key/include validation & text index TypeText check.
func TestRegressionCreateIndexValidation(t *testing.T) {
	prov := richV1Provider()

	for _, bad := range []string{
		`create index on users { email, email }`,
		`create index on users { email } include { name, name }`,
		`create index on users { missing_col }`,
		`create index on users { email } include { missing_col }`,
		`create text index on docs { id }`,
	} {
		st, err := parser.ParseStatement(bad)
		if err != nil {
			t.Fatalf("parse %q: %v", bad, err)
		}
		if _, err := LowerStatement(st, prov); err == nil {
			t.Errorf("%q succeeded, want error", bad)
		}
	}

	// Non-not-found SchemaProvider error must propagate.
	ioErr := errors.New("corrupt catalog page")
	errProv := &errorSchemaProvider{v1Provider: prov, schemaErr: ioErr}
	st, err := parser.ParseStatement(`create index on users { email }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(st, errProv); !errors.Is(err, ioErr) {
		t.Errorf("err = %v, want ioErr propagation", err)
	}
}

// Regression tests for expandUserFuncsAST coverage & nested pipeline root calls.
func TestRegressionExpandUserFuncsAndNestedPipelineRoot(t *testing.T) {
	prov := richV1Provider()
	env := NewEnv()
	for _, decl := range []string{
		`let top_users = n -> (from users | take n)`,
		`let id_fn = x -> x`,
		`let five = -> 5`,
		`let greeting = -> name`,
	} {
		st, err := parser.ParseStatement(decl)
		if err != nil {
			t.Fatalf("parse %q: %v", decl, err)
		}
		if _, err := LowerStatementEnv(st, prov, env); err != nil {
			t.Fatalf("lower %q: %v", decl, err)
		}
	}

	// Nested pipeline call starting with a user-defined relation function.
	st, err := parser.ParseStatement(`from (top_users 5 | filter id > 0) | select { id }`)
	if err != nil {
		t.Fatalf("parse nested root: %v", err)
	}
	out, err := LowerStatementEnv(st, prov, env)
	if err != nil {
		t.Fatalf("lower nested root: %v", err)
	}
	ps := out.(*ir.PipelineStmt)
	if ps.Pipeline.Subquery == nil || ps.Pipeline.Subquery.Source != "users" {
		t.Errorf("nested root subquery = %#v, want inlined users", ps.Pipeline.Subquery)
	}

	// User function inside FieldAccess, Range, FString in a window derive.
	st2, err := parser.ParseStatement(
		`from users | derive { c = (id_fn addr).city, s = f"{greeting}", r = (id_fn 1)..(id_fn 3), tot = sum id }`,
	)
	if err != nil {
		t.Fatalf("parse exprs: %v", err)
	}
	if _, err := LowerStatementEnv(st2, prov, env); err != nil {
		t.Fatalf("lower user funcs in FieldAccess/Range/FString: %v", err)
	}
}

// Regression tests for multi-segment subquery/table joins & quoted dot preservation.
func TestRegressionJoinMultiSegmentSubqueryAndTable(t *testing.T) {
	prov := richV1Provider()
	prov.tables["information_schema.tables"] = []ir.Column{
		{Name: "table_name", Type: ir.TypeText},
	}

	// Joined subquery with alias `u` projecting composite path `addr.city`.
	p, err := Resolve(mustParsePipeline(
		t,
		`from users | join u = (from users | select { addr.city }) (this.addr.city == u.addr.city) | select { u.addr.city }`,
	), prov)
	if err != nil {
		t.Fatalf("resolve aliased subquery join: %v", err)
	}
	if got := strings.Join(p.Columns[0].Segments, "|"); got != "u|addr|city" {
		t.Errorf("joined subquery column segments = %q, want u|addr|city", got)
	}

	// Joined unaliased multi-segment table name `information_schema.tables`.
	p2, err := Resolve(mustParsePipeline(
		t,
		`from users | join information_schema.tables (this.name == information_schema.tables.table_name) | select { information_schema.tables.table_name }`,
	), prov)
	if err != nil {
		t.Fatalf("resolve multi-segment table join: %v", err)
	}
	if got := strings.Join(p2.Columns[0].Segments, "|"); got != "information_schema|tables|table_name" {
		t.Errorf("multi-segment table join segments = %q, want information_schema|tables|table_name", got)
	}

	// Backticked `a.b` in joined table remains 2 segments ["c", "a.b"], not 3 ["c", "a", "b"].
	p3, err := Resolve(mustParsePipeline(
		t,
		"from users | join c = csv_dots (this.name == c.`a.b`) | select { c.`a.b`, c.a.b }",
	), prov)
	if err != nil {
		t.Fatalf("resolve joined backticked dot: %v", err)
	}
	if got := strings.Join(p3.Columns[0].Segments, "|"); got != "c|a.b" {
		t.Errorf("c.`a.b` segments = %q, want c|a.b", got)
	}
	if got := strings.Join(p3.Columns[1].Segments, "|"); got != "c|a|b" {
		t.Errorf("c.a.b segments = %q, want c|a|b", got)
	}
}

// Regression tests for case branch validation and coercion.
func TestRegressionCaseBranchTypesAndCoercion(t *testing.T) {
	prov := richV1Provider()

	for _, bad := range []string{
		`from users | derive { x = case [ id == 1 => role, true => ticket_state ] }`,
		`from users | derive { x = case [ id == 1 => role, true => 42 ] }`,
	} {
		if _, err := Resolve(mustParsePipeline(t, bad), prov); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%q: err = %v, want ErrTypeMismatch", bad, err)
		}
	}

	p, err := Resolve(
		mustParsePipeline(t, `from users | derive { x = case [ id == 1 => "admin", true => role ] }`),
		prov,
	)
	if err != nil {
		t.Fatalf("resolve case enum coercion: %v", err)
	}
	d := p.Transforms[0].(*ir.Derive)
	c := d.Assignments[0].Value.(*ir.Case)
	if c.Type != ir.TypeEnum {
		t.Errorf("case type = %s, want enum", c.Type)
	}
	if _, ok := c.Branches[0].Value.(*ir.EnumRef); !ok {
		t.Errorf("case branch 0 = %T, want *ir.EnumRef", c.Branches[0].Value)
	}
}

// Regression tests for alter table add check constraint validation.
func TestRegressionAlterTableAddCheckValidation(t *testing.T) {
	prov := richV1Provider()

	for _, tc := range []struct {
		query   string
		wantErr error
	}{
		{`alter table users add age = int check (age + 1)`, ErrInvalidArgument},
		{`alter table users add age = int check (missing > 0)`, ErrInvalidArgument},
		{`alter table users add age = int check (age > id)`, nil},
	} {
		st, err := parser.ParseStatement(tc.query)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.query, err)
		}
		_, err = LowerStatement(st, prov)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("%q: err = %v, want %v", tc.query, err, tc.wantErr)
			}
		} else if err != nil {
			t.Errorf("%q: unexpected err = %v", tc.query, err)
		}
	}
}

// Regression tests for discrete segment preservation, select exclusions, and relation/default checks.
func TestRegressionSegmentsSelectExcludeAndMinors(t *testing.T) {
	prov := richV1Provider()

	// select !{ c.`a.b` } excludes ONLY ["c", "a.b"], NOT ["c", "a", "b"] (or `a.b` vs a.b).
	p, err := Resolve(
		mustParsePipeline(t, "from csv_dots | join c = csv_dots (this.`a.b` == c.`a.b`) | select !{ `a.b` }"),
		prov,
	)
	if err != nil {
		t.Fatalf("resolve select !: %v", err)
	}
	for _, col := range p.Columns {
		if len(col.Segments) == 1 && col.Segments[0] == "a.b" {
			t.Errorf("`a.b` should have been excluded, columns=%+v", p.Columns)
		}
	}
	// select !{ c.a } excludes composite column `c.a` (2 segments) without touching `c.`a.b`` (`["c", "a.b"]`).
	p2, err := Resolve(
		mustParsePipeline(t, "from csv_dots | join c = csv_dots (this.`a.b` == c.`a.b`) | select !{ c.a }"),
		prov,
	)
	if err != nil {
		t.Fatalf("resolve select ! c.a: %v", err)
	}
	foundCAB := false
	for _, col := range p2.Columns {
		if strings.Join(col.Segments, "|") == "c|a.b" {
			foundCAB = true
		}
		if strings.Join(col.Segments, "|") == "c|a" {
			t.Errorf("c.a should have been excluded")
		}
	}
	if !foundCAB {
		t.Errorf("c.`a.b` was wrongly excluded by `select !{ c.a }`")
	}

	// RootQuoted propagated in resolveSelectExclude.
	pRQ, err := Resolve(mustParsePipeline(t, `from shadow_cols | select !{ id } | select { tier.code }`), prov)
	if err != nil {
		t.Fatalf("resolve after select!: %v", err)
	}
	if ref := pRQ.Transforms[1].(*ir.Select).Fields[0].(*ir.ColumnRef); !ref.RootQuoted {
		t.Errorf("RootQuoted lost across select!: %+v", ref)
	}

	// Quoted `r1` does not inline `let r1`, and chained `let r2 = r1` works.
	env2 := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let r1 = (from docs)`), prov, env2); err != nil {
		t.Fatalf("bind r1: %v", err)
	}
	ls2, err := LowerStatementEnv(mustParseStmt(t, `let r2 = r1`), prov, env2)
	if err != nil {
		t.Fatalf("bind r2: %v", err)
	}
	if l, ok := ls2.(*ir.LetStmt); !ok || !l.Relation {
		t.Errorf("chained let r2 = r1 = %#v, want LetStmt{Relation:true}", ls2)
	}
	// Quoted `r1` must resolve as base table lookup (fail table not found), not inline `let r1`.
	if _, err := LowerStatementEnv(mustParseStmt(t, "from `r1`"), prov, env2); err == nil {
		t.Errorf("from `r1` should not inline `let r1` when quoted")
	}

	// Typed default validation & enum coercion in create table.
	if _, err := LowerStatement(
		mustParseStmt(t, `create table t { r = userrole default ticketstate.open }`),
		prov,
	); !errors.Is(
		err,
		ErrTypeMismatch,
	) {
		t.Errorf("cross-enum default err = %v, want ErrTypeMismatch", err)
	}
	if _, err := LowerStatement(mustParseStmt(t, `create table t { r = userrole default "admin" }`), prov); err != nil {
		t.Errorf("enum text default failed: %v", err)
	}

	// Multi-segment weights rejected.
	if _, err := Resolve(mustParsePipeline(t, `from docs | search "go" weights:{ a.b = 1.0 }`), prov); err == nil {
		t.Errorf("multi-segment search weight succeeded, want error")
	}

	// Ensure CreateIndexStmt deduplicated IsText (compile-time check).
	_ = (&ir.CreateIndexStmt{IsText: true}).IsText
	_ = (&ast.CreateTableStmt{}).Name
}

func TestRegressionCompositeCallsAndContainers(t *testing.T) {
	prov := richV1Provider()
	env := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let sum_id = -> sum id`), prov, env); err != nil {
		t.Fatalf("bind sum_id: %v", err)
	}

	for _, okQuery := range []string{
		`from users | derive { x = coalesce (lag name) "anon" }`,
		`from users | derive { s = f"{sum_id}" }`,
		`from users | derive { t = { a = sum id }, arr = [min id, max id], rng = (min id)..(max id) }`,
		`from users | aggregate { x = math.abs (sum id) }`,
		`from users | aggregate { x = coalesce (min id) 0 }`,
	} {
		if _, err := LowerStatementEnv(mustParseStmt(t, okQuery), prov, env); err != nil {
			t.Errorf("%q failed: %v", okQuery, err)
		}
	}

	for _, badQuery := range []string{
		`from users | derive { x = coalesce (lag name) 42 }`,
		`from users | aggregate { x = coalesce (min role) 0 }`,
	} {
		if _, err := Resolve(mustParsePipeline(t, badQuery), prov); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%q err = %v, want ErrTypeMismatch", badQuery, err)
		}
	}
}

func TestRegressionAggregateEnumAndScalarConstants(t *testing.T) {
	prov := richV1Provider()
	env := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let k = 10`), prov, env); err != nil {
		t.Fatalf("bind k: %v", err)
	}

	for _, okQuery := range []string{
		`from users | aggregate { ok = (min role == userrole.admin) }`,
		`from users | aggregate { x = coalesce (min role) userrole.admin }`,
		`from users | aggregate { x = (sum id) + k }`,
	} {
		if _, err := LowerStatementEnv(mustParseStmt(t, okQuery), prov, env); err != nil {
			t.Errorf("%q failed: %v", okQuery, err)
		}
	}

	if _, err := LowerStatementEnv(
		mustParseStmt(t, `from users | aggregate { bad = (sum id) + name }`),
		prov,
		env,
	); err == nil {
		t.Errorf("unaggregated column in aggregate succeeded, want error")
	}
}

func TestRegressionZeroArgRelationFunctions(t *testing.T) {
	prov := richV1Provider()
	env := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let top5 = -> (from users | take 5)`), prov, env); err != nil {
		t.Fatalf("bind top5: %v", err)
	}

	for _, q := range []string{
		`from top5 | select { id }`,
		`from docs | join t = top5 (==id)`,
		`from users | append top5`,
		`let copy = top5`,
		`from copy | select { id }`,
	} {
		if _, err := LowerStatementEnv(mustParseStmt(t, q), prov, env); err != nil {
			t.Errorf("%q failed: %v", q, err)
		}
	}
}

func TestRegressionInferNameQuotedSingleSegment(t *testing.T) {
	prov := richV1Provider()
	prov.tables["a"] = []ir.Column{{Name: "a.b", Type: ir.TypeText}}

	p, err := Resolve(mustParsePipeline(t, "from a | select { `a.b` }"), prov)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(p.Columns) != 1 || p.Columns[0].Name != "a.b" {
		t.Fatalf("columns = %+v, want Name=\"a.b\"", p.Columns)
	}
	sel := p.Transforms[0].(*ir.Select)
	if len(sel.Names) != 1 || sel.Names[0] != "a.b" {
		t.Fatalf("select names = %v, want [a.b]", sel.Names)
	}
}

func TestRegressionEdgeCaseGuards(t *testing.T) {
	prov := richV1Provider()

	// Recursive error inside non-ident FieldAccess parent must propagate.
	envRec := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let rec = x -> rec x`), prov, envRec); err != nil {
		t.Fatalf("bind rec: %v", err)
	}
	if _, err := LowerStatementEnv(
		mustParseStmt(t, `from users | derive { x = (rec id).city }`),
		prov,
		envRec,
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Errorf("recursive FieldAccess parent err = %v, want ErrInvalidArgument", err)
	}

	// Ambiguous column must not be shadowed by a zero-arg let function.
	envAmb := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let id = -> 1`), prov, envAmb); err != nil {
		t.Fatalf("bind id: %v", err)
	}
	if _, err := LowerStatementEnv(
		mustParseStmt(t, `from users | select { id, id } | derive { x = id + 1 }`),
		prov, envAmb,
	); !errors.Is(err, ErrAmbiguousColumn) {
		t.Errorf("ambiguous column with zero-arg let err = %v, want ErrAmbiguousColumn", err)
	}

	// FuncExpr parameter masks outer zero-arg let function of same name during AST expansion.
	envMask := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let p = -> 5`), prov, envMask); err != nil {
		t.Fatalf("bind p: %v", err)
	}
	scMask := &scope{provider: prov, env: envMask}
	fnExpr := &ast.FuncExpr{
		Params: []ast.FuncParam{{Name: "p"}},
		Body:   &ast.IdentExpr{Name: "p"},
	}
	expFn, err := scMask.expandUserFuncsAST(fnExpr)
	if err != nil {
		t.Fatalf("expand FuncExpr: %v", err)
	}
	if gotID, ok := expFn.(*ast.FuncExpr).Body.(*ast.IdentExpr); !ok || gotID.Name != "p" {
		t.Errorf("masked FuncExpr body = %#v, want parameter IdentExpr \"p\"", expFn.(*ast.FuncExpr).Body)
	}

	// Non-function let scalar DAG expansion is bounded.
	envScalar := NewEnv()
	if _, err := LowerStatementEnv(mustParseStmt(t, `let s0 = 1 + 1`), prov, envScalar); err != nil {
		t.Fatalf("bind s0: %v", err)
	}
	var scalarErr error
	for i := 1; i <= 16; i++ {
		stmt := mustParseStmt(
			t,
			strings.ReplaceAll(strings.ReplaceAll("let sCUR = sPREV + sPREV", "CUR", itoa(i)), "PREV", itoa(i-1)),
		)
		if _, err := LowerStatementEnv(stmt, prov, envScalar); err != nil {
			scalarErr = err
			break
		}
	}
	if !errors.Is(scalarErr, ErrInvalidArgument) {
		t.Errorf("exponential let scalar DAG err = %v, want ErrInvalidArgument", scalarErr)
	}

	// resolveUniqueSuffix sets RootQuoted when matching a prefixed built-in/enum root column.
	pSuff, err := Resolve(
		mustParsePipeline(t, `from docs | join date = users (this.id == date.id) | join u2 = users (==name)`),
		prov,
	)
	if err != nil {
		t.Fatalf("resolveUniqueSuffix join: %v", err)
	}
	j2 := pSuff.Transforms[1].(*ir.Join)
	binCond := j2.On.(*ir.Binary)
	if cr, ok := binCond.Left.(*ir.ColumnRef); !ok || !cr.RootQuoted {
		t.Errorf("resolveUniqueSuffix RootQuoted = false on %+v, want true", binCond.Left)
	}

	// Segment preservation in !hasComposite aggregate, derive replacement, and conflict error formatting.
	pAgg, err := Resolve(mustParsePipeline(t, "from users | aggregate { `a.b` = count id }"), prov)
	if err != nil {
		t.Fatalf("agg resolve: %v", err)
	}
	aggTr := pAgg.Transforms[0].(*ir.Aggregate)
	if len(aggTr.Assignments[0].Segments) != 1 || aggTr.Assignments[0].Segments[0] != "a.b" {
		t.Errorf("aggregate segments = %v, want [a.b]", aggTr.Assignments[0].Segments)
	}

	prov.tables["seg_clash"] = []ir.Column{{Name: "a.b", Segments: []string{"a", "b"}, Type: ir.TypeText}}
	pDer, err := Resolve(mustParsePipeline(t, "from seg_clash | derive { `a.b` = \"x\" }"), prov)
	if err != nil {
		t.Fatalf("derive resolve: %v", err)
	}
	if len(pDer.Columns) != 2 {
		t.Errorf("derive replaced 2-segment column a.b with 1-segment `a.b`; cols=%+v", pDer.Columns)
	}

	_, confErr := LowerStatement(
		mustParseStmt(t, `insert users [ { id = 1, name = "x" } ] on conflict { name } do nothing`),
		prov,
	)
	if confErr == nil || !strings.Contains(confErr.Error(), `"name"`) {
		t.Errorf("conflict target { name } err = %v, want target \"name\" in message", confErr)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func mustParsePipeline(t *testing.T, src string) *ast.PipelineStmt {
	t.Helper()
	st, err := parser.ParsePipeline(src)
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	return st
}

func mustParseStmt(t *testing.T, src string) ast.Statement {
	t.Helper()
	st, err := parser.ParseStatement(src)
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	return st
}
