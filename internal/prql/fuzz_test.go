package prql

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// Fuzz targets for the PRQL language frontier. Every target asserts one contract:
// the parse/tokenize entry points return a result or an error — they never panic
// and never hang, regardless of input bytes.

// maxTokenDrain bounds lexer draining in FuzzNextToken as a hang tripwire.
// Real inputs of any size produce at most one token per rune; anything beyond
// this bound would indicate a lexer loop that no longer consumes input.
const maxTokenDrain = 1 << 20

func drainLexer(tb testing.TB, input string) {
	l := NewLexer(input)
	for range maxTokenDrain {
		tok, err := l.NextToken()
		if err != nil {
			// Lexical errors are valid outcomes; they must be sentinel errors.
			validErr := errors.Is(err, ErrUnterminatedString) ||
				errors.Is(err, ErrUnterminatedBlob) ||
				errors.Is(err, ErrInvalidDate)
			if !validErr {
				tb.Fatalf("unexpected error type %T: %v", err, err)
			}
			return
		}
		if tok.Type == TokenEOF {
			return
		}
		// Lowercasing can expand literals (e.g. U+0130 'İ' -> 'i'+U+0307), so
		// allow a conservative 3x expansion over the raw input length.
		if len(tok.Literal) > 3*len(input)+16 {
			tb.Fatalf("token literal %d bytes exceeds plausible expansion of input size %d",
				len(tok.Literal), len(input))
		}
	}
	tb.Fatalf("lexer failed to reach EOF within %d tokens (possible infinite loop)", maxTokenDrain)
}

// FuzzNextToken exercises the lexer rune-by-rune: every token stream must
// terminate, and string/blob/date literals must either close cleanly or fail
// with their sentinel error.
func FuzzNextToken(f *testing.F) {
	seeds := []string{
		"",
		" ",
		"\n\n\n",
		"# comment only",
		"from users",
		`from users | filter status == "active" | select { id, name } | take 10`,
		`"unterminated`,
		`'unterminated`,
		`"escapes \n \t \\ \" \' end"`,
		"`blob-payload`",
		"`unterminated-blob",
		"@2026-09-22",
		"@",
		"$1 $2 $abc",
		"[1, 2, {a: [3, {b: 4}]}]",
		"(((((((((1)))))))))",
		strings.Repeat("(", 600) + "1" + strings.Repeat(")", 600),
		"ident_Ünïcødé != 1 && flag == true || x <= 3.14",
		"-- no such comment style ##",
		"a==b!=c<=d>=e<f>g=h|i&j",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	// Single-byte sweep: every rune boundary the lexer switches on.
	for _, b := range []byte{'|', '[', ']', '{', '}', '(', ')', ':', ',', '.', '=', '!', '<', '>', '&', '+', '-', '*', '/', '%', '$', '@', '`', '\'', '"', '#', '\\', 0x00, 0xFF} {
		f.Add([]byte{b})
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		drainLexer(t, string(data))
	})
}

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
			if toks, tokErr := TokenizeAll(input); tokErr == nil {
				for _, tok := range toks {
					if tok.Type != TokenPipe && tok.Type != TokenNewline {
						t.Fatalf("ParseStatements dropped %v token %q without error for input %q",
							tok.Type, tok.Literal, input)
					}
				}
			}
		}
	})
}

// FuzzTokenizeAssertUTF8 checks that every literal the lexer emits for valid
// UTF-8 input remains valid UTF-8 (raw slice or unescaped rewrite must not
// corrupt multi-byte runes).
func FuzzTokenizeAssertUTF8(f *testing.F) {
	seeds := []string{
		"from üsers | filter náme == 'Ünïcødé ✓'",
		`"日本語テキスト"`,
		"'emoji 🎉🚀 literal'",
		"`raw bytes ñ`",
		"café == 'naïve'",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)
		if !utf8.Valid(data) {
			// Invalid UTF-8 input may produce invalid literals; skip.
			return
		}
		tokens, err := TokenizeAll(input)
		if err != nil {
			return
		}
		for _, tok := range tokens {
			if !utf8.ValidString(tok.Literal) {
				t.Fatalf("token %v emitted invalid UTF-8 literal %q for input %q", tok.Type, tok.Literal, input)
			}
		}
	})
}
