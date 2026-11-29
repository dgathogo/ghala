package parser

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// Tests pipelined queries: from, filter, select, derive, sort, take, join.
//
// A pipeline is a sequence of call expressions, so these tests assert on the
// call shape rather than on dedicated transform nodes.

// calls returns the pipeline's calls as *ast.CallExpr, failing if any element is
// not a call.
func calls(t *testing.T, stmt *ast.PipelineStmt) []*ast.CallExpr {
	t.Helper()
	out := make([]*ast.CallExpr, 0, len(stmt.Calls))
	for i, c := range stmt.Calls {
		call, ok := c.(*ast.CallExpr)
		if !ok {
			t.Fatalf("call %d = %T, want *ast.CallExpr", i, c)
		}
		out = append(out, call)
	}
	return out
}

// fromArg returns the single argument of the leading `from` call.
func fromArg(t *testing.T, stmt *ast.PipelineStmt) ast.CallArg {
	t.Helper()
	cs := calls(t, stmt)
	if len(cs) == 0 || (cs[0].Func != "from" && cs[0].Func != "std.from") {
		t.Fatalf("first call = %#v, want from", stmt.Calls)
	}
	if len(cs[0].Args) != 1 {
		t.Fatalf("from args = %d, want 1", len(cs[0].Args))
	}
	return cs[0].Args[0]
}

// sourceName returns the table name of a pipeline's leading `from`, or "" when
// the source is a relation literal or subquery.
func sourceName(t *testing.T, stmt *ast.PipelineStmt) string {
	t.Helper()
	switch v := fromArg(t, stmt).Value.(type) {
	case *ast.IdentExpr:
		return v.Name
	case *ast.FieldAccessExpr:
		return v.DottedName()
	}
	return ""
}

func TestParseExplain(t *testing.T) {
	stmt, err := ParsePipeline(`explain from users | filter id == 1`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !stmt.Explain {
		t.Error("Explain not set for an explain pipeline")
	}
	if stmt.Analyze {
		t.Error("Analyze set without the modifier")
	}

	analyze, err := ParsePipeline(`explain analyze from users | filter id == 1`)
	if err != nil {
		t.Fatalf("parse analyze: %v", err)
	}
	if !analyze.Explain || !analyze.Analyze {
		t.Errorf("explain analyze: Explain=%v Analyze=%v, want both true", analyze.Explain, analyze.Analyze)
	}

	plain, err := ParsePipeline(`from users | filter id == 1`)
	if err != nil {
		t.Fatalf("parse plain: %v", err)
	}
	if plain.Explain || plain.Analyze {
		t.Errorf("Explain/Analyze set without the prefix: %v/%v", plain.Explain, plain.Analyze)
	}
}

func TestParseStatementsExplainLet(t *testing.T) {
	stmts, err := ParseStatements("explain let a = (from users | filter id == 1)\nfrom a")
	if err != nil {
		t.Fatalf("ParseStatements(explain let): %v", err)
	}
	if len(stmts) != 2 {
		t.Fatalf("len(stmts) = %d, want 2", len(stmts))
	}
	pipe, ok := stmts[1].(*ast.PipelineStmt)
	if !ok {
		t.Fatalf("stmts[1] = %T, want *ast.PipelineStmt", stmts[1])
	}
	if !pipe.Explain || pipe.Analyze {
		t.Errorf("explain let: Explain=%v Analyze=%v, want true/false", pipe.Explain, pipe.Analyze)
	}

	analyzeQuery := "explain analyze let a = (from users)\nlet b = (from orders)\nfrom a | join b (id == b.user_id)"
	analyzeStmts, err := ParseStatements(analyzeQuery)
	if err != nil {
		t.Fatalf("ParseStatements(explain analyze let): %v", err)
	}
	if len(analyzeStmts) != 3 {
		t.Fatalf("len(analyzeStmts) = %d, want 3", len(analyzeStmts))
	}
	analyzePipe, ok := analyzeStmts[2].(*ast.PipelineStmt)
	if !ok {
		t.Fatalf("analyzeStmts[2] = %T, want *ast.PipelineStmt", analyzeStmts[2])
	}
	if !analyzePipe.Explain || !analyzePipe.Analyze {
		t.Errorf("explain analyze let: Explain=%v Analyze=%v, want true/true", analyzePipe.Explain, analyzePipe.Analyze)
	}

	if _, err := ParseStatements("explain let a = 1"); err == nil {
		t.Error("expected parse error for explain let without pipeline, got nil")
	}
	if _, err := ParseStatements("explain let a = (from users)\ninsert users [ { id = 1 } ]"); err == nil {
		t.Error("expected parse error for explain let followed by DML, got nil")
	}
}

func TestParseSubquery(t *testing.T) {
	stmt, err := ParsePipeline("from (from employees | filter active == true) | select { id }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	arg := fromArg(t, stmt)
	sub, ok := arg.Value.(*ast.CallExpr)
	if !ok {
		t.Fatalf("from arg = %T, want a subquery call", arg.Value)
	}
	// The subquery is the nested call chain `filter(active == true, from(employees))`.
	if sub.Func != "filter" {
		t.Fatalf("subquery head = %q, want filter", sub.Func)
	}
	inner, ok := sub.Args[len(sub.Args)-1].Value.(*ast.CallExpr)
	if !ok || inner.Func != "from" {
		t.Fatalf("subquery input = %#v, want from(employees)", sub.Args)
	}
	if len(stmt.Calls) != 2 {
		t.Errorf("outer calls = %d, want 2", len(stmt.Calls))
	}

	// Deep nesting is bounded rather than overflowing the stack.
	deep := "from x"
	for range 600 {
		deep = "from (" + deep + ")"
	}
	if _, err := ParsePipeline(deep); err == nil {
		t.Error("expected an error for excessively nested subqueries")
	}
}

func TestParseRelationLiteral(t *testing.T) {
	stmt, err := ParsePipeline("from [{a = 1, b = false}, {a = 2, b = true}] | filter b == true")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	arg := fromArg(t, stmt)
	arr, ok := arg.Value.(*ast.ArrayExpr)
	if !ok {
		t.Fatalf("from arg = %T, want *ast.ArrayExpr", arg.Value)
	}
	if len(arr.Items) != 2 {
		t.Fatalf("relation rows = %d, want 2", len(arr.Items))
	}
	if _, ok := arr.Items[0].(*ast.TupleExpr); !ok {
		t.Errorf("row 0 = %T, want *ast.TupleExpr", arr.Items[0])
	}
	if sourceName(t, stmt) != "" {
		t.Errorf("SourceName = %q, want empty", sourceName(t, stmt))
	}
	if len(stmt.Calls) != 2 {
		t.Errorf("calls = %d, want 2", len(stmt.Calls))
	}
}

func TestParseFromAlias(t *testing.T) {
	stmt, err := ParsePipeline("from e = employees | select { e.first_name }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	arg := fromArg(t, stmt)
	if arg.Alias != "e" {
		t.Errorf("alias = %q, want e", arg.Alias)
	}
	if sourceName(t, stmt) != "employees" {
		t.Errorf("SourceName = %q, want employees", sourceName(t, stmt))
	}

	// No alias leaves Alias empty.
	stmt, err = ParsePipeline("from employees")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if arg := fromArg(t, stmt); arg.Alias != "" {
		t.Errorf("alias = %q, want empty", arg.Alias)
	}
}

func TestParseStdFrom(t *testing.T) {
	// `std.from` is the same function as `from`, resolved by name in sema.
	stmt, err := ParsePipeline("std.from users | std.take 5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	if cs[0].Func != "std.from" || cs[1].Func != "std.take" {
		t.Fatalf("calls = %q, %q; want std.from, std.take", cs[0].Func, cs[1].Func)
	}
	if sourceName(t, stmt) != "users" {
		t.Errorf("SourceName = %q, want users", sourceName(t, stmt))
	}
}

func TestParseQuotedIdentifiers(t *testing.T) {
	stmt, err := ParsePipeline("from `my table` | select { `first name`, `Case` }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sourceName(t, stmt) != "my table" {
		t.Errorf("source: got %q, want %q", sourceName(t, stmt), "my table")
	}
	cs := calls(t, stmt)
	if len(cs) != 2 {
		t.Fatalf("calls = %d, want 2", len(cs))
	}
	sel := cs[1]
	if sel.Func != "select" || len(sel.Args) != 1 {
		t.Fatalf("select = %#v", sel)
	}
	tup, ok := sel.Args[0].Value.(*ast.TupleExpr)
	if !ok || len(tup.Fields) != 2 {
		t.Fatalf("select arg = %#v, want a 2-field tuple", sel.Args[0].Value)
	}
	first, ok := tup.Fields[0].Value.(*ast.IdentExpr)
	if !ok || first.Name != "first name" {
		t.Errorf("field 0: got %#v, want ident %q", tup.Fields[0].Value, "first name")
	}
}

func TestParsePipelineBasic(t *testing.T) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sourceName(t, stmt) != "users" {
		t.Errorf("got source %q, want 'users'", sourceName(t, stmt))
	}
	cs := calls(t, stmt)
	if len(cs) != 4 {
		t.Fatalf("expected 4 calls, got %d", len(cs))
	}

	// Call 1: filter
	if cs[1].Func != "filter" || len(cs[1].Args) != 1 {
		t.Fatalf("filter call = %#v", cs[1])
	}
	bin, ok := cs[1].Args[0].Value.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenEq {
		t.Errorf("expected == predicate, got %#v", cs[1].Args[0].Value)
	}

	// Call 2: select
	if cs[2].Func != "select" {
		t.Fatalf("select call = %#v", cs[2])
	}
	tup, ok := cs[2].Args[0].Value.(*ast.TupleExpr)
	if !ok || len(tup.Fields) != 3 {
		t.Errorf("expected 3 select fields, got %#v", cs[2].Args[0].Value)
	}

	// Call 3: take
	if cs[3].Func != "take" || len(cs[3].Args) != 1 {
		t.Fatalf("take call = %#v", cs[3])
	}
	lit, ok := cs[3].Args[0].Value.(*ast.LiteralExpr)
	if !ok || lit.Value != "10" {
		t.Errorf("take arg = %#v, want literal 10", cs[3].Args[0].Value)
	}
}

func TestParsePipelineMultiline(t *testing.T) {
	input := `
from information_schema.tables
filter table_type == "BASE TABLE"
select { table_name }
take 20
`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sourceName(t, stmt) != "information_schema.tables" {
		t.Errorf("got source %q, want 'information_schema.tables'", sourceName(t, stmt))
	}
	if got := len(stmt.Calls); got != 4 {
		t.Fatalf("expected 4 calls, got %d", got)
	}
}

func TestParsePipelineDeriveAndSort(t *testing.T) {
	input := `
from orders
derive { total = price * quantity, discounted = total * 0.9 }
sort { id, -created_at }
take 5
`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cs := calls(t, stmt)
	if len(cs) != 4 {
		t.Fatalf("expected 4 calls, got %d", len(cs))
	}

	// Derive
	derive := cs[1]
	if derive.Func != "derive" {
		t.Fatalf("derive call = %#v", derive)
	}
	tup, ok := derive.Args[0].Value.(*ast.TupleExpr)
	if !ok || len(tup.Fields) != 2 {
		t.Fatalf("derive arg = %#v, want a 2-field tuple", derive.Args[0].Value)
	}
	if tup.Fields[0].Name != "total" || tup.Fields[1].Name != "discounted" {
		t.Errorf("assignments mismatch: %v", tup.Fields)
	}

	// Sort: a leading `-` is a unary negation, interpreted as descending by sema.
	sort := cs[2]
	if sort.Func != "sort" {
		t.Fatalf("sort call = %#v", sort)
	}
	st, ok := sort.Args[0].Value.(*ast.TupleExpr)
	if !ok || len(st.Fields) != 2 {
		t.Fatalf("sort arg = %#v, want a 2-field tuple", sort.Args[0].Value)
	}
	if _, ok := st.Fields[0].Value.(*ast.UnaryExpr); ok {
		t.Errorf("expected sort field 0 ASC, got a unary negation")
	}
	un, ok := st.Fields[1].Value.(*ast.UnaryExpr)
	if !ok || un.Op != token.TokenMinus {
		t.Errorf("expected sort field 1 DESC (unary -), got %#v", st.Fields[1].Value)
	}
}

func TestParsePipelineSingleItems(t *testing.T) {
	// Single field select and single derive without braces.
	input := `from users | select id | derive total = price * 2 | sort {-age} | take 1`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cs := calls(t, stmt)
	if len(cs) != 5 {
		t.Fatalf("expected 5 calls, got %d", len(cs))
	}

	if cs[1].Func != "select" || len(cs[1].Args) != 1 {
		t.Fatalf("select call = %#v", cs[1])
	}
	if _, ok := cs[1].Args[0].Value.(*ast.IdentExpr); !ok {
		t.Errorf("select arg = %#v, want an identifier", cs[1].Args[0].Value)
	}

	if cs[2].Func != "derive" || cs[2].Args[0].Alias != "total" {
		t.Fatalf("derive call = %#v, want alias total", cs[2])
	}

	if cs[3].Func != "sort" {
		t.Fatalf("sort call = %#v", cs[3])
	}
	tup, ok := cs[3].Args[0].Value.(*ast.TupleExpr)
	if !ok || len(tup.Fields) != 1 {
		t.Fatalf("sort arg = %#v, want a 1-field tuple", cs[3].Args[0].Value)
	}
	un, ok := tup.Fields[0].Value.(*ast.UnaryExpr)
	if !ok || un.Op != token.TokenMinus {
		t.Fatalf("sort field = %#v, want a unary negation", tup.Fields[0].Value)
	}
}

func TestParsePipelineSelectAlias(t *testing.T) {
	stmt, err := ParsePipeline(`from users | select { full_name = name, id }`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	sel := cs[1]
	if sel.Func != "select" {
		t.Fatalf("select call = %#v", sel)
	}
	tup, ok := sel.Args[0].Value.(*ast.TupleExpr)
	if !ok || len(tup.Fields) != 2 {
		t.Fatalf("select arg = %#v, want a 2-field tuple", sel.Args[0].Value)
	}
	if tup.Fields[0].Name != "full_name" {
		t.Errorf("field 0 alias = %q, want full_name", tup.Fields[0].Name)
	}
	if tup.Fields[1].Name != "" {
		t.Errorf("field 1 alias = %q, want empty", tup.Fields[1].Name)
	}
}

func TestParsePipelineSelectExclude(t *testing.T) {
	stmt, err := ParsePipeline(`from users | select !{name, location.zip, orders.*}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	sel := cs[1]
	if sel.Func != "select" || len(sel.Args) != 1 {
		t.Fatalf("select call = %#v", sel)
	}
	un, ok := sel.Args[0].Value.(*ast.UnaryExpr)
	if !ok || un.Op != token.TokenNot {
		t.Fatalf("select arg = %#v, want a NOT unary", sel.Args[0].Value)
	}
	tup, ok := un.Expr.(*ast.TupleExpr)
	if !ok || len(tup.Fields) != 3 {
		t.Fatalf("exclusion tuple = %#v, want 3 fields", un.Expr)
	}
	if id, ok := tup.Fields[0].Value.(*ast.IdentExpr); !ok || id.Name != "name" {
		t.Errorf("excluded[0] = %#v, want name", tup.Fields[0].Value)
	}
	if fa, ok := tup.Fields[1].Value.(*ast.FieldAccessExpr); !ok ||
		fa.DottedName() != "location.zip" {
		t.Errorf("excluded[1] = %#v, want location.zip", tup.Fields[1].Value)
	}
	if fa, ok := tup.Fields[2].Value.(*ast.FieldAccessExpr); !ok || fa.DottedName() != "orders.*" {
		t.Errorf("excluded[2] = %#v, want orders.*", tup.Fields[2].Value)
	}
}

func TestParsePipelineSelectNotExpr(t *testing.T) {
	// `!` without a tuple is the NOT operator, not exclusion.
	stmt, err := ParsePipeline(`from users | select !is_active`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	sel := cs[1]
	if sel.Func != "select" || len(sel.Args) != 1 {
		t.Fatalf("select call = %#v", sel)
	}
	un, ok := sel.Args[0].Value.(*ast.UnaryExpr)
	if !ok || un.Op != token.TokenNot {
		t.Fatalf("select arg = %#v, want a NOT unary", sel.Args[0].Value)
	}
	if _, ok := un.Expr.(*ast.IdentExpr); !ok {
		t.Errorf("NOT operand = %#v, want an identifier", un.Expr)
	}
}

func TestParsePipelineTakeRanges(t *testing.T) {
	// The parser only recognizes the shape; the offset/limit arithmetic lives in
	// sema.
	tests := []struct {
		input   string
		isRange bool
	}{
		{"from t | take 10", false},
		{"from t | take 101..110", true},
		{"from t | take 5..", true},
		{"from t | take ..10", true},
		{"from t | take 1..1", true},
	}
	for _, tt := range tests {
		stmt, err := ParsePipeline(tt.input)
		if err != nil {
			t.Fatalf("parse %q: %v", tt.input, err)
		}
		cs := calls(t, stmt)
		if cs[1].Func != "take" || len(cs[1].Args) != 1 {
			t.Fatalf("%q: take call = %#v", tt.input, cs[1])
		}
		_, isRange := cs[1].Args[0].Value.(*ast.RangeExpr)
		if isRange != tt.isRange {
			t.Errorf(
				"%q: take arg = %T, isRange = %v, want %v",
				tt.input,
				cs[1].Args[0].Value,
				isRange,
				tt.isRange,
			)
		}
	}
}

// TestParseStatementsMultiplePipelines locks in PRQL's rule that a line break
// does not act as a pipe before a new statement, which starts with `let` or
// `from`: two pipelines on separate lines are two statements, not one.
func TestParseStatementsMultiplePipelines(t *testing.T) {
	input := "from users | take 5\nfrom orders | take 5"
	stmts, err := ParseStatements(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stmts) != 2 {
		t.Fatalf("got %d statements, want 2", len(stmts))
	}
	for i, want := range []string{"users", "orders"} {
		pipe, ok := stmts[i].(*ast.PipelineStmt)
		if !ok {
			t.Fatalf("statement %d = %T, want *ast.PipelineStmt", i, stmts[i])
		}
		if got := sourceName(t, pipe); got != want {
			t.Errorf("statement %d source = %q, want %q", i, got, want)
		}
	}
}

// TestParsePipelineRejectsSecondStatement locks in that the single-pipeline
// entry point rejects a second statement rather than silently dropping it.
func TestParsePipelineRejectsSecondStatement(t *testing.T) {
	if _, err := ParsePipeline("from users\nfrom orders"); err == nil {
		t.Fatal("expected an error for a second statement")
	}
}

func TestParsePipelinePrqlHeader(t *testing.T) {
	input := "prql target:sql.sqlite\n\nfrom users | take 5"
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sourceName(t, stmt) != "users" || len(stmt.Calls) != 2 {
		t.Fatalf("stmt = %#v, want `from users | take 5`", stmt)
	}

	stmts, err := ParseStatements(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("statements = %d, want 1", len(stmts))
	}
}

// TestParsePrqlHeaderOnlySkippedOnce guards against a double header skip: after a
// leading `prql` header is consumed, a later `prql` is an ordinary identifier, so
// ParsePipeline and ParseStatement must agree on the input.
func TestParsePrqlHeaderOnlySkippedOnce(t *testing.T) {
	input := "prql\nprql"
	if _, err := ParsePipeline(input); err != nil {
		t.Fatalf("ParsePipeline(%q) = %v, want nil", input, err)
	}
	stmt, err := ParseStatement(input)
	if err != nil {
		t.Fatalf("ParseStatement(%q) = %v, want nil", input, err)
	}
	pipe, ok := stmt.(*ast.PipelineStmt)
	if !ok || len(pipe.Calls) != 1 {
		t.Fatalf("stmt = %#v, want a one-call pipeline", stmt)
	}
}

func TestParsePipelineLineWrap(t *testing.T) {
	input := "from artists\nselect x =\n\\ a == 1\n\\ || b == 2"
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	sel := cs[1]
	if sel.Func != "select" || len(sel.Args) != 1 || sel.Args[0].Alias != "x" {
		t.Fatalf("select call = %#v", sel)
	}
	bin, ok := sel.Args[0].Value.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenOr {
		t.Fatalf("value = %#v, want a `||` binary", sel.Args[0].Value)
	}
}

func TestParsePipelineJoin(t *testing.T) {
	input := `
from users
join side:left profiles (id == profiles.user_id)
select { id, name, profiles.bio }
`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cs := calls(t, stmt)
	if len(cs) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(cs))
	}

	join := cs[1]
	if join.Func != "join" {
		t.Fatalf("join call = %#v", join)
	}
	if len(join.Args) != 3 {
		t.Fatalf("join args = %d, want 3", len(join.Args))
	}
	if join.Args[0].Name != "side" {
		t.Errorf("join arg 0 = %#v, want side", join.Args[0])
	}
	if id, ok := join.Args[0].Value.(*ast.IdentExpr); !ok || id.Name != "left" {
		t.Errorf("join side = %#v, want left", join.Args[0].Value)
	}
	if id, ok := join.Args[1].Value.(*ast.IdentExpr); !ok || id.Name != "profiles" {
		t.Errorf("join relation = %#v, want profiles", join.Args[1].Value)
	}
	if _, ok := join.Args[2].Value.(*ast.BinaryExpr); !ok {
		t.Errorf("join condition = %#v, want a binary expression", join.Args[2].Value)
	}
}

func TestParsePipelineJoinAlias(t *testing.T) {
	stmt, err := ParsePipeline(`from users | join side:left p=profiles (users.id == p.user_id)`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	join := cs[1]
	if join.Func != "join" || len(join.Args) != 3 {
		t.Fatalf("join call = %#v", join)
	}
	if join.Args[1].Alias != "p" {
		t.Errorf("join relation alias = %q, want p", join.Args[1].Alias)
	}
	if id, ok := join.Args[1].Value.(*ast.IdentExpr); !ok || id.Name != "profiles" {
		t.Errorf("join relation = %#v, want profiles", join.Args[1].Value)
	}
}

func TestParsePipelineJoinSelfEquality(t *testing.T) {
	stmt, err := ParsePipeline(`from users | join profiles (==user_id)`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	join := cs[1]
	if join.Func != "join" || len(join.Args) != 2 {
		t.Fatalf("join call = %#v", join)
	}
	un, ok := join.Args[1].Value.(*ast.UnaryExpr)
	if !ok || un.Op != token.TokenEq {
		t.Fatalf("join condition = %#v, want a self-equality unary", join.Args[1].Value)
	}
	if id, ok := un.Expr.(*ast.IdentExpr); !ok || id.Name != "user_id" {
		t.Errorf("self-equality operand = %#v, want user_id", un.Expr)
	}
}

func TestParsePipelineJoinCross(t *testing.T) {
	stmt, err := ParsePipeline(`from shirts | join hats true`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	join := cs[1]
	if join.Func != "join" || len(join.Args) != 2 {
		t.Fatalf("join call = %#v", join)
	}
	lit, ok := join.Args[1].Value.(*ast.LiteralExpr)
	if !ok || lit.Value != "true" {
		t.Fatalf("expected literal true condition, got %#v", join.Args[1].Value)
	}
}

func TestParsePipelineJoinThisThat(t *testing.T) {
	input := `from users | join side:left profiles (this.id == that.user_id)`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cs := calls(t, stmt)
	join := cs[1]
	if join.Func != "join" || len(join.Args) != 3 {
		t.Fatalf("join call = %#v", join)
	}
	bin, ok := join.Args[2].Value.(*ast.BinaryExpr)
	if !ok {
		t.Fatalf("expected BinaryExpr, got %T", join.Args[2].Value)
	}
	left, ok := bin.Left.(*ast.FieldAccessExpr)
	if !ok {
		t.Fatalf("expected FieldAccessExpr, got %T", bin.Left)
	}
	parent, ok := left.Parent.(*ast.IdentExpr)
	if !ok || parent.Name != "this" || left.Field != "id" {
		t.Errorf("left = %#v, want this.id", bin.Left)
	}
}

// TestParsePipelineErrors covers syntax errors the parser still detects. Errors
// that depend on knowing a transform's name (a missing predicate, an unknown
// transform, a bad take range) are semantic and are covered in the sema tests.
func TestParsePipelineErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"unclosed select braces", "from users | select { id, name"},
		{"unclosed select exclusion", "from users | select !{name"},
		{"unclosed join condition", "from users | join profiles (id == 1"},
		{"unclosed filter paren", "from users | filter (a == 1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParsePipeline(tt.input)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tt.input)
			}
			if _, ok := errors.AsType[*ParseError](err); !ok {
				t.Logf("returned error: %v", err)
			}
		})
	}
}

// TestDeclarationKeywordsParse checks that PRQL declaration keywords are parsed
// into the full-language AST rather than rejected at parse time. Capability is a
// backend decision, so the parser accepts them. The same words remain usable as
// backtick-quoted identifiers.
func TestDeclarationKeywordsParse(t *testing.T) {
	accepted := []string{
		"let x = 5",
		"func f x -> x",
		"module m",
		"import x",
		"internal x = 1",
		"from t | into y",
		"from t | derive { x = case [a => 1] }",
		"from t | filter (case [a => 1])",
	}
	for _, input := range accepted {
		t.Run(input, func(t *testing.T) {
			if _, err := ParseStatement(input); err != nil {
				t.Errorf("ParseStatement(%q) = %v, want nil", input, err)
			}
		})
	}

	// The same words are ordinary identifiers when backtick-quoted.
	for _, input := range []string{
		"from t | select { `case`, `let`, `into` }",
		"from t | derive { `loop` = 1 }",
	} {
		if _, err := ParsePipeline(input); err != nil {
			t.Errorf("backtick-quoted keyword %q: unexpected error %v", input, err)
		}
	}
}
