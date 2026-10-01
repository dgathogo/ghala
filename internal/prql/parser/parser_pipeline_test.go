package parser

import (
	"errors"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// Tests pipelined queries: from, filter, select, derive, sort, take, join

func TestParseSubquery(t *testing.T) {
	stmt, err := ParsePipeline("from (from employees | filter active == true) | select { id }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stmt.Subquery == nil {
		t.Fatal("expected a subquery source")
	}
	if stmt.Subquery.Source != "employees" || len(stmt.Subquery.Transforms) != 1 {
		t.Errorf("inner = %#v, want employees with 1 transform", stmt.Subquery)
	}
	if len(stmt.Transforms) != 1 {
		t.Errorf("outer transforms = %d, want 1", len(stmt.Transforms))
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
	if stmt.Source != "" || len(stmt.Relation) != 2 {
		t.Fatalf("got source=%q relation=%d, want an empty source and 2 rows", stmt.Source, len(stmt.Relation))
	}
	if _, ok := stmt.Relation[0].(*ast.TupleExpr); !ok {
		t.Errorf("row 0 = %T, want *ast.TupleExpr", stmt.Relation[0])
	}
	if len(stmt.Transforms) != 1 {
		t.Errorf("got %d transforms, want 1", len(stmt.Transforms))
	}
}

func TestParseFromAlias(t *testing.T) {
	stmt, err := ParsePipeline("from e = employees | select { e.first_name }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stmt.Source != "employees" || stmt.Alias != "e" {
		t.Errorf("got source=%q alias=%q, want employees/e", stmt.Source, stmt.Alias)
	}

	// No alias leaves Alias empty.
	stmt, err = ParsePipeline("from employees")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stmt.Source != "employees" || stmt.Alias != "" {
		t.Errorf("got source=%q alias=%q, want employees/\"\"", stmt.Source, stmt.Alias)
	}
}

func TestParseQuotedIdentifiers(t *testing.T) {
	stmt, err := ParsePipeline("from `my table` | select { `first name`, `Case` }")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stmt.Source != "my table" {
		t.Errorf("source: got %q, want %q", stmt.Source, "my table")
	}
	if len(stmt.Transforms) != 1 {
		t.Fatalf("got %d transforms, want 1", len(stmt.Transforms))
	}
	sel, ok := stmt.Transforms[0].(*ast.SelectTransform)
	if !ok || len(sel.Fields) != 2 {
		t.Fatalf("got %#v, want a select with 2 fields", stmt.Transforms[0])
	}
	first, ok := sel.Fields[0].Value.(*ast.IdentExpr)
	if !ok || first.Name != "first name" {
		t.Errorf("field 0: got %#v, want ident %q", sel.Fields[0].Value, "first name")
	}
}

func TestParsePipelineBasic(t *testing.T) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if stmt.Source != "users" {
		t.Errorf("got source %q, want 'users'", stmt.Source)
	}
	if len(stmt.Transforms) != 3 {
		t.Fatalf("expected 3 transforms, got %d", len(stmt.Transforms))
	}

	// ast.Transform 0: Filter
	filter, ok := stmt.Transforms[0].(*ast.FilterTransform)
	if !ok {
		t.Fatalf("expected ast.FilterTransform, got %T", stmt.Transforms[0])
	}
	bin, ok := filter.Predicate.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenEq {
		t.Errorf("expected == predicate, got %v", filter.Predicate)
	}

	// ast.Transform 1: Select
	sel, ok := stmt.Transforms[1].(*ast.SelectTransform)
	if !ok {
		t.Fatalf("expected ast.SelectTransform, got %T", stmt.Transforms[1])
	}
	if len(sel.Fields) != 3 {
		t.Errorf("expected 3 select fields, got %d", len(sel.Fields))
	}

	// ast.Transform 2: Take
	take, ok := stmt.Transforms[2].(*ast.TakeTransform)
	if !ok {
		t.Fatalf("expected ast.TakeTransform, got %T", stmt.Transforms[2])
	}
	if take.Limit != 10 {
		t.Errorf("expected limit 10, got %d", take.Limit)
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

	if stmt.Source != "information_schema.tables" {
		t.Errorf("got source %q, want 'information_schema.tables'", stmt.Source)
	}
	if len(stmt.Transforms) != 3 {
		t.Fatalf("expected 3 transforms, got %d", len(stmt.Transforms))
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

	if len(stmt.Transforms) != 3 {
		t.Fatalf("expected 3 transforms, got %d", len(stmt.Transforms))
	}

	// Derive
	derive, ok := stmt.Transforms[0].(*ast.DeriveTransform)
	if !ok {
		t.Fatalf("expected ast.DeriveTransform, got %T", stmt.Transforms[0])
	}
	if len(derive.Assignments) != 2 {
		t.Fatalf("expected 2 assignments, got %d", len(derive.Assignments))
	}
	if derive.Assignments[0].Name != "total" || derive.Assignments[1].Name != "discounted" {
		t.Errorf("assignments mismatch: %v", derive.Assignments)
	}

	// Sort
	sort, ok := stmt.Transforms[1].(*ast.SortTransform)
	if !ok {
		t.Fatalf("expected ast.SortTransform, got %T", stmt.Transforms[1])
	}
	if len(sort.Fields) != 2 {
		t.Fatalf("expected 2 sort fields, got %d", len(sort.Fields))
	}
	if sort.Fields[0].Desc {
		t.Errorf("expected sort.Fields[0] ASC, got DESC")
	}
	if !sort.Fields[1].Desc {
		t.Errorf("expected sort.Fields[1] DESC, got ASC")
	}
}

func TestParsePipelineSingleItems(t *testing.T) {
	// Single field select and single derive without braces
	input := `from users | select id | derive total = price * 2 | sort -age | take 1`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(stmt.Transforms) != 4 {
		t.Fatalf("expected 4 transforms, got %d", len(stmt.Transforms))
	}

	sel, ok := stmt.Transforms[0].(*ast.SelectTransform)
	if !ok || len(sel.Fields) != 1 {
		t.Fatalf("select transform mismatch: %v", stmt.Transforms[0])
	}

	derive, ok := stmt.Transforms[1].(*ast.DeriveTransform)
	if !ok || len(derive.Assignments) != 1 || derive.Assignments[0].Name != "total" {
		t.Fatalf("derive transform mismatch: %v", stmt.Transforms[1])
	}

	sort, ok := stmt.Transforms[2].(*ast.SortTransform)
	if !ok || len(sort.Fields) != 1 || !sort.Fields[0].Desc {
		t.Fatalf("sort transform mismatch: %v", stmt.Transforms[2])
	}
}

func TestParsePipelineSelectAlias(t *testing.T) {
	stmt, err := ParsePipeline(`from users | select { full_name = name, id }`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sel, ok := stmt.Transforms[0].(*ast.SelectTransform)
	if !ok || sel.Exclude || len(sel.Fields) != 2 {
		t.Fatalf("select transform mismatch: %#v", stmt.Transforms[0])
	}
	if sel.Fields[0].Name != "full_name" {
		t.Errorf("field 0 alias = %q, want full_name", sel.Fields[0].Name)
	}
	if sel.Fields[1].Name != "" {
		t.Errorf("field 1 alias = %q, want empty", sel.Fields[1].Name)
	}
}

func TestParsePipelineSelectExclude(t *testing.T) {
	stmt, err := ParsePipeline(`from users | select !{name, location.zip, orders.*}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sel, ok := stmt.Transforms[0].(*ast.SelectTransform)
	if !ok || !sel.Exclude {
		t.Fatalf("select transform mismatch: %#v", stmt.Transforms[0])
	}
	want := []string{"name", "location.zip", "orders.*"}
	if len(sel.Excluded) != len(want) {
		t.Fatalf("excluded = %v, want %v", sel.Excluded, want)
	}
	for i, w := range want {
		if sel.Excluded[i] != w {
			t.Errorf("excluded[%d] = %q, want %q", i, sel.Excluded[i], w)
		}
	}
}

func TestParsePipelineSelectNotExpr(t *testing.T) {
	// `!` without a tuple is the NOT operator, not exclusion.
	stmt, err := ParsePipeline(`from users | select !is_active`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sel, ok := stmt.Transforms[0].(*ast.SelectTransform)
	if !ok || sel.Exclude || len(sel.Fields) != 1 {
		t.Fatalf("select transform mismatch: %#v", stmt.Transforms[0])
	}
	un, ok := sel.Fields[0].Value.(*ast.UnaryExpr)
	if !ok || un.Op != token.TokenNot {
		t.Fatalf("field value = %#v, want a NOT unary expression", sel.Fields[0].Value)
	}
}

func TestParsePipelineTakeRanges(t *testing.T) {
	tests := []struct {
		input  string
		limit  int64
		offset int64
	}{
		{"from t | take 10", 10, 0},
		{"from t | take 101..110", 10, 100},
		{"from t | take 5..", -1, 4},
		{"from t | take ..10", 10, 0},
		{"from t | take 1..1", 1, 0},
	}
	for _, tt := range tests {
		stmt, err := ParsePipeline(tt.input)
		if err != nil {
			t.Fatalf("parse %q: %v", tt.input, err)
		}
		take, ok := stmt.Transforms[0].(*ast.TakeTransform)
		if !ok {
			t.Fatalf("%q: transform 0 = %T, want *ast.TakeTransform", tt.input, stmt.Transforms[0])
		}
		if take.Limit != tt.limit || take.Offset != tt.offset {
			t.Errorf("%q: take = {limit %d, offset %d}, want {limit %d, offset %d}",
				tt.input, take.Limit, take.Offset, tt.limit, tt.offset)
		}
	}
}

func TestParsePipelinePrqlHeader(t *testing.T) {
	input := "prql target:sql.sqlite\n\nfrom users | take 5"
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stmt.Source != "users" || len(stmt.Transforms) != 1 {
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

func TestParsePipelineLineWrap(t *testing.T) {
	input := "from artists\nselect x =\n\\ a == 1\n\\ || b == 2"
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sel, ok := stmt.Transforms[0].(*ast.SelectTransform)
	if !ok || len(sel.Fields) != 1 || sel.Fields[0].Name != "x" {
		t.Fatalf("select mismatch: %#v", stmt.Transforms[0])
	}
	bin, ok := sel.Fields[0].Value.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenOr {
		t.Fatalf("value = %#v, want a `||` binary", sel.Fields[0].Value)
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

	if len(stmt.Transforms) != 2 {
		t.Fatalf("expected 2 transforms, got %d", len(stmt.Transforms))
	}

	join, ok := stmt.Transforms[0].(*ast.JoinTransform)
	if !ok {
		t.Fatalf("expected ast.JoinTransform, got %T", stmt.Transforms[0])
	}
	if join.Table != "profiles" {
		t.Errorf("got join table %q, want 'profiles'", join.Table)
	}
	if join.Side != "left" {
		t.Errorf("got join side %q, want 'left'", join.Side)
	}
	if join.On == nil {
		t.Errorf("expected join on predicate, got nil")
	}
}

func TestParsePipelineJoinAlias(t *testing.T) {
	stmt, err := ParsePipeline(`from users | join side:left p=profiles (users.id == p.user_id)`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	join, ok := stmt.Transforms[0].(*ast.JoinTransform)
	if !ok {
		t.Fatalf("expected JoinTransform, got %T", stmt.Transforms[0])
	}
	if join.Table != "profiles" || join.Alias != "p" || join.Side != "left" {
		t.Errorf("join = %#v, want profiles/p/left", join)
	}
}

func TestParsePipelineJoinSelfEquality(t *testing.T) {
	stmt, err := ParsePipeline(`from users | join profiles (==user_id)`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	join, ok := stmt.Transforms[0].(*ast.JoinTransform)
	if !ok {
		t.Fatalf("expected JoinTransform, got %T", stmt.Transforms[0])
	}
	bin, ok := join.On.(*ast.BinaryExpr)
	if !ok || bin.Op != token.TokenEq {
		t.Fatalf("expected `==` BinaryExpr, got %T", join.On)
	}
	left, ok := bin.Left.(*ast.FieldAccessExpr)
	if !ok || left.Field != "user_id" {
		t.Fatalf("left = %#v, want this.user_id", bin.Left)
	}
	if parent, ok := left.Parent.(*ast.IdentExpr); !ok || parent.Name != "this" {
		t.Errorf("left parent = %#v, want this", left.Parent)
	}
	right, ok := bin.Right.(*ast.FieldAccessExpr)
	if !ok || right.Field != "user_id" {
		t.Fatalf("right = %#v, want that.user_id", bin.Right)
	}
	if parent, ok := right.Parent.(*ast.IdentExpr); !ok || parent.Name != "that" {
		t.Errorf("right parent = %#v, want that", right.Parent)
	}
}

func TestParsePipelineJoinCross(t *testing.T) {
	stmt, err := ParsePipeline(`from shirts | join hats true`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	join, ok := stmt.Transforms[0].(*ast.JoinTransform)
	if !ok {
		t.Fatalf("expected JoinTransform, got %T", stmt.Transforms[0])
	}
	lit, ok := join.On.(*ast.LiteralExpr)
	if !ok || lit.Value != "true" {
		t.Fatalf("expected literal true condition, got %#v", join.On)
	}
}

func TestParsePipelineJoinThisThat(t *testing.T) {
	input := `from users | join side:left profiles (this.id == that.user_id)`
	stmt, err := ParsePipeline(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	join, ok := stmt.Transforms[0].(*ast.JoinTransform)
	if !ok {
		t.Fatalf("expected JoinTransform, got %T", stmt.Transforms[0])
	}
	bin, ok := join.On.(*ast.BinaryExpr)
	if !ok {
		t.Fatalf("expected BinaryExpr, got %T", join.On)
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

func TestParsePipelineErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"not starting with from", "filter a == 1"},
		{"missing table name", "from"},
		{"missing filter predicate", "from users | filter"},
		{"unclosed select braces", "from users | select { id, name"},
		{"unclosed select exclusion", "from users | select !{name"},
		{"select exclusion missing comma", "from users | select !{name id}"},
		{"derive missing equals", "from users | derive x"},
		{"missing take number", "from users | take"},
		{"invalid take number", "from users | take abc"},
		{"empty take range", "from users | take .."},
		{"reversed take range", "from users | take 5..3"},
		{"zero take range start", "from users | take 0..5"},
		{"unclosed join condition", "from users | join profiles (id == 1"},
		{"join without condition", "from users | join profiles"},
		{"join unknown parameter", "from users | join foo:bar profiles (true)"},
		{"join missing relation", "from users | join side:left"},
		{"unknown transform", "from users | foobar something"},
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

// TestUnimplementedKeywords checks that PRQL keywords ZenithDB recognizes but
// does not implement produce a targeted "not implemented" error rather than a
// generic syntax error, and that the same words remain usable as backtick-quoted
// identifiers.
func TestUnimplementedKeywords(t *testing.T) {
	rejected := []struct {
		input string
		want  string
	}{
		{"let x = 5", "let"},
		{"func f x -> x", "func"},
		{"module m", "module"},
		{"import x", "import"},
		{"internal", "internal"},
		{"from t | into y", "into"},
		{"from t | loop (filter x)", "loop"},
		{"from t | group {a} (take 1)", "group"},
		{"from t | aggregate {x = sum a}", "aggregate"},
		{"from t | window (take 1)", "window"},
		{"from t | append (from u)", "append"},
		{"from t | remove (from u)", "remove"},
		{"from t | intersect (from u)", "intersect"},
		{"from t | derive { x = case [a => 1] }", "case"},
		{"from t | filter case", "case"},
	}
	for _, tc := range rejected {
		t.Run(tc.input, func(t *testing.T) {
			_, err := ParseStatement(tc.input)
			if err == nil {
				t.Fatalf("expected error for %q", tc.input)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "not implemented") {
				t.Errorf("error %q is not a targeted 'not implemented' error", err)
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
