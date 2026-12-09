package prql_test

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql"
)

// fakeSchema is a fixed SchemaProvider for seam contract tests.
type fakeSchema map[string][]prql.Column

func (f fakeSchema) Schema(name string) ([]prql.Column, error) {
	cols, ok := f[name]
	if !ok {
		return nil, errors.New("table not found: " + name)
	}
	return cols, nil
}

func (f fakeSchema) Enum(name string) (prql.EnumType, bool) {
	if name == "userrole" || name == "UserRole" {
		return prql.EnumType{
			ID: 42,
			Members: []prql.EnumMember{
				{Name: "admin", Value: 0},
				{Name: "member", Value: 1},
			},
		}, true
	}
	return prql.EnumType{}, false
}

func (f fakeSchema) UniqueConstraints(string) ([][]string, bool) { return nil, false }
func (f fakeSchema) Composite(string) ([]prql.Column, bool)      { return nil, false }

func seamSchema() prql.SchemaProvider {
	return fakeSchema{
		"users": {
			{Name: "id", Type: prql.TypeInt},
			{Name: "name", Type: prql.TypeText},
		},
	}
}

// TestCompile_LowersScript confirms that Compile parses and lowers a multi-statement
// PRQL script into resolved prql.Statement IR values in order.
func TestCompile_LowersScript(t *testing.T) {
	stmts, err := prql.Compile(`
create table users { id = int primary_key, name = text }
insert users [ { id = 1, name = "Alice" } ]
`, seamSchema())
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	if len(stmts) != 2 {
		t.Fatalf("got %d statements, want 2", len(stmts))
	}
	if _, ok := stmts[0].(*prql.CreateTableStmt); !ok {
		t.Fatalf("statement 0 = %T, want *prql.CreateTableStmt", stmts[0])
	}
	if _, ok := stmts[1].(*prql.InsertStmt); !ok {
		t.Fatalf("statement 1 = %T, want *prql.InsertStmt", stmts[1])
	}
}

// TestCompile_LetBindings confirms a `let` binding declared by one statement
// resolves in the ones that follow, and that the binding itself is not returned
// as an executable statement.
func TestCompile_LetBindings(t *testing.T) {
	stmts, err := prql.Compile(`
let min_id = 1
from users | filter id >= min_id
`, seamSchema())
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("got %d statements, want 1 (the let is compile-time only)", len(stmts))
	}
	ps, ok := stmts[0].(*prql.PipelineStmt)
	if !ok {
		t.Fatalf("statement 0 = %T, want *prql.PipelineStmt", stmts[0])
	}
	if _, ok := ps.Pipeline.Transforms[0].(*prql.Filter); !ok {
		t.Fatalf("transform 0 = %T, want *prql.Filter", ps.Pipeline.Transforms[0])
	}
}

// TestCompile_LetRelational confirms a relation binding is inlined by a later
// `from`.
func TestCompile_LetRelational(t *testing.T) {
	stmts, err := prql.Compile(`
let adults = (from users | filter id > 1)
from adults | select { name }
`, seamSchema())
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	ps, ok := stmts[0].(*prql.PipelineStmt)
	if !ok || ps.Pipeline.Subquery == nil || ps.Pipeline.Subquery.Source != "users" {
		t.Fatalf("from adults did not inline the bound pipeline: %#v", stmts[0])
	}
}

// TestCompileQuery_Script confirms CompileQuery resolves a `let` script to its
// final pipeline and rejects scripts that are not read queries.
func TestCompileQuery_Script(t *testing.T) {
	p, err := prql.CompileQuery(`
let min_id = 1
from users | filter id >= min_id
`, seamSchema())
	if err != nil {
		t.Fatalf("CompileQuery error: %v", err)
	}
	if p.Source != "users" {
		t.Fatalf("p.Source = %q, want users", p.Source)
	}

	// A statement that is not a `let` or a pipeline is not a query.
	if _, err := prql.CompileQuery(`insert users [ { id = 1 } ]`, seamSchema()); !errors.Is(err, prql.ErrNotQuery) {
		t.Errorf("CompileQuery(insert) err = %v, want ErrNotQuery", err)
	}
	// A script with no pipeline has no result.
	if _, err := prql.CompileQuery(`let x = 1`, seamSchema()); !errors.Is(err, prql.ErrNotQuery) {
		t.Errorf("CompileQuery(let only) err = %v, want ErrNotQuery", err)
	}
	// explain and explain analyze propagate through leading let bindings.
	ep, err := prql.CompileQuery("explain analyze let u = (from users | filter id == 1)\nfrom u", seamSchema())
	if err != nil {
		t.Fatalf("CompileQuery(explain analyze let): %v", err)
	}
	if !ep.Explain || !ep.Analyze {
		t.Errorf("CompileQuery(explain analyze let): Explain=%v Analyze=%v, want true/true", ep.Explain, ep.Analyze)
	}
}

// TestCompilePipeline_Resolves confirms that CompilePipeline resolves a single
// pipeline query against the schema provider without exposing internal parser/ast types.
func TestCompilePipeline_Resolves(t *testing.T) {
	p, err := prql.CompilePipeline(`from users | select { id }`, seamSchema())
	if err != nil {
		t.Fatalf("CompilePipeline error: %v", err)
	}
	if p.Source != "users" {
		t.Fatalf("p.Source = %q, want 'users'", p.Source)
	}
	if len(p.Columns) != 1 || p.Columns[0].Name != "id" {
		t.Fatalf("unexpected columns: %v", p.Columns)
	}
}

// TestParseStatements_ThenLower confirms the statement-by-statement compile loop
// used by the engine coordinator: parse once into opaque handles, lower sequentially.
func TestParseStatements_ThenLower(t *testing.T) {
	stmts, err := prql.ParseStatements("begin\ncommit")
	if err != nil {
		t.Fatalf("ParseStatements error: %v", err)
	}
	if len(stmts) != 2 {
		t.Fatalf("got %d statements, want 2", len(stmts))
	}
	lowered0, err := prql.Lower(stmts[0], seamSchema())
	if err != nil {
		t.Fatalf("Lower(0) error: %v", err)
	}
	if bg, ok := lowered0.(*prql.BeginStmt); !ok || bg.ReadOnly {
		t.Fatalf("statement 0 = %#v, want *prql.BeginStmt{ReadOnly:false}", lowered0)
	}
	lowered1, err := prql.Lower(stmts[1], seamSchema())
	if err != nil {
		t.Fatalf("Lower(1) error: %v", err)
	}
	if admin, ok := lowered1.(*prql.AdminStmt); !ok || admin.Kind != "commit" {
		t.Fatalf("statement 1 = %#v, want *prql.AdminStmt{Kind:commit}", lowered1)
	}
}

// TestBareDeclarations_Rejected confirms bare type and bare enum declarations are
// rejected in PRQL v1.0.
func TestBareDeclarations_Rejected(t *testing.T) {
	queries := []string{
		`type Address = { street = text }`,
		`enum UserRole { admin = 0, member = 1 }`,
	}
	for _, q := range queries {
		if _, err := prql.Compile(q, seamSchema()); err == nil {
			t.Errorf("Compile(%q) succeeded, want error", q)
		}
	}
}

// TestTypeName_Carried confirms that declared type names cross the seam on ColumnDef
// and TypeField definitions so the backend can map user types by identity.
func TestTypeName_Carried(t *testing.T) {
	stmts, err := prql.Compile(`
create type Address = { street = text, zip = int }
create table users { id = int, location = Address }
`, seamSchema())
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}

	ct, ok := stmts[0].(*prql.CreateTypeStmt)
	if !ok {
		t.Fatalf("statement 0 = %T, want *prql.CreateTypeStmt", stmts[0])
	}
	if ct.Fields[0].TypeName != "text" || ct.Fields[1].TypeName != "int" {
		t.Errorf("composite field type names: %q, %q", ct.Fields[0].TypeName, ct.Fields[1].TypeName)
	}

	tbl, ok := stmts[1].(*prql.CreateTableStmt)
	if !ok {
		t.Fatalf("statement 1 = %T, want *prql.CreateTableStmt", stmts[1])
	}
	if tbl.Columns[0].TypeName != "int" || tbl.Columns[1].TypeName != "address" {
		t.Errorf("column type names: %q, %q", tbl.Columns[0].TypeName, tbl.Columns[1].TypeName)
	}
	if tbl.Columns[1].Type != prql.TypeUnknown {
		t.Errorf("user-defined column type = %v, want TypeUnknown", tbl.Columns[1].Type)
	}
}

// TestEnumMemberRef_Resolves confirms that enum member references (e.g. UserRole.admin)
// resolve to an EnumRef carrying the enum's opaque identity and member index.
func TestEnumMemberRef_Resolves(t *testing.T) {
	p, err := prql.CompilePipeline(`from users | derive { r = UserRole.admin }`, seamSchema())
	if err != nil {
		t.Fatalf("CompilePipeline error: %v", err)
	}
	derive, ok := p.Transforms[0].(*prql.Derive)
	if !ok {
		t.Fatalf("transform 0 = %T, want *prql.Derive", p.Transforms[0])
	}
	ref, ok := derive.Assignments[0].Value.(*prql.EnumRef)
	if !ok {
		t.Fatalf("assignment value = %T, want *prql.EnumRef", derive.Assignments[0].Value)
	}
	if ref.EnumID != 42 || ref.Member != "admin" || ref.Index != 0 {
		t.Errorf("enum ref = %#v, want EnumID=42, Member=admin, Index=0", ref)
	}
}

func TestV1CompileSeamLowering(t *testing.T) {
	stmts, err := prql.Compile(`
		let min_id = 1
		create view v_users = (from users | filter id >= min_id | select { id, name })
		begin read only
		release sp1
		vacuum
		drop view if exists v_users
		from users | filter name ~ "ali" | join side:anti users (==id)
	`, seamSchema())
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	if len(stmts) != 6 {
		t.Fatalf("got %d statements, want 6", len(stmts))
	}
	cv, ok := stmts[0].(*prql.CreateViewStmt)
	if !ok || cv.ReturnsRows() {
		t.Fatalf("stmt 0 = %T, want *prql.CreateViewStmt with ReturnsRows() == false", stmts[0])
	}
	bg, ok := stmts[1].(*prql.BeginStmt)
	if !ok || !bg.ReadOnly || bg.ReturnsRows() {
		t.Fatalf("stmt 1 = %#v, want *prql.BeginStmt{ReadOnly:true}", stmts[1])
	}
	if _, ok := stmts[2].(*prql.ReleaseStmt); !ok {
		t.Fatalf("stmt 2 = %T, want *prql.ReleaseStmt", stmts[2])
	}
	if _, ok := stmts[3].(*prql.VacuumStmt); !ok {
		t.Fatalf("stmt 3 = %T, want *prql.VacuumStmt", stmts[3])
	}
	if dv, ok := stmts[4].(*prql.DropViewStmt); !ok || !dv.IfExists {
		t.Fatalf("stmt 4 = %#v, want *prql.DropViewStmt{IfExists:true}", stmts[4])
	}
	if !stmts[5].ReturnsRows() {
		t.Errorf("stmt 5 ReturnsRows() = false, want true")
	}
}
