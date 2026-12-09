package parser

import (
	"strings"
	"testing"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

func TestV1LimitsAndPools(t *testing.T) {
	if MaxQueryBytes != 1<<20 {
		t.Fatalf("MaxQueryBytes = %d, want %d", MaxQueryBytes, 1<<20)
	}
	if MaxASTDepth != 128 {
		t.Fatalf("MaxASTDepth = %d, want 128", MaxASTDepth)
	}

	// 129 nested parens exceeds MaxASTDepth (128).
	deep := strings.Repeat("(", 129) + "1" + strings.Repeat(")", 129)
	if _, err := ParseExpr(deep); err == nil {
		t.Error("expected MaxASTDepth error for 129 nested parens")
	}

	// Custom depth limit via NewParserWithLimit.
	tokens := []token.Token{
		{Type: token.TokenLParen, Literal: "("},
		{Type: token.TokenLParen, Literal: "("},
		{Type: token.TokenNumber, Literal: "1"},
		{Type: token.TokenRParen, Literal: ")"},
		{Type: token.TokenRParen, Literal: ")"},
	}
	p := NewParserWithLimit(tokens, 2)
	if _, err := p.ParseExpression(precLowest); err == nil {
		t.Error("expected NewParserWithLimit(tokens, 2) to reject depth 3")
	}

	// >1 MiB query rejected by ParseStatements, accepted by ParseStatementsWithLimit.
	big := `insert t [ { b = x"` + strings.Repeat("ab", 600*1024) + `" } ]`
	if _, err := ParseStatements(big); err == nil {
		t.Error("expected ParseStatements(>1 MiB) to fail")
	}
	stmts, err := ParseStatementsWithLimit(big, 2*1024*1024)
	if err != nil || len(stmts) != 1 {
		t.Fatalf("ParseStatementsWithLimit err=%v len=%d", err, len(stmts))
	}
}

func TestV1BlobLiteralParsing(t *testing.T) {
	expr, err := ParseExpr(`x"deadbeef"`)
	if err != nil {
		t.Fatalf("ParseExpr blob err = %v", err)
	}
	lit, ok := expr.(*ast.LiteralExpr)
	if !ok || lit.Type != token.TokenBlob || lit.Value != "deadbeef" {
		t.Fatalf("got %#v, want TokenBlob deadbeef", expr)
	}
}

func TestV1SemicolonsAndMultilineParens(t *testing.T) {
	stmts, err := ParseStatements(`begin; insert t [ { id = 1 } ]; commit;`)
	if err != nil {
		t.Fatalf("ParseStatements(semicolons) err = %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("got %d statements, want 3", len(stmts))
	}

	// Semicolon must NOT act as a pipe inside a pipeline.
	if _, err := ParsePipeline(`from users ; take 5`); err == nil {
		t.Error("expected ParsePipeline(`from users ; take 5`) to fail")
	}

	// Multi-line (...) must NOT prematurely terminate the enclosing statement.
	stmts, err = ParseStatements(`
create view active_users = (
  from users
  filter active == true
  select { id, name }
)
let adults = (
  from users
  filter age >= 18
)
from adults | filter (
  a == 1 &&
  b == 2
) | group { dept } (
  filter ok == true
  aggregate { n = count }
)
`)
	if err != nil {
		t.Fatalf("ParseStatements(multiline parens) err = %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("got %d statements, want 3", len(stmts))
	}
	cv, ok := stmts[0].(*ast.CreateViewStmt)
	if !ok || cv.Name != "active_users" || len(cv.Query.Calls) != 3 {
		t.Fatalf("stmt 0 = %#v, want 3-step CreateViewStmt", stmts[0])
	}
}

func TestV1QuotedProvenance(t *testing.T) {
	expr, err := ParseExpr("`date`.now")
	if err != nil {
		t.Fatalf("ParseExpr err = %v", err)
	}
	fa, ok := expr.(*ast.FieldAccessExpr)
	if !ok || fa.Quoted {
		t.Fatalf("fa = %#v, want unquoted field", expr)
	}
	root, ok := fa.Parent.(*ast.IdentExpr)
	if !ok || !root.Quoted || root.Name != "date" {
		t.Fatalf("root = %#v, want Quoted=true Name=date", fa.Parent)
	}

	// 1-segment backticked column name with a dot must be accepted in create table.
	stmt, err := ParseDDL("create table `my.tbl` { `a.b` = text, `select` = int }")
	if err != nil {
		t.Fatalf("ParseDDL quoted dot col err = %v", err)
	}
	tbl := stmt.(*ast.CreateTableStmt)
	if !tbl.Quoted || tbl.Name != "my.tbl" {
		t.Errorf("tbl = %#v", tbl)
	}
	if !tbl.Columns[0].Quoted || tbl.Columns[0].Name != "a.b" {
		t.Errorf("col0 = %#v", tbl.Columns[0])
	}
	if !tbl.Columns[1].Quoted || tbl.Columns[1].Name != "select" {
		t.Errorf("col1 = %#v", tbl.Columns[1])
	}
}

func TestV1DDLAndAdmin(t *testing.T) {
	// create view variants + mutual exclusion
	v1, err := ParseDDL(`create or replace view v = (from users | take 5)`)
	if err != nil || !v1.(*ast.CreateViewStmt).OrReplace {
		t.Fatalf("create or replace view: stmt=%#v err=%v", v1, err)
	}
	v2, err := ParseDDL(`create view if not exists v = (from users)`)
	if err != nil || !v2.(*ast.CreateViewStmt).IfNotExists {
		t.Fatalf("create view if not exists: stmt=%#v err=%v", v2, err)
	}
	if _, err := ParseDDL(`create or replace view if not exists v = (from users)`); err == nil {
		t.Error("expected error when both 'or replace' and 'if not exists' are given")
	}

	// create type = { ... } single form
	if _, err := ParseDDL(`create type T = { x = int }`); err != nil {
		t.Errorf("create type T = { x = int } err = %v", err)
	}
	if _, err := ParseDDL(`create type T { x = int }`); err == nil {
		t.Error("expected error for legacy create type without '='")
	}
	if _, err := ParseStatement(`type T = { x = int }`); err == nil {
		t.Error("expected error for removed bare type declaration")
	}
	if _, err := ParseStatement(`enum E { a = 0 }`); err == nil {
		t.Error("expected error for removed bare enum declaration")
	}

	// create table: primary_key, check (<expr>), newline-separated columns
	tblStmt, err := ParseDDL(`create table items {
		id = int primary_key
		price = int check (price > 0)
		primary_key { id }
	}`)
	if err != nil {
		t.Fatalf("create table newline-tolerant err = %v", err)
	}
	tbl := tblStmt.(*ast.CreateTableStmt)
	if len(tbl.Columns) != 2 || len(tbl.PrimaryKey) != 1 || tbl.Columns[1].CheckText != "price > 0" {
		t.Fatalf("unexpected table AST: %#v", tbl)
	}
	if _, err := ParseDDL(`create table t { a = int, primary key { a } }`); err == nil {
		t.Error("expected error for legacy 'primary key' (space instead of underscore)")
	}
	if _, err := ParseDDL(`create table t { age = int check age >= 0 }`); err == nil {
		t.Error("expected error for unparenthesized check constraint")
	}

	// create [unique] index optional name, expr key, include
	idxStmt, err := ParseDDL(
		`create unique index if not exists on users { org_id, (text.lower email) } include { name, role }`,
	)
	if err != nil {
		t.Fatalf("create index err = %v", err)
	}
	idx := idxStmt.(*ast.CreateIndexStmt)
	if !idx.Unique || !idx.IfNotExists || idx.Name != "" || len(idx.Keys) != 2 ||
		idx.Keys[0].Column != "org_id" || idx.Keys[1].Expr == nil || len(idx.Include) != 2 {
		t.Fatalf("unexpected CreateIndexStmt: %#v", idx)
	}

	// create text index optional name + tokenizer:
	tidxStmt, err := ParseDDL(`create text index on docs { title, body } tokenizer:trigram`)
	if err != nil {
		t.Fatalf("create text index err = %v", err)
	}
	tidx := tidxStmt.(*ast.CreateIndexStmt)
	if !tidx.Text || tidx.Name != "" || tidx.Tokenizer != "trigram" || len(tidx.Columns) != 2 {
		t.Fatalf("unexpected text CreateIndexStmt: %#v", tidx)
	}
	if _, err := ParseDDL(`create text index on docs { title } tokenizer:porter`); err == nil {
		t.Error("expected error for invalid tokenizer")
	}

	// drop all 5 kinds + if exists
	for _, q := range []string{
		"drop table if exists t",
		"drop view if exists v",
		"drop index if exists idx",
		"drop type if exists T",
		"drop enum if exists E",
	} {
		if _, err := ParseDDL(q); err != nil {
			t.Errorf("%q err = %v", q, err)
		}
	}

	// tx_admin_stmt: begin read only, release, vacuum
	s1, err := ParseStatement("begin read only")
	if err != nil || !s1.(*ast.BeginStmt).ReadOnly {
		t.Fatalf("begin read only: stmt=%#v err=%v", s1, err)
	}
	s2, err := ParseStatement("release savepoint sp1")
	if err != nil || s2.(*ast.ReleaseStmt).Name != "sp1" {
		t.Fatalf("release savepoint: stmt=%#v err=%v", s2, err)
	}
	s3, err := ParseStatement("release sp1")
	if err != nil || s3.(*ast.ReleaseStmt).Name != "sp1" {
		t.Fatalf("release: stmt=%#v err=%v", s3, err)
	}
	if s4, err := ParseStatement("vacuum"); err != nil {
		t.Fatalf("vacuum err = %v", err)
	} else if _, ok := s4.(*ast.VacuumStmt); !ok {
		t.Fatalf("vacuum = %T, want *ast.VacuumStmt", s4)
	}
}

func TestV1DMLAndQueryAndRemovals(t *testing.T) {
	// Piped returning accepted; unpiped rejected.
	for _, good := range []string{
		`insert t [ { id = 1 } ] | returning { id }`,
		`from t | insert dst | returning { id }`,
		`from t | filter id == 1 | update { name = "x" } | returning { id }`,
		`from t | filter id == 1 | delete | returning { id }`,
		`insert t [ { a = 1, b = 2 } ] on conflict { a, b } do update { b = excluded.b } filter b != excluded.b | returning { a }`,
	} {
		if _, err := ParseStatement(good); err != nil {
			t.Errorf("ParseStatement(%q) err = %v", good, err)
		}
	}

	for _, bad := range []string{
		`insert t [ { id = 1 } ] returning { id }`,
		`from t | update { name = "x" } returning { id }`,
		`from t | delete returning { id }`,
		`insert t [ { id : 1 } ]`,
		`from t | update { name : "x" }`,
		`from t | update name = "x"`,
		`insert t [ { id = 1 } ] on conflict id do update { name = "x" } where id > 0`,
	} {
		if _, err := ParseStatement(bad); err == nil {
			t.Errorf("ParseStatement(%q) succeeded, want v1.0 error", bad)
		}
	}

	// semi/anti joins and search transform
	for _, q := range []string{
		`from users | join side:semi orders (==user_id)`,
		`from users | join side:anti orders (==user_id)`,
		`from docs | search "rust" on:{title, body} weights:{title = 2.0, body = 1.0} score:s index:idx mode:forgiving`,
		`from docs | search "rust" on:title mode:strict`,
	} {
		if _, err := ParsePipeline(q); err != nil {
			t.Errorf("ParsePipeline(%q) err = %v", q, err)
		}
	}

	// Removed v0.3 constructs rejected.
	for _, removed := range []string{
		`from users | select { s"version()" }`,
		`module m { let x = 1 }`,
		`module m`,
		`import foo.bar`,
		`internal x = 1`,
		`from users | into y`,
		`from users | take 1 into y`,
		`flush`,
		`flush indexes`,
	} {
		if _, err := ParseStatement(removed); err == nil {
			t.Errorf("ParseStatement(%q) succeeded, want rejection of removed v0.3 syntax", removed)
		}
	}
}

func TestV1MultilineOperatorPrecedence(t *testing.T) {
	// (1 + 2\n * 3) must bind `*` tighter than `+`: 1 + (2 * 3).
	e1, err := ParseExpr("(1 + 2\n * 3)")
	if err != nil {
		t.Fatalf("ParseExpr((1 + 2\\n * 3)) err = %v", err)
	}
	b1, ok := e1.(*ast.BinaryExpr)
	if !ok || b1.Op != token.TokenPlus {
		t.Fatalf("(1 + 2\\n * 3) root = %#v, want BinaryExpr(+)", e1)
	}
	r1, ok := b1.Right.(*ast.BinaryExpr)
	if !ok || r1.Op != token.TokenStar {
		t.Fatalf("(1 + 2\\n * 3) right = %#v, want BinaryExpr(*)", b1.Right)
	}

	// (a || b\n && c) must bind `&&` tighter than `||`: a || (b && c).
	e2, err := ParseExpr("(a || b\n && c)")
	if err != nil {
		t.Fatalf("ParseExpr((a || b\\n && c)) err = %v", err)
	}
	b2, ok := e2.(*ast.BinaryExpr)
	if !ok || b2.Op != token.TokenOr {
		t.Fatalf("(a || b\\n && c) root = %#v, want BinaryExpr(||)", e2)
	}
	r2, ok := b2.Right.(*ast.BinaryExpr)
	if !ok || r2.Op != token.TokenAnd {
		t.Fatalf("(a || b\\n && c) right = %#v, want BinaryExpr(&&)", b2.Right)
	}

	// Nested parens with ** tighter than * tighter than +.
	e3, err := ParseExpr("((1 + 2\n * 3)\n + 4 * 5\n ** 2)")
	if err != nil {
		t.Fatalf("nested parens err = %v", err)
	}
	b3, ok := e3.(*ast.BinaryExpr)
	if !ok || b3.Op != token.TokenPlus {
		t.Fatalf("nested root = %#v, want BinaryExpr(+)", e3)
	}
	mul3, ok := b3.Right.(*ast.BinaryExpr)
	if !ok || mul3.Op != token.TokenStar {
		t.Fatalf("nested right = %#v, want BinaryExpr(*)", b3.Right)
	}
	if pow3, ok := mul3.Right.(*ast.BinaryExpr); !ok || pow3.Op != token.TokenPow {
		t.Fatalf("nested mul.Right = %#v, want BinaryExpr(**)", mul3.Right)
	}

	// Multiline check (\n a || b\n && c\n) must preserve `&&` > `||`.
	ddl, err := ParseDDL("create table t { x = int check (\n a || b\n && c\n) }")
	if err != nil {
		t.Fatalf("multiline check err = %v", err)
	}
	chk, ok := ddl.(*ast.CreateTableStmt).Columns[0].Check.(*ast.BinaryExpr)
	if !ok || chk.Op != token.TokenOr {
		t.Fatalf("check root = %#v, want BinaryExpr(||)", ddl.(*ast.CreateTableStmt).Columns[0].Check)
	}
	if chkAnd, ok := chk.Right.(*ast.BinaryExpr); !ok || chkAnd.Op != token.TokenAnd {
		t.Fatalf("check right = %#v, want BinaryExpr(&&)", chk.Right)
	}

	// Multiline filter inside pipeline and create view.
	if _, err := ParsePipeline("from users | filter (\n a == 1 || b == 2\n && c == 3\n)"); err != nil {
		t.Errorf("multiline filter pipeline err = %v", err)
	}
	if _, err := ParseDDL("create view v = (\n from users\n filter a == 1 || b == 2\n && c == 3\n)"); err != nil {
		t.Errorf("multiline view filter err = %v", err)
	}
}

func TestV1MultilineDotDepthAndQuotedFromDML(t *testing.T) {
	deep := "(a" + strings.Repeat("\n.a", 200) + ")"
	if _, err := ParseExpr(deep); err == nil {
		t.Error("expected MaxASTDepth error for multiline 200-segment dotted chain")
	}
	if _, err := ParsePipeline("from users | filter " + deep); err == nil {
		t.Error("expected MaxASTDepth error for multiline 200-segment dotted chain in filter")
	}

	if _, err := ParseDML("`from` users | delete"); err == nil {
		t.Error("expected ParseDML to reject backtick-quoted `from`")
	}
}
