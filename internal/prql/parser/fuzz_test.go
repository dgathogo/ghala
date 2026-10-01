package parser

import (
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/lexer"
	"github.com/dgathogo/zenithdb/internal/prql/token"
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
		"from users | filter id == $1 | update { name: $2 }",
		"from users | filter id == $1 | delete",
		"from users | join orders [on: id == orders.user_id, side: left] | select { id, name, orders.price }",
		"from users | join orders [side: inner]",
		"from orders | derive { total = price * quantity } | filter total > 50.0 | sort { -total, id } | take 5",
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

// FuzzParseDDL asserts ParseDDL either returns a statement or an error for
// arbitrary text — never a panic or hang.
func FuzzParseDDL(f *testing.F) {
	seeds := []string{
		"",
		"create",
		"create bogus",
		"drop",
		"drop table",
		"create table users [ id: int64 primary_key, name: string not_null ]",
		"create table users [",
		"create table users [ id: ]",
		"create table " + strings.Repeat("c", 100) + " [ x: int ]",
		"create enum UserRole [ 'admin', 'member', 'guest' ]",
		"create enum E [ ]",
		"create enum E [ 'unclosed ]",
		"create type Address [ street: string, zip: int64 ]",
		"create type T [:]",
		"create index idx on users [ location.zip ]",
		"create index idx users [ x ]",
		"drop index idx_user_zip",
		"create table t [ col: " + strings.Repeat("n", 100) + " ]",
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
		`insert users [ { id: $1, name: "Alice", role: "admin" } ]`,
		"insert users [ { id: 1 }, { id: 2 } ]",
		"from users | filter id == $1 | update { status: \"inactive\", updated_at: @2026-09-15 }",
		"from users | update { }",
		"from users | filter id == $1 | delete",
		"begin",
		"commit",
		"rollback",
		"checkpoint",
		"flush indexes",
		"flush",
		"begin insert t [ { id: 99 } ] rollback",
		"insert t [ { x: 1 } ] ; insert t [ { x: 2 } ]",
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
			// every token is a separator (pipe/newline); any other token must
			// have produced a statement or an error — never be silently dropped.
			if toks, tokErr := lexer.TokenizeAll(input); tokErr == nil {
				for _, tok := range toks {
					if tok.Type != token.TokenPipe && tok.Type != token.TokenNewline {
						t.Fatalf("ParseStatements dropped %v token %q without error for input %q",
							tok.Type, tok.Literal, input)
					}
				}
			}
		}
	})
}
