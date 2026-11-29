package sema

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

type fakeProvider map[string][]ir.Column

func (f fakeProvider) Schema(name string) ([]ir.Column, error) {
	cols, ok := f[name]
	if !ok {
		return nil, fmt.Errorf("table not found: %s", name)
	}
	return cols, nil
}

// Enum reports no declared enums by default.
func (f fakeProvider) Enum(string) (ir.EnumType, bool) { return ir.EnumType{}, false }

func usersProvider() fakeProvider {
	return fakeProvider{
		"users": {
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "name", Type: ir.TypeText},
			{Name: "location", Type: ir.TypeComposite, Fields: []ir.Column{
				{Name: "city", Type: ir.TypeText, FieldID: 1},
				{Name: "zip", Type: ir.TypeInt, FieldID: 2},
			}},
		},
		"profiles": {
			{Name: "user_id", Type: ir.TypeInt},
			{Name: "bio", Type: ir.TypeText},
		},
	}
}

func resolve(t *testing.T, query string) *ir.Pipeline {
	t.Helper()
	stmt, err := parser.ParsePipeline(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	p, err := Resolve(stmt, usersProvider())
	if err != nil {
		t.Fatalf("resolve %q: %v", query, err)
	}
	return p
}

func TestResolveSubquery(t *testing.T) {
	p := resolve(t, `from (from users | filter id == 1) | select { id, name }`)
	if p.Subquery == nil {
		t.Fatal("expected a resolved subquery")
	}
	if len(p.Columns) != 2 || p.Columns[0].Name != "id" || p.Columns[1].Name != "name" {
		t.Errorf("columns = %v, want [id name]", p.Columns)
	}
}

func TestResolveRelationLiteral(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from [{a = 1, b = "x"}, {a = 2, b = "y"}] | select { a }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err := Resolve(stmt, usersProvider())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if p.Relation == nil || len(p.Relation.Rows) != 2 || len(p.Relation.Columns) != 2 {
		t.Fatalf("relation = %#v, want 2 rows x 2 cols", p.Relation)
	}
	if p.Relation.Columns[0].Name != "a" || p.Relation.Columns[1].Name != "b" {
		t.Errorf("columns = %v, want [a b]", p.Relation.Columns)
	}

	// Rows must share the schema.
	bad, err := parser.ParsePipeline(`from [{a = 1}, {b = 2}]`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(bad, usersProvider()); err == nil {
		t.Error("expected an error for mismatched relation-literal rows")
	}
}

func TestResolveFromAlias(t *testing.T) {
	p := resolve(t, `from u = users | select { u.id, u.name }`)
	if p.Source != "users" {
		t.Errorf("pipeline source = %q, want users", p.Source)
	}
	sel, ok := p.Transforms[0].(*ir.Select)
	if !ok || len(sel.Names) != 2 || sel.Names[0] != "id" || sel.Names[1] != "name" {
		t.Fatalf("select = %#v, want [id name]", p.Transforms[0])
	}

	// Once aliased, the original table name is not addressable.
	stmt, err := parser.ParsePipeline(`from u = users | select { users.id }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); err == nil {
		t.Error("expected an error resolving users.id after aliasing to u")
	}
}

func TestResolveSelectAlias(t *testing.T) {
	p := resolve(t, `from users | select { full_name = name, id }`)
	sel, ok := p.Transforms[0].(*ir.Select)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Select", p.Transforms[0])
	}
	if len(sel.Names) != 2 || sel.Names[0] != "full_name" || sel.Names[1] != "id" {
		t.Errorf("select names = %v, want [full_name id]", sel.Names)
	}
	if len(p.Columns) != 2 || p.Columns[0].Name != "full_name" {
		t.Errorf("output columns = %v, want [full_name id]", p.Columns)
	}
}

func TestResolveSelectExclude(t *testing.T) {
	p := resolve(t, `from users | select !{name, location}`)
	sel, ok := p.Transforms[0].(*ir.Select)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Select", p.Transforms[0])
	}
	if len(sel.Names) != 1 || sel.Names[0] != "id" {
		t.Errorf("select names = %v, want [id]", sel.Names)
	}
}

func TestResolveSelectExcludeSourceWildcard(t *testing.T) {
	p := resolve(t, `from users | derive nick = name | select !{users.*}`)
	sel, ok := p.Transforms[1].(*ir.Select)
	if !ok {
		t.Fatalf("transform 1 = %T, want *ir.Select", p.Transforms[1])
	}
	if len(sel.Names) != 1 || sel.Names[0] != "nick" {
		t.Errorf("select names = %v, want [nick]", sel.Names)
	}
}

func TestResolveSelectExcludeRelationWildcard(t *testing.T) {
	p := resolve(t, `from users | join profiles (id == profiles.user_id) | select !{profiles.*}`)
	sel, ok := p.Transforms[1].(*ir.Select)
	if !ok {
		t.Fatalf("transform 1 = %T, want *ir.Select", p.Transforms[1])
	}
	if len(sel.Names) != 3 || sel.Names[0] != "id" || sel.Names[2] != "location" {
		t.Errorf("select names = %v, want the three users columns", sel.Names)
	}
}

func TestResolveSelectAndTake(t *testing.T) {
	p := resolve(t, `from users | filter id == 1 | select { id, name } | take 5`)

	if p.Source != "users" {
		t.Errorf("source = %q, want users", p.Source)
	}
	if len(p.Transforms) != 3 {
		t.Fatalf("transforms = %d, want 3", len(p.Transforms))
	}

	filter, ok := p.Transforms[0].(*ir.Filter)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Filter", p.Transforms[0])
	}
	bin, ok := filter.Predicate.(*ir.Binary)
	if !ok || bin.Op != token.TokenEq {
		t.Fatalf("predicate = %#v, want == binary", filter.Predicate)
	}
	left, ok := bin.Left.(*ir.ColumnRef)
	if !ok || left.Name != "id" || left.Index != 0 || left.Type != ir.TypeInt {
		t.Errorf("left = %#v, want ColumnRef{id, 0, int}", bin.Left)
	}

	sel, ok := p.Transforms[1].(*ir.Select)
	if !ok {
		t.Fatalf("transform 1 = %T, want *ir.Select", p.Transforms[1])
	}
	if len(sel.Names) != 2 || sel.Names[0] != "id" || sel.Names[1] != "name" {
		t.Errorf("select names = %v, want [id name]", sel.Names)
	}

	take, ok := p.Transforms[2].(*ir.Take)
	if !ok {
		t.Fatalf("transform 2 = %T, want *ir.Take", p.Transforms[2])
	}
	if take.Start != nil {
		t.Errorf("take start = %#v, want an open start", take.Start)
	}
	if lit, ok := take.End.(*ir.Literal); !ok || lit.Value != int64(5) {
		t.Errorf("take end = %#v, want literal 5", take.End)
	}

	if len(p.Columns) != 2 || p.Columns[0].Name != "id" || p.Columns[1].Name != "name" {
		t.Errorf("output columns = %v, want [id name]", p.Columns)
	}
}

func TestResolveCompositePath(t *testing.T) {
	p := resolve(t, `from users | select { id, location.zip }`)
	sel, ok := p.Transforms[0].(*ir.Select)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Select", p.Transforms[0])
	}
	ref, ok := sel.Fields[1].(*ir.ColumnRef)
	if !ok {
		t.Fatalf("field 1 = %T, want *ir.ColumnRef", sel.Fields[1])
	}
	if ref.Index != 2 || len(ref.Path) != 1 || ref.Path[0] != 2 || ref.Type != ir.TypeInt {
		t.Errorf("ref = %#v, want ColumnRef{Index:2, Path:[2], Type:int}", ref)
	}
}

func TestResolveColumnNotFound(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | select { nope }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); err == nil {
		t.Fatal("expected an error for an unknown column")
	}
}

func TestResolveAmbiguousColumn(t *testing.T) {
	prov := fakeProvider{"t": {
		{Name: "x", Type: ir.TypeInt},
		{Name: "x", Type: ir.TypeInt},
	}}
	stmt, err := parser.ParsePipeline(`from t | select { x }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, prov); err == nil {
		t.Fatal("expected an ambiguity error")
	}
}

func TestNullNormalization(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantNot bool
	}{
		{"eq null", `from users | filter name == null`, false},
		{"neq null", `from users | filter name != null`, true},
		{"null eq column", `from users | filter null == name`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := resolve(t, tt.query)
			filter := p.Transforms[0].(*ir.Filter)
			isNull, ok := filter.Predicate.(*ir.IsNull)
			if !ok {
				t.Fatalf("predicate = %T, want *ir.IsNull", filter.Predicate)
			}
			if isNull.Not != tt.wantNot {
				t.Errorf("IsNull.Not = %v, want %v", isNull.Not, tt.wantNot)
			}
		})
	}

	// null == null folds to a constant.
	p := resolve(t, `from users | filter null == null`)
	filter := p.Transforms[0].(*ir.Filter)
	lit, ok := filter.Predicate.(*ir.Literal)
	if !ok || lit.Value != true || lit.Type != ir.TypeBool {
		t.Errorf("predicate = %#v, want Literal{true, bool}", filter.Predicate)
	}
}

func TestResolveJoin(t *testing.T) {
	p := resolve(
		t,
		`from users | join side:left profiles (id == profiles.user_id) | select { id, name, profiles.bio }`,
	)

	if len(p.Transforms) != 2 {
		t.Fatalf("transforms = %d, want 2", len(p.Transforms))
	}

	join, ok := p.Transforms[0].(*ir.Join)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Join", p.Transforms[0])
	}
	if join.Table != "profiles" || join.Side != "left" {
		t.Errorf("join = %#v, want profiles/left", join)
	}
	bin, ok := join.On.(*ir.Binary)
	if !ok {
		t.Fatalf("on = %T, want *ir.Binary", join.On)
	}
	right, ok := bin.Right.(*ir.ColumnRef)
	if !ok || right.Name != "profiles.user_id" {
		t.Errorf("on right = %#v, want ColumnRef{profiles.user_id}", bin.Right)
	}

	sel, ok := p.Transforms[1].(*ir.Select)
	if !ok {
		t.Fatalf("transform 1 = %T, want *ir.Select", p.Transforms[1])
	}
	ref, ok := sel.Fields[2].(*ir.ColumnRef)
	if !ok || ref.Name != "profiles.bio" {
		t.Errorf("select field 2 = %#v, want ColumnRef{profiles.bio}", sel.Fields[2])
	}
}

func TestResolveJoinAlias(t *testing.T) {
	p := resolve(t, `from users | join side:left p=profiles (users.id == p.user_id)`)
	join, ok := p.Transforms[0].(*ir.Join)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Join", p.Transforms[0])
	}
	if join.Table != "profiles" || join.Alias != "p" {
		t.Errorf("join = %#v, want profiles/p", join)
	}
	bin, ok := join.On.(*ir.Binary)
	if !ok {
		t.Fatalf("on = %T, want *ir.Binary", join.On)
	}
	right, ok := bin.Right.(*ir.ColumnRef)
	if !ok || right.Name != "p.user_id" {
		t.Errorf("on right = %#v, want ColumnRef{p.user_id}", bin.Right)
	}
}

func TestResolveJoinSelfEquality(t *testing.T) {
	prov := fakeProvider{
		"a": {{Name: "id", Type: ir.TypeInt}, {Name: "x", Type: ir.TypeText}},
		"b": {{Name: "id", Type: ir.TypeInt}, {Name: "y", Type: ir.TypeText}},
	}
	stmt, err := parser.ParsePipeline(`from a | join b (==id)`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err := Resolve(stmt, prov)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	join, ok := p.Transforms[0].(*ir.Join)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Join", p.Transforms[0])
	}
	bin, ok := join.On.(*ir.Binary)
	if !ok {
		t.Fatalf("on = %T, want *ir.Binary", join.On)
	}
	left, ok := bin.Left.(*ir.ColumnRef)
	if !ok || left.Name != "this.id" || left.Index != 0 {
		t.Errorf("on left = %#v, want ColumnRef{this.id, 0}", bin.Left)
	}
	right, ok := bin.Right.(*ir.ColumnRef)
	if !ok || right.Name != "that.id" || right.Index != 2 {
		t.Errorf("on right = %#v, want ColumnRef{that.id, 2}", bin.Right)
	}
}

func TestResolveJoinCross(t *testing.T) {
	p := resolve(t, `from users | join profiles true`)
	join, ok := p.Transforms[0].(*ir.Join)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Join", p.Transforms[0])
	}
	lit, ok := join.On.(*ir.Literal)
	if !ok || lit.Value != true {
		t.Fatalf("on = %#v, want literal true", join.On)
	}
}

func TestResolveJoinThisThat(t *testing.T) {
	p := resolve(t, `from users | join side:left profiles (this.id == that.user_id)`)

	join, ok := p.Transforms[0].(*ir.Join)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Join", p.Transforms[0])
	}
	bin, ok := join.On.(*ir.Binary)
	if !ok {
		t.Fatalf("on = %T, want *ir.Binary", join.On)
	}

	// `this.id` resolves to the outer relation (index 0).
	left, ok := bin.Left.(*ir.ColumnRef)
	if !ok || left.Name != "this.id" || left.Index != 0 {
		t.Errorf("on left = %#v, want ColumnRef{this.id, 0}", bin.Left)
	}

	// `that.user_id` resolves to the joined relation, offset past the outer
	// columns (users has 3 columns, so profiles.user_id lands at index 3).
	right, ok := bin.Right.(*ir.ColumnRef)
	if !ok || right.Name != "that.user_id" || right.Index != 3 {
		t.Errorf("on right = %#v, want ColumnRef{that.user_id, 3}", bin.Right)
	}
}

func TestResolveThatOutsideJoin(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | filter that.id == 1`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); err == nil {
		t.Fatal("expected an error for 'that' outside a join")
	}
}

func TestResolveBareThis(t *testing.T) {
	p := resolve(t, `from users | derive me = this`)
	derive, ok := p.Transforms[0].(*ir.Derive)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Derive", p.Transforms[0])
	}
	rr, ok := derive.Assignments[0].Value.(*ir.RowRef)
	if !ok || rr.Which != "this" || rr.Offset != 0 {
		t.Fatalf("value = %#v, want RowRef{this, 0}", derive.Assignments[0].Value)
	}
	if len(rr.Names) != 3 || rr.Names[0] != "id" || rr.Names[2] != "location" {
		t.Errorf("names = %v, want the users columns", rr.Names)
	}
}

func TestResolveBareThatInJoin(t *testing.T) {
	p := resolve(t, `from users | join profiles (this == that)`)
	join, ok := p.Transforms[0].(*ir.Join)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Join", p.Transforms[0])
	}
	bin, ok := join.On.(*ir.Binary)
	if !ok {
		t.Fatalf("on = %T, want *ir.Binary", join.On)
	}
	left, ok := bin.Left.(*ir.RowRef)
	if !ok || left.Which != "this" || left.Offset != 0 || len(left.Names) != 3 {
		t.Errorf("on left = %#v, want RowRef{this, 0, 3 names}", bin.Left)
	}
	right, ok := bin.Right.(*ir.RowRef)
	if !ok || right.Which != "that" || right.Offset != 3 || len(right.Names) != 2 {
		t.Errorf("on right = %#v, want RowRef{that, 3, 2 names}", bin.Right)
	}
}

func TestResolveBareThatOutsideJoin(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | filter this == that`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); err == nil {
		t.Fatal("expected an error for bare 'that' outside a join")
	}
}

func TestResolveRange(t *testing.T) {
	p := resolve(t, `from users | filter (id | in 1..10)`)
	filter, ok := p.Transforms[0].(*ir.Filter)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Filter", p.Transforms[0])
	}
	call, ok := filter.Predicate.(*ir.Call)
	if !ok || call.Func != "std.in" || len(call.Args) != 2 {
		t.Fatalf("predicate = %#v, want in(2 args)", filter.Predicate)
	}
	rng, ok := call.Args[0].Value.(*ir.Range)
	if !ok || rng.Start == nil || rng.End == nil {
		t.Fatalf("first arg = %#v, want a closed range", call.Args[0].Value)
	}
	if id, ok := call.Args[1].Value.(*ir.ColumnRef); !ok || id.Name != "id" {
		t.Errorf("last arg = %#v, want the id column", call.Args[1].Value)
	}
}

func TestResolveWhitespaceCall(t *testing.T) {
	p := resolve(t, `from users | derive { total = in [1, 2] id }`)
	if len(p.Transforms) != 1 {
		t.Fatalf("expected 1 transform, got %d", len(p.Transforms))
	}
	d, ok := p.Transforms[0].(*ir.Derive)
	if !ok || len(d.Assignments) != 1 {
		t.Fatalf("expected a derive with one assignment, got %v", p.Transforms[0])
	}
	call, ok := d.Assignments[0].Value.(*ir.Call)
	if !ok || call.Func != "std.in" || len(call.Args) != 2 {
		t.Fatalf("expected in([1,2], id), got %v", d.Assignments[0].Value)
	}
	if _, ok := call.Args[1].Value.(*ir.ColumnRef); !ok {
		t.Fatalf("expected a column argument, got %v", call.Args[1].Value)
	}
}

func TestResolveNamedCallArg(t *testing.T) {
	// `in` is the only implemented scalar function, so it stands in for the
	// mechanism here: a named argument is preserved on the resolved call.
	p := resolve(t, `from users | derive { x = in k:id }`)
	d := p.Transforms[0].(*ir.Derive)
	call, ok := d.Assignments[0].Value.(*ir.Call)
	if !ok || len(call.Args) != 1 || call.Args[0].Name != "k" {
		t.Fatalf("expected a named argument k, got %v", d.Assignments[0].Value)
	}
}

func TestResolveNilInputs(t *testing.T) {
	if _, err := Resolve(nil, usersProvider()); err == nil {
		t.Fatal("expected an error for a nil pipeline")
	}
	stmt, err := parser.ParsePipeline(`from users`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, nil); err == nil {
		t.Fatal("expected an error for a nil schema provider")
	}
}

func TestResolveSelectUnnamedExpr(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | select { 1 }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); err == nil {
		t.Fatal("expected an error for a select field with no name")
	}
}

func TestResolveNumberLiterals(t *testing.T) {
	cols := usersProvider()["users"]
	tests := []struct {
		expr string
		val  any
		typ  ir.Type
	}{
		{"1_000_000", int64(1000000), ir.TypeInt},
		{"5e9", 5e9, ir.TypeFloat},
		{"0x80", int64(128), ir.TypeInt},
		{"0o777", int64(511), ir.TypeInt},
		{"0b0011", int64(3), ir.TypeInt},
		{"1.000_000_1", 1.0000001, ir.TypeFloat},
	}
	for _, tt := range tests {
		e, err := parser.ParseExpr(tt.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tt.expr, err)
		}
		r, err := ResolveExpr(e, cols)
		if err != nil {
			t.Fatalf("resolve %q: %v", tt.expr, err)
		}
		lit, ok := r.(*ir.Literal)
		if !ok || lit.Type != tt.typ || lit.Value != tt.val {
			t.Errorf("%q = %#v, want %v/%v", tt.expr, r, tt.val, tt.typ)
		}
	}

	// A radix prefix with an out-of-range digit is rejected.
	e, err := parser.ParseExpr("0b12")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := ResolveExpr(e, cols); err == nil {
		t.Error("expected an error for 0b12")
	}
}

func TestResolveExprCompositeAndRange(t *testing.T) {
	cols := usersProvider()["users"]
	resolve := func(expr string) ir.Expr {
		t.Helper()
		e, err := parser.ParseExpr(expr)
		if err != nil {
			t.Fatalf("parse %q: %v", expr, err)
		}
		r, err := ResolveExpr(e, cols)
		if err != nil {
			t.Fatalf("resolve %q: %v", expr, err)
		}
		return r
	}

	if _, ok := resolve(`f"id={id}"`).(*ir.FString); !ok {
		t.Error("f-string did not resolve to *ir.FString")
	}
	// ZenithDB has no SQL surface, so an s-string lowers to the same
	// interpolated-text value as an f-string (see the roadmap's 4.8 note).
	if _, ok := resolve(`s"id={id}"`).(*ir.FString); !ok {
		t.Error("s-string did not resolve to *ir.FString")
	}
	if _, ok := resolve(`[1, 2, 3]`).(*ir.Array); !ok {
		t.Error("array did not resolve to *ir.Array")
	}
	if _, ok := resolve(`{a = 1, name}`).(*ir.Tuple); !ok {
		t.Error("tuple did not resolve to *ir.Tuple")
	}
	if _, ok := resolve(`1..10`).(*ir.Range); !ok {
		t.Error("range did not resolve to *ir.Range")
	}
	call, ok := resolve(`in [1, 2] id`).(*ir.Call)
	if !ok || call.Func != "std.in" || len(call.Args) != 2 {
		t.Errorf("call did not resolve to in(2 args): %#v", call)
	}

	// Errors propagate out of nested expressions.
	for _, expr := range []string{`f"{nope}"`, `[nope]`, `{a = nope}`, `nope..1`, `1..nope`, `in [1] nope`} {
		e, err := parser.ParseExpr(expr)
		if err != nil {
			t.Fatalf("parse %q: %v", expr, err)
		}
		if _, err := ResolveExpr(e, cols); err == nil {
			t.Errorf("expected an error resolving %q", expr)
		}
	}
}

func TestResolveDeepDottedPath(t *testing.T) {
	// A path deeper than dottedPath's stack buffer exercises the fallback, and
	// the reported name must still be the full dotted path.
	cols := usersProvider()["users"]
	const path = "a.b.c.d.e.f.g.h.i.j"
	e, err := parser.ParseExpr(path)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = ResolveExpr(e, cols)
	if !errors.Is(err, ErrColumnNotFound) {
		t.Fatalf("err = %v, want ErrColumnNotFound", err)
	}
}

func TestResolveBinaryTypes(t *testing.T) {
	cols := usersProvider()["users"]
	tests := []struct {
		expr string
		typ  ir.Type
	}{
		{"1 % 2", ir.TypeInt},
		{"1 // 2", ir.TypeInt},
		{"2 ** 3", ir.TypeInt},
		{"1 ?? 2", ir.TypeInt},
		{"1.0 ** 2.0", ir.TypeFloat},
		{"'a' ~= 'b'", ir.TypeBool},
	}
	for _, tt := range tests {
		e, err := parser.ParseExpr(tt.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tt.expr, err)
		}
		r, err := ResolveExpr(e, cols)
		if err != nil {
			t.Fatalf("resolve %q: %v", tt.expr, err)
		}
		if got := exprType(r); got != tt.typ {
			t.Errorf("expr %q: type = %v, want %v", tt.expr, got, tt.typ)
		}
	}
}

func TestResolveExprLiteralsAndTypes(t *testing.T) {
	cols := usersProvider()["users"]
	tests := []struct {
		expr string
		typ  ir.Type
	}{
		{"1", ir.TypeInt},
		{"1.5", ir.TypeFloat},
		{"'x'", ir.TypeText},
		{"@2026-09-15", ir.TypeDate},
		{"true", ir.TypeBool},
		{"false", ir.TypeBool},
		{"null", ir.TypeNull},
		{"-1", ir.TypeInt},
		{"!true", ir.TypeBool},
		{"1 + 2", ir.TypeInt},
		{"1 + 2.0", ir.TypeUnknown},
		{"id == 1", ir.TypeBool},
		{"id", ir.TypeInt},
		{"$1", ir.TypeUnknown},
	}
	for _, tt := range tests {
		e, err := parser.ParseExpr(tt.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tt.expr, err)
		}
		r, err := ResolveExpr(e, cols)
		if err != nil {
			t.Fatalf("resolve %q: %v", tt.expr, err)
		}
		if got := exprType(r); got != tt.typ {
			t.Errorf("expr %q: type = %v, want %v", tt.expr, got, tt.typ)
		}
	}
}

func TestResolveTakeRanges(t *testing.T) {
	tests := []struct {
		query string
		start any // nil for an open start
		end   any // nil for an open end
	}{
		{"from users | take 10", nil, int64(10)},
		{"from users | take 101..110", int64(101), int64(110)},
		{"from users | take 5..", int64(5), nil},
		{"from users | take ..10", nil, int64(10)},
		{"from users | take 1..1", int64(1), int64(1)},
	}
	for _, tt := range tests {
		p := resolve(t, tt.query)
		take, ok := p.Transforms[0].(*ir.Take)
		if !ok {
			t.Fatalf("%q: transform 0 = %T, want *ir.Take", tt.query, p.Transforms[0])
		}
		if got := takeBoundValue(t, take.Start); got != tt.start {
			t.Errorf("%q: start = %v, want %v", tt.query, got, tt.start)
		}
		if got := takeBoundValue(t, take.End); got != tt.end {
			t.Errorf("%q: end = %v, want %v", tt.query, got, tt.end)
		}
	}
}

// takeBoundValue returns a take bound's literal value, or nil for an open bound.
func takeBoundValue(t *testing.T, e ir.Expr) any {
	t.Helper()
	if e == nil {
		return nil
	}
	lit, ok := e.(*ir.Literal)
	if !ok {
		t.Fatalf("bound = %#v, want *ir.Literal", e)
	}
	return lit.Value
}

func TestResolveTakeErrors(t *testing.T) {
	for _, query := range []string{
		"from users | take",
		"from users | take abc",
		"from users | take 5.5",
		"from users | take ..",
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err == nil {
			t.Errorf("expected an error for %q", query)
		}
	}
}

func TestResolveUnknownFunction(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | foobar something`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = Resolve(stmt, usersProvider())
	if !errors.Is(err, ErrUnknownFunction) {
		t.Fatalf("err = %v, want ErrUnknownFunction", err)
	}
}

func TestResolveUnimplementedTransforms(t *testing.T) {
	for _, query := range []string{
		`from users | aggregate {n = concat_array id}`,
		`from users | window (take 1)`,
		`from users | loop (take 1)`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		_, err = Resolve(stmt, usersProvider())
		if !errors.Is(err, ErrUnimplemented) {
			t.Errorf("%q: err = %v, want ErrUnimplemented", query, err)
		}
	}
}

func TestResolvePipelineMustStartWithFrom(t *testing.T) {
	for _, query := range []string{`filter id == 1`, `users`} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		_, err = Resolve(stmt, usersProvider())
		if !errors.Is(err, ErrPipelineSource) {
			t.Errorf("%q: err = %v, want ErrPipelineSource", query, err)
		}
	}
}

func TestResolveStdFrom(t *testing.T) {
	// `std.from` and `std.take` resolve to the same transforms as `from`/`take`.
	p := resolve(t, `std.from users | std.take 5`)
	if p.Source != "users" {
		t.Errorf("source = %q, want users", p.Source)
	}
	if _, ok := p.Transforms[0].(*ir.Take); !ok {
		t.Fatalf("transform 0 = %T, want *ir.Take", p.Transforms[0])
	}
}

func TestResolveFromArgErrors(t *testing.T) {
	for _, query := range []string{
		`from users extra`,
		`from k:users`,
		`from (1 + 2)`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err == nil {
			t.Errorf("expected an error for %q", query)
		}
	}
}

func TestResolveDeriveAliasedArg(t *testing.T) {
	// `derive total = id + 1` is an aliased positional argument, equivalent to
	// `derive {total = id + 1}`.
	p := resolve(t, `from users | derive total = id + 1`)
	d, ok := p.Transforms[0].(*ir.Derive)
	if !ok || len(d.Assignments) != 1 || d.Assignments[0].Name != "total" {
		t.Fatalf("derive = %#v, want one assignment named total", p.Transforms[0])
	}
	if len(p.Columns) != 4 || p.Columns[3].Name != "total" {
		t.Errorf("columns = %v, want total appended", p.Columns)
	}
}

func TestResolveSortDescending(t *testing.T) {
	p := resolve(t, `from users | sort {id, -name}`)
	s, ok := p.Transforms[0].(*ir.Sort)
	if !ok || len(s.Fields) != 2 {
		t.Fatalf("sort = %#v, want 2 fields", p.Transforms[0])
	}
	if s.Fields[0].Desc {
		t.Error("field 0: got DESC, want ASC")
	}
	if !s.Fields[1].Desc {
		t.Error("field 1: got ASC, want DESC")
	}
}

func TestResolveSelectExcludeErrors(t *testing.T) {
	for _, query := range []string{
		`from users | select !id`,
		`from users | select !{x = id}`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err == nil {
			t.Errorf("expected an error for %q", query)
		}
	}
}

func TestLookupFunc(t *testing.T) {
	tests := []struct {
		name string
		want string // canonical name, or "" for unknown
	}{
		{"from", "std.from"},
		{"std.from", "std.from"},
		{"filter", "std.filter"},
		{"sum", "std.sum"},
		{"average", "std.average"},
		{"in", "std.in"},
		{"math.round", "std.math.round"},
		{"std.math.round", "std.math.round"},
		{"text.lower", "std.text.lower"},
		{"date.now", "std.date.now"},
		{"prql.version", "std.prql.version"},
		{"nope", ""},
		{"std.nope", ""},
		{"math.nope", ""},
	}
	for _, tt := range tests {
		fn, ok := lookupFunc(tt.name)
		if tt.want == "" {
			if ok {
				t.Errorf("lookupFunc(%q) = %q, want unknown", tt.name, fn.Name)
			}
			continue
		}
		if !ok || fn.Name != tt.want {
			t.Errorf("lookupFunc(%q) = %q (ok=%v), want %q", tt.name, fn.Name, ok, tt.want)
		}
	}
}

// TestImplementedTransformsResolve checks that the transforms the engine
// executes resolve, while the rest are reported unimplemented (see
// TestResolveUnimplementedTransforms). The lowering switch is the source of
// truth for which is which.
func TestImplementedTransformsResolve(t *testing.T) {
	for _, query := range []string{
		`from users | filter id == 1`,
		`from users | select { id }`,
		`from users | derive { x = id }`,
		`from users | sort { id }`,
		`from users | take 1`,
		`from users | join profiles (id == profiles.user_id)`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err != nil {
			t.Errorf("%q: unexpected error %v", query, err)
		}
	}
}

func TestResolveUnimplementedFunction(t *testing.T) {
	for _, query := range []string{
		`from users | derive { total = concat_array id }`,
		`from users | derive { r = tuple_reverse name }`,
		`from users | derive { x = as int }`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		_, err = Resolve(stmt, usersProvider())
		if !errors.Is(err, ErrUnimplemented) {
			t.Errorf("%q: err = %v, want ErrUnimplemented", query, err)
		}
	}
}

func TestResolveDateNow(t *testing.T) {
	p := resolve(t, `from users | derive { at = date.now }`)
	d, ok := p.Transforms[0].(*ir.Derive)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.Derive", p.Transforms[0])
	}
	call, ok := d.Assignments[0].Value.(*ir.Call)
	if !ok || call.Func != "std.date.now" || call.Type != ir.TypeTimestamp {
		t.Fatalf("assignment = %#v, want a std.date.now call of type timestamp", d.Assignments[0].Value)
	}

	stmt, err := parser.ParsePipeline(`from users | derive { at = date.now 1 }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("date.now with an argument = %v, want ErrInvalidArgument", err)
	}
}

func TestResolveTransformAsValue(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | derive { x = filter id }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = Resolve(stmt, usersProvider())
	if !errors.Is(err, ErrTransformAsValue) {
		t.Fatalf("err = %v, want ErrTransformAsValue", err)
	}
}

func TestResolveScalarAsTransform(t *testing.T) {
	stmt, err := parser.ParsePipeline(`from users | sum id`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = Resolve(stmt, usersProvider())
	if !errors.Is(err, ErrNotTransform) {
		t.Fatalf("err = %v, want ErrNotTransform", err)
	}
}

func TestLowerLetRelationNilProvider(t *testing.T) {
	stmts, err := parser.ParseStatements("let a = (from users | filter id == 1)")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = LowerStatement(stmts[0], nil)
	if !errors.Is(err, ErrInvalidPipeline) {
		t.Fatalf("err = %v, want ErrInvalidPipeline", err)
	}
}
