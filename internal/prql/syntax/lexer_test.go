package syntax

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/prql/token"
)

func TestLexerPipelineInline(t *testing.T) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := []struct {
		typ token.Type
		lit string
	}{
		{token.TokenIdentifier, "from"},
		{token.TokenIdentifier, "users"},
		{token.TokenPipe, "|"},
		{token.TokenIdentifier, "filter"},
		{token.TokenIdentifier, "status"},
		{token.TokenEq, "=="},
		{token.TokenString, "active"},
		{token.TokenPipe, "|"},
		{token.TokenIdentifier, "select"},
		{token.TokenLBrace, "{"},
		{token.TokenIdentifier, "id"},
		{token.TokenComma, ","},
		{token.TokenIdentifier, "name"},
		{token.TokenComma, ","},
		{token.TokenIdentifier, "location"},
		{token.TokenDot, "."},
		{token.TokenIdentifier, "city"},
		{token.TokenRBrace, "}"},
		{token.TokenPipe, "|"},
		{token.TokenIdentifier, "take"},
		{token.TokenNumber, "10"},
	}

	if len(tokens) != len(expected) {
		t.Fatalf("token count mismatch: got %d, want %d", len(tokens), len(expected))
	}

	for i, exp := range expected {
		if tokens[i].Type != exp.typ {
			t.Errorf(
				"[%d] type mismatch: got %v, want %v (literal %q)",
				i,
				tokens[i].Type,
				exp.typ,
				tokens[i].Literal,
			)
		}
		if tokens[i].Literal != exp.lit {
			t.Errorf("[%d] literal mismatch: got %q, want %q", i, tokens[i].Literal, exp.lit)
		}
	}
}

func TestLexerArrows(t *testing.T) {
	tokens, err := TokenizeAll("x -> y => z")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []struct {
		typ token.Type
		lit string
	}{
		{token.TokenIdentifier, "x"},
		{token.TokenArrow, "->"},
		{token.TokenIdentifier, "y"},
		{token.TokenFatArrow, "=>"},
		{token.TokenIdentifier, "z"},
	}
	if len(tokens) != len(want) {
		t.Fatalf("token count = %d, want %d", len(tokens), len(want))
	}
	for i, w := range want {
		if tokens[i].Type != w.typ || tokens[i].Literal != w.lit {
			t.Errorf(
				"[%d] = (%v, %q), want (%v, %q)",
				i,
				tokens[i].Type,
				tokens[i].Literal,
				w.typ,
				w.lit,
			)
		}
	}
}

func TestLexerRange(t *testing.T) {
	tokens, err := TokenizeAll("take 101..110")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []struct {
		typ token.Type
		lit string
	}{
		{token.TokenIdentifier, "take"},
		{token.TokenNumber, "101"},
		{token.TokenRange, ".."},
		{token.TokenNumber, "110"},
	}
	if len(tokens) != len(want) {
		t.Fatalf("token count = %d, want %d", len(tokens), len(want))
	}
	for i, w := range want {
		if tokens[i].Type != w.typ || tokens[i].Literal != w.lit {
			t.Errorf(
				"[%d] = (%v, %q), want (%v, %q)",
				i,
				tokens[i].Type,
				tokens[i].Literal,
				w.typ,
				w.lit,
			)
		}
	}

	// A decimal point is not a range.
	dec, err := TokenizeAll("1.5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(dec) != 1 || dec[0].Type != token.TokenNumber || dec[0].Literal != "1.5" {
		t.Errorf("1.5 lexed as %v, want a single number token", dec)
	}
}

func TestLexerSpaceBefore(t *testing.T) {
	// `in ..10`: the `..` is separated from `in` by whitespace, but adjacent to
	// `10`. This is what makes range binding whitespace-sensitive.
	tokens, err := TokenizeAll("in ..10")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tokens) != 3 {
		t.Fatalf("token count = %d, want 3", len(tokens))
	}
	if tokens[0].SpaceBefore {
		t.Error("`in` should not be preceded by whitespace")
	}
	if !tokens[1].SpaceBefore {
		t.Error("`..` should be preceded by whitespace")
	}
	if tokens[2].SpaceBefore {
		t.Error("`10` should be adjacent to `..`")
	}

	// `lo..hi`: the `..` is adjacent on both sides.
	tokens, err = TokenizeAll("lo..hi")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tokens) != 3 || tokens[1].SpaceBefore {
		t.Errorf("`..` in lo..hi should be adjacent, got %v", tokens)
	}
}

func TestLexerNumbers(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"1_000_000", "1_000_000"},
		{"5e9", "5e9"},
		{"5e-9", "5e-9"},
		{"5e+9", "5e+9"},
		{"0x80", "0x80"},
		{"0o777", "0o777"},
		{"0b0011", "0b0011"},
		{"1.000_000_1", "1.000_000_1"},
	}
	for _, tt := range tests {
		toks, err := TokenizeAll(tt.input)
		if err != nil {
			t.Fatalf("tokenize %q: %v", tt.input, err)
		}
		if len(toks) != 1 || toks[0].Type != token.TokenNumber || toks[0].Literal != tt.want {
			t.Errorf("%q lexed as %v, want one number %q", tt.input, toks, tt.want)
		}
	}
}

func TestLexerLineWrap(t *testing.T) {
	input := "from artists\nselect x =\n\\ a == 1\n\\ || b == 2"
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	newlines := 0
	for _, tok := range tokens {
		if tok.Type == token.TokenIllegal {
			t.Fatalf("illegal token %q", tok.Literal)
		}
		if tok.Type == token.TokenNewline {
			newlines++
		}
	}
	if newlines != 1 {
		t.Errorf("newline tokens = %d, want 1 (wrapped lines join)", newlines)
	}
}

func TestLexerLineWrapWithComment(t *testing.T) {
	// A comment between the newline and the `\` line-wrap is skipped, so the
	// wrapped line still joins.
	input := "from artists\nselect x =\n# a comment\n\\ a == 1"
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	newlines := 0
	for _, tok := range tokens {
		if tok.Type == token.TokenNewline {
			newlines++
		}
	}
	if newlines != 1 {
		t.Errorf("newline tokens = %d, want 1 (comment before a line-wrap is skipped)", newlines)
	}
}

func TestLexerOperators(t *testing.T) {
	tests := []struct {
		input string
		typ   token.Type
	}{
		{"//", token.TokenIntDiv},
		{"**", token.TokenPow},
		{"??", token.TokenCoalesce},
		{"~=", token.TokenRegex},
		{"%", token.TokenPercent},
	}
	for _, tt := range tests {
		toks, err := TokenizeAll(tt.input)
		if err != nil {
			t.Fatalf("tokenize %q: %v", tt.input, err)
		}
		if len(toks) != 1 || toks[0].Type != tt.typ {
			t.Errorf("%q lexed as %v, want %v", tt.input, toks, tt.typ)
		}
	}
}

func TestLexerPipelineMultiline(t *testing.T) {
	input := "from users\nfilter status == \"active\"\nselect { id, name }\ntake 10"
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// In multiline pipeline outside brackets, newlines separate transforms
	expectedTypes := []token.Type{
		token.TokenIdentifier,
		token.TokenIdentifier,
		token.TokenNewline,
		token.TokenIdentifier,
		token.TokenIdentifier,
		token.TokenEq,
		token.TokenString,
		token.TokenNewline,
		token.TokenIdentifier,
		token.TokenLBrace,
		token.TokenIdentifier,
		token.TokenComma,
		token.TokenIdentifier,
		token.TokenRBrace,
		token.TokenNewline,
		token.TokenIdentifier,
		token.TokenNumber,
	}

	if len(tokens) != len(expectedTypes) {
		t.Fatalf("token count mismatch: got %d, want %d", len(tokens), len(expectedTypes))
	}

	for i, typ := range expectedTypes {
		if tokens[i].Type != typ {
			t.Errorf("[%d] got %v, want %v (%q)", i, tokens[i].Type, typ, tokens[i].Literal)
		}
	}
}

func TestLexerDDLExtensions(t *testing.T) {
	input := `
create enum UserRole [
  "admin",
  "member",
  "guest"
]

create type Address [
  street: string,
  city: string,
  zip: int32
]

create table Users [
  id: uuid primary_key,
  role: UserRole,
  location: Address
]

create index idx_users_role on users [ role ]
drop table users
drop index idx_users_role
`
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify key tokens exist in stream
	foundEnum := false
	foundType := false
	foundTable := false
	foundIndex := false
	foundDrop := false

	for _, tok := range tokens {
		switch tok.Literal {
		case "enum":
			foundEnum = true
		case "type":
			foundType = true
		case "table":
			foundTable = true
		case "index":
			foundIndex = true
		case "drop":
			foundDrop = true
		}
	}

	if !foundEnum || !foundType || !foundTable || !foundIndex || !foundDrop {
		t.Errorf("missing DDL keywords: enum=%v, type=%v, table=%v, index=%v, drop=%v",
			foundEnum, foundType, foundTable, foundIndex, foundDrop)
	}
}

func TestLexerDMLExtensions(t *testing.T) {
	input := `
insert users [ { id: $1, name: "Alice" } ]
from users | filter id == $1 | update { status: "inactive" }
from users | filter id == $1 | delete
`
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	hasParam := false
	hasUpdate := false
	hasDelete := false
	hasInsert := false

	for _, tok := range tokens {
		if tok.Type == token.TokenParam && tok.Literal == "1" {
			hasParam = true
		}
		if tok.Type == token.TokenKeyword && tok.Literal == "update" {
			hasUpdate = true
		}
		if tok.Type == token.TokenKeyword && tok.Literal == "delete" {
			hasDelete = true
		}
		if tok.Type == token.TokenKeyword && tok.Literal == "insert" {
			hasInsert = true
		}
	}

	if !hasParam || !hasUpdate || !hasDelete || !hasInsert {
		t.Errorf("missing DML elements: param=%v, update=%v, delete=%v, insert=%v",
			hasParam, hasUpdate, hasDelete, hasInsert)
	}
}

func TestLexerOperatorsAndLiterals(t *testing.T) {
	input := `== != <= >= < > = + - * / % && || ! @2026-09-15 @2026-09-15T12:00:00Z 123 45.67 ` + "`blobdata`" + ` # comment`
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedTypes := []token.Type{
		token.TokenEq,
		token.TokenNeq,
		token.TokenLte,
		token.TokenGte,
		token.TokenLt,
		token.TokenGt,
		token.TokenAssign,
		token.TokenPlus,
		token.TokenMinus,
		token.TokenStar,
		token.TokenSlash,
		token.TokenPercent,
		token.TokenAnd,
		token.TokenOr,
		token.TokenNot,
		token.TokenDate,
		token.TokenDate,
		token.TokenNumber,
		token.TokenNumber,
		token.TokenQuotedIdent,
	}

	if len(tokens) != len(expectedTypes) {
		t.Fatalf("count mismatch: got %d, want %d", len(tokens), len(expectedTypes))
	}

	for i, typ := range expectedTypes {
		if tokens[i].Type != typ {
			t.Errorf("[%d] got %v, want %v (%q)", i, tokens[i].Type, typ, tokens[i].Literal)
		}
	}
}

func TestLexerErrors(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr error
	}{
		{"unterminated double string", `"hello world`, ErrUnterminatedString},
		{"rejected single string", `'hello world`, ErrSingleQuotedString},
		{"unterminated quoted identifier", "`name", ErrUnterminatedQuotedIdent},
		{"invalid date", "@", ErrInvalidDate},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := TokenizeAll(tt.input)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("got error %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestLexerPositions(t *testing.T) {
	input := "from users\nfilter id == 1"
	l := NewLexer(input)

	tok1, _ := l.NextToken()
	if tok1.Literal != "from" || tok1.Pos.Line != 1 || tok1.Pos.Column != 1 {
		t.Errorf("tok1 pos mismatch: %v", tok1)
	}

	tok2, _ := l.NextToken()
	if tok2.Literal != "users" || tok2.Pos.Line != 1 || tok2.Pos.Column != 6 {
		t.Errorf("tok2 pos mismatch: %v", tok2)
	}

	tok3, _ := l.NextToken()
	if tok3.Type != token.TokenNewline {
		t.Errorf("tok3 newline mismatch: %v", tok3)
	}

	tok4, _ := l.NextToken()
	if tok4.Literal != "filter" || tok4.Pos.Line != 2 || tok4.Pos.Column != 1 {
		t.Errorf("tok4 pos mismatch: %v", tok4)
	}
}

func TestAllTokenTypesString(t *testing.T) {
	for i := uint8(0); i <= uint8(token.TokenNot)+2; i++ {
		str := token.Type(i).String()
		if str == "" {
			t.Errorf("token type %d has empty string", i)
		}
	}
}

func TestLexerStringEscapes(t *testing.T) {
	input := "\"hello\\nworld\\t\\r\\\\'\\\"\""
	tokens, err := TokenizeAll(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tokens) != 1 || tokens[0].Type != token.TokenString {
		t.Fatalf("unexpected tokens: %v", tokens)
	}
	expected := "hello\nworld\t\r\\'\""
	if tokens[0].Literal != expected {
		t.Errorf("literal mismatch: got %q, want %q", tokens[0].Literal, expected)
	}
}

func TestLexerQuotedIdentifier(t *testing.T) {
	toks, err := TokenizeAll("`first name`")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(toks) != 1 || toks[0].Type != token.TokenQuotedIdent || toks[0].Literal != "first name" {
		t.Fatalf("got %v, want one quoted identifier %q", toks, "first name")
	}

	// A quoted keyword is an identifier, not a keyword, and case is preserved.
	toks, err = TokenizeAll("`Case`")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(toks) != 1 || toks[0].Type != token.TokenQuotedIdent || toks[0].Literal != "Case" {
		t.Fatalf("got %v, want one quoted identifier %q", toks, "Case")
	}
}

func TestLexerStringForms(t *testing.T) {
	tests := []struct {
		name  string
		input string
		typ   token.Type
		want  string
	}{
		{"double", `"hello"`, token.TokenString, "hello"},
		{"empty", `""`, token.TokenString, ""},
		{"escaped single inside double", `"it\'s"`, token.TokenString, "it's"},
		{"triple double", `"""hello world"""`, token.TokenString, "hello world"},
		{"triple with quotes", `"""I said "hi"!"""`, token.TokenString, `I said "hi"!`},
		{"quintuple", `"""""x"""""`, token.TokenString, "x"},
		{"multiline", "\"\"\"a\nb\"\"\"", token.TokenString, "a\nb"},
		{"hex escape", `"\x48\x65\x6C\x6C\x6F"`, token.TokenString, "Hello"},
		{"hex escape nul", `"\x00"`, token.TokenString, "\x00"},
		{
			"unicode escape",
			`"\u{0048}\u{0065}\u{006C}\u{006C}\u{006F}"`,
			token.TokenString,
			"Hello",
		},
		{"unicode astral", `"\u{01F422}"`, token.TokenString, "\U0001F422"},
		{"backspace formfeed", `"\b\f"`, token.TokenString, "\b\f"},
		{"raw", `r"\\\t"`, token.TokenString, `\\\t`},
		{"raw quote", `r"it's"`, token.TokenString, "it's"},
		{"fstring", `f"{a} {b}"`, token.TokenFString, "{a} {b}"},
		{
			"fstring_unescaped_nested_double",
			`f"{coalesce name "anon"}"`,
			token.TokenFString,
			`{coalesce name "anon"}`,
		},
		{
			"fstring_unescaped_nested_raw",
			`f"{coalesce name r"a}b"}"`,
			token.TokenFString,
			`{coalesce name r"a}b"}`,
		},
		{
			"fstring_unescaped_nested_triple",
			`f"{coalesce name """a}b"""}"`,
			token.TokenFString,
			`{coalesce name """a}b"""}`,
		},
		{"fstring_tuple_and_braces", `f"{{lit}} { { a = 1 } }}}"`, token.TokenFString, `{{lit}} { { a = 1 } }}}`},
		{"blob", `x"deadbeef"`, token.TokenBlob, "deadbeef"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toks, err := TokenizeAll(tt.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(toks) != 1 || toks[0].Type != tt.typ {
				t.Fatalf("got %v, want one %v", toks, tt.typ)
			}
			if toks[0].Literal != tt.want {
				t.Errorf("literal: got %q, want %q", toks[0].Literal, tt.want)
			}
		})
	}
}

func TestLexerStringErrors(t *testing.T) {
	for _, input := range []string{
		`"abc`, `"""abc`, `"\xZZ"`, `"\u{110000}"`,
		`"\x1"`,      // short hex escape
		`"\x80"`,     // \xhh is a byte escape limited to ASCII (Rust semantics)
		`"\xFF"`,     // non-ASCII byte escape
		`"\u{D800}"`, // surrogate code point is not valid UTF-8
		`"\u"`,       // \u not followed by '{'
		`"\u{12"`,    // unterminated \u{...}
		`"abc\`,      // backslash at end of input
		`r"abc`,      // unterminated raw string
		"r\"a\nb\"",  // raw strings are single-line (PRQL)
		"r'a\rb'",    // ...and reject carriage returns too
		`f"abc`,      // unterminated f-string
	} {
		if _, err := TokenizeAll(input); err == nil {
			t.Errorf("expected error for %q", input)
		}
	}
}

func TestLexerExponentEdgeCases(t *testing.T) {
	// An 'e' not followed by a digit (or a sign and a digit) is not part of the
	// number, so it lexes as a separate identifier.
	tests := []struct {
		input string
		want  int
	}{
		{"1e", 2},
		{"1e+", 3},
		{"1e-", 3},
	}
	for _, tt := range tests {
		toks, err := TokenizeAll(tt.input)
		if err != nil {
			t.Fatalf("tokenize %q: %v", tt.input, err)
		}
		if len(toks) != tt.want || toks[0].Type != token.TokenNumber || toks[0].Literal != "1" {
			t.Errorf("%q lexed as %v, want number 1 then %d more tokens", tt.input, toks, tt.want-1)
		}
	}
}

func TestLexerEdgeCases(t *testing.T) {
	// Single '&' is illegal
	toks, err := TokenizeAll("&")
	if err != nil || len(toks) != 1 || toks[0].Type != token.TokenIllegal {
		t.Errorf("expected token.TokenIllegal for '&', got %v, err: %v", toks, err)
	}

	// Bare '$' without a parameter name is illegal.
	toks, err = TokenizeAll("$")
	if err != nil || len(toks) != 1 || toks[0].Type != token.TokenIllegal {
		t.Errorf("expected token.TokenIllegal for '$', got %v, err: %v", toks, err)
	}

	// A lone '~' is the text-match operator; '~=' is the regex operator.
	toks, err = TokenizeAll("~")
	if err != nil || len(toks) != 1 || toks[0].Type != token.TokenTilde {
		t.Errorf("expected token.TokenTilde for '~', got %v, err: %v", toks, err)
	}

	// A lone '?' is illegal (only '??' is an operator).
	toks, err = TokenizeAll("?")
	if err != nil || len(toks) != 1 || toks[0].Type != token.TokenIllegal {
		t.Errorf("expected token.TokenIllegal for '?', got %v, err: %v", toks, err)
	}

	// Closing brackets without opening
	toks, err = TokenizeAll("] } )")
	if err != nil || len(toks) != 3 {
		t.Errorf("unexpected tokens for closing brackets: %v, err: %v", toks, err)
	}

	// Escaped braces (\x7b / \u{7b} / \x7d / \u{7d}) at depth == 0 double as literal braces.
	for _, expr := range []string{`f"\x7b"`, `f"\u{7b}"`, `f"\x7d"`, `f"\u{7d}"`, `f"\x7bcol\x7d"`} {
		toks, err := TokenizeAll(expr)
		if err != nil {
			t.Fatalf("TokenizeAll(%s): %v", expr, err)
		}
		if len(toks) != 1 || toks[0].Type != token.TokenFString {
			t.Fatalf("TokenizeAll(%s) = %v, want single TokenFString", expr, toks)
		}
		if !strings.Contains(toks[0].Literal, "{{") && !strings.Contains(toks[0].Literal, "}}") {
			t.Errorf("TokenizeAll(%s).Literal = %q, want doubled literal brace", expr, toks[0].Literal)
		}
	}

	// Empty / unterminated backtick identifiers inside f-string interpolations match top-level errors.
	if _, err := TokenizeAll("f\"{``}\""); !errors.Is(err, ErrEmptyIdent) {
		t.Fatalf("f\"{``}\" err = %v, want ErrEmptyIdent", err)
	}
	if _, err := TokenizeAll("f\"{`abc}\""); !errors.Is(err, ErrUnterminatedQuotedIdent) {
		t.Fatalf("f\"{`abc}\" err = %v, want ErrUnterminatedQuotedIdent", err)
	}
	for _, okExpr := range []string{
		"f\"``\"",
		"f\"{coalesce a \\\"``\\\"}\"",
		"f\"v={`a\\\"b` + 1}\"",
	} {
		if _, err := TokenizeAll(okExpr); err != nil {
			t.Fatalf("TokenizeAll(%s) unexpected err: %v", okExpr, err)
		}
	}
}
