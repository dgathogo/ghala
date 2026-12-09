package parser

import (
	"strings"
	"testing"

	"ghala.dev/internal/prql/lexer"
	"ghala.dev/internal/prql/token"
)

// Fuzz targets for the PRQL parser. Every target asserts one contract: the
// parse entry points return a statement or an error — they never panic and
// never hang, regardless of input bytes.

// FuzzParsePipeline asserts ParsePipeline either returns a statement or an
// error for arbitrary text — never a panic (including stack overflow via
// pathological nesting, guarded by maxExprDepth) and never a hang.
func FuzzParsePipeline(f *testing.F) {
	seeds := []string{
		"",
		"from users",
		"not a pipeline start",
		"from",
		"from users | filter",
		`from users | filter status == "active" | select { id, name, location.city } | take 10`,
		"from users | filter id == $1 | update { name = $2 }",
		"from users | filter id == $1 | delete",
		"from users | join side:left orders (id == orders.user_id) | select { id, name, orders.price }",
		"from users | join orders",
		"from orders | derive { total = price * quantity } | filter total > 50.0 | sort { -total, id } | take 5",
		"from users | window rolling:3 (derive { s = sum age })",
		"from users | group {status} (aggregate { n = count, avg_age = average age })",
		"let a = (from users | filter age > 20)\nfrom a | join orders (a.id == orders.user_id)",
		"from users | append other",
		"from users | remove other",
		"from users | intersect other",
		`from users | derive { tier = case [ age > 30 => "hi", true => "lo" ] }`,
		`from users | filter (text.search "abc")`,
		"from t | select { }",
		"from t | take -5",
		"from t | take 999999999999999999999",
		strings.Repeat("from t | filter (", 50) + "1" + strings.Repeat(")", 50),
		"from " + strings.Repeat("a.", 300) + "b",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)
		stmt, err := ParsePipeline(input)
		if err != nil {
			return
		}
		if stmt == nil {
			t.Fatal("ParsePipeline returned nil statement and nil error")
		}
	})
}

// FuzzParseExpr asserts ParseExpr either returns an expression or an error for
// arbitrary text — never a panic (including stack overflow via pathological
// nesting, guarded by maxExprDepth) and never a hang. The expression parser is
// the most recursive part of the grammar and is otherwise only reached through
// a pipeline, so it gets its own target.
func FuzzParseExpr(f *testing.F) {
	seeds := []string{
		"",
		"1",
		"1 + 2 * 3",
		"a == b && c != d || !e",
		"x | in 1..10",
		"lo..hi",
		"..10",
		"5..",
		"..",
		"f a b",
		"math.round 2 x",
		"f k:v",
		"sum (a + b)",
		"[1, 2, {a: [3, {b: 4}]}]",
		"{a = 1, b}",
		"this",
		"that.id",
		"$1 + $id",
		`f"id={id}"`,
		"`quoted ident`",
		"@2026-09-22",
		"0x80 + 0o777 + 0b0011 + 5e9 + 1_000",
		"a ?? b ~= c",
		"a ** b ** c",
		"a // b % c",
		strings.Repeat("(", 600) + "1" + strings.Repeat(")", 600),
		strings.Repeat("!", 600) + "1",
		"from users",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		expr, err := ParseExpr(string(data))
		if err != nil {
			return
		}
		if expr == nil {
			t.Fatal("ParseExpr returned nil expression and nil error")
		}
	})
}

// FuzzParseStatement asserts ParseStatement either returns a statement or an
// error for arbitrary text — never a panic or hang — and that the dispatching
// entry point agrees with ParsePipeline: anything the pipeline parser accepts
// must also be accepted here (ParseStatement is the more permissive superset,
// since it additionally recognizes `update`/`delete` after a pipeline).
func FuzzParseStatement(f *testing.F) {
	seeds := []string{
		"",
		"from users",
		"from users | filter id == 1 | take 5",
		"from users | filter id == $1 | update { name = $2 }",
		"from users | filter id == $1 | delete",
		"create table t { id = int }",
		"drop table t",
		"insert t [ { id = 1 } ]",
		"checkpoint",
		"vacuum",
		"begin",
		"begin read only",
		"commit",
		"rollback",
		"savepoint s1",
		"release savepoint s1",
		"rollback to s1",
		`backup to "snap.ghala"`,
		"explain analyze from users",
		"prql target:sql.postgres\nfrom t",
		"bogus",
		"from",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)
		stmt, err := ParseStatement(input)
		if err == nil && stmt == nil {
			t.Fatal("ParseStatement returned nil statement and nil error")
		}
		if _, perr := ParsePipeline(input); perr == nil && err != nil {
			t.Fatalf("ParsePipeline accepted %q but ParseStatement rejected it: %v", input, err)
		}
	})
}

// FuzzParseDDL asserts ParseDDL either returns a statement or an error for
// arbitrary text — never a panic or hang.
func FuzzParseDDL(f *testing.F) {
	seeds := []string{
		"",
		"create",
		"create bogus",
		"drop",
		"drop table",
		"create table users { id = int primary_key, name = text not_null }",
		"create table users {",
		"create table users { id = }",
		"create table " + strings.Repeat("c", 100) + " { x = int }",
		"create enum UserRole { admin = 0, member = 1, guest = 2 }",
		"create enum E { }",
		"create enum E { unclosed",
		"create type Address = { street = text, zip = int }",
		"create type T = { }",
		"create view v = (from users | take 5)",
		"create index idx on users { location.zip }",
		"create index idx users { x }",
		"create text index idx_name on users { name }",
		"create table child { id = int primary_key, uid = int references users(id) on delete cascade }",
		"drop index idx_user_zip",
		"create table t { col = " + strings.Repeat("n", 100) + " }",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		stmt, err := ParseDDL(string(data))
		if err != nil {
			return
		}
		if stmt == nil {
			t.Fatal("ParseDDL returned nil statement and nil error")
		}
	})
}

// FuzzParseDML asserts ParseDML and ParseStatements either return statements
// or errors for arbitrary text — never a panic or hang.
func FuzzParseDML(f *testing.F) {
	seeds := []string{
		"",
		"insert",
		"insert users [",
		"insert users [ { } ]",
		"insert users [ { id: } ]",
		"insert users [ { id = $1, name = \"Alice\", role = \"admin\" } ]",
		`insert users [ { id = 1, name = "Alice" } ] on conflict id do update { name = excluded.name }`,
		"insert users [ { id = 1 }, { id = 2 } ]",
		"from users | filter id == $1 | update { status = \"inactive\", updated_at = @2026-09-15 }",
		"from users | update { }",
		"from users | filter id == $1 | delete",
		"begin",
		"commit",
		"rollback",
		"savepoint s1",
		"rollback to s1",
		`backup to "snap.ghala"`,
		"checkpoint",
		"vacuum",
		"begin insert t [ { id = 99 } ] rollback",
		"insert t [ { x = 1 } ] ; insert t [ { x = 2 } ]",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)

		stmt, err := ParseDML(input)
		if err == nil && stmt == nil {
			t.Fatal("ParseDML returned nil statement and nil error")
		}

		stmts, err := ParseStatements(input)
		if err == nil && len(stmts) == 0 {
			// Zero statements from a non-empty token stream is valid only when
			// every token is a separator (pipe/newline/semicolon); any other token must
			// have produced a statement or an error — never be silently dropped.
			if toks, tokErr := lexer.TokenizeAll(input); tokErr == nil {
				for _, tok := range toks {
					if tok.Type != token.TokenPipe && tok.Type != token.TokenNewline &&
						tok.Type != token.TokenSemicolon {
						t.Fatalf("ParseStatements dropped %v token %q without error for input %q",
							tok.Type, tok.Literal, input)
					}
				}
			}
		}
	})
}
