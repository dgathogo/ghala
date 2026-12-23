package syntax

import (
	"errors"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/prql/token"
)

func TestV1HexBlobLiterals(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty double", `x""`, ""},
		{"lowercase double", `x"deadbeef"`, "deadbeef"},
		{"mixed case double", `x"01aBcD"`, "01aBcD"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toks, err := TokenizeAll(tt.input)
			if err != nil {
				t.Fatalf("TokenizeAll(%s) err = %v", tt.input, err)
			}
			if len(toks) != 1 || toks[0].Type != token.TokenBlob || toks[0].Literal != tt.want {
				t.Fatalf("got %+v, want TokenBlob(%q)", toks, tt.want)
			}
		})
	}

	// Space between x and quote is an identifier followed by a string, not a blob.
	toks, err := TokenizeAll(`x "deadbeef"`)
	if err != nil {
		t.Fatalf("TokenizeAll(`x \"deadbeef\"`) err = %v", err)
	}
	if len(toks) != 2 || toks[0].Type != token.TokenIdentifier || toks[1].Type != token.TokenString {
		t.Fatalf("expected identifier + string, got %+v", toks)
	}

	for _, tc := range []struct {
		input   string
		wantErr error
	}{
		{`x"abc"`, ErrInvalidBlob},
		{`x"a"`, ErrInvalidBlob},
		{`x"zz"`, ErrInvalidBlob},
		{`x"dead beef"`, ErrInvalidBlob},
		{`x"dead\nbeef"`, ErrInvalidBlob},
		{`x"abc`, ErrUnterminatedString},
	} {
		t.Run("invalid_"+tc.input, func(t *testing.T) {
			if _, err := TokenizeAll(tc.input); !errors.Is(err, tc.wantErr) {
				t.Errorf("TokenizeAll(%s) err = %v, want %v", tc.input, err, tc.wantErr)
			}
		})
	}
}

func TestV1SemicolonAndParenNewlines(t *testing.T) {
	toks, err := TokenizeAll("a; b")
	if err != nil {
		t.Fatalf("TokenizeAll err = %v", err)
	}
	if len(toks) != 3 || toks[1].Type != token.TokenSemicolon || toks[1].Literal != ";" {
		t.Fatalf("got %+v, want IDENT SEMICOLON IDENT", toks)
	}

	// Newlines inside (...) must be emitted so multi-line pipelines in (...) work,
	// while newlines inside {} and [] remain suppressed.
	toks, err = TokenizeAll("(\nfrom users\nfilter a == 1\n)")
	if err != nil {
		t.Fatalf("TokenizeAll err = %v", err)
	}
	newlines := 0
	for _, tok := range toks {
		if tok.Type == token.TokenNewline {
			newlines++
		}
	}
	if newlines == 0 {
		t.Fatalf("expected newlines inside (...) to be preserved in token stream, got %+v", toks)
	}
}

func TestV1LimitsAndRemovedSyntax(t *testing.T) {
	if MaxQueryBytes != 1<<20 {
		t.Fatalf("MaxQueryBytes = %d, want %d", MaxQueryBytes, 1<<20)
	}
	if MaxIdentBytes != 128 {
		t.Fatalf("MaxIdentBytes = %d, want 128", MaxIdentBytes)
	}

	// Default 1 MiB limit enforced; custom limit overrides it.
	oversized := strings.Repeat("a", MaxQueryBytes+1)
	if _, err := TokenizeAll(oversized); !errors.Is(err, ErrInputTooLarge) {
		t.Errorf("TokenizeAll(>1 MiB) err = %v, want ErrInputTooLarge", err)
	}
	bigValid := `x"` + strings.Repeat("aa", 600*1024) + `"`
	if _, err := TokenizeAllWithLimit(bigValid, 2*1024*1024); err != nil {
		t.Errorf("TokenizeAllWithLimit(>1 MiB within custom limit) err = %v", err)
	}
	l := NewLexerWithLimit(bigValid, 2*1024*1024)
	if tok, err := l.NextToken(); err != nil || tok.Type != token.TokenBlob {
		t.Errorf("NewLexerWithLimit got tok=%+v err=%v, want TokenBlob", tok, err)
	}

	// Identifier length bounds: 1..128 bytes.
	if _, err := TokenizeAll(strings.Repeat("a", 128)); err != nil {
		t.Errorf("128-byte ident err = %v", err)
	}
	if _, err := TokenizeAll(strings.Repeat("a", 129)); !errors.Is(err, ErrIdentTooLong) {
		t.Errorf("129-byte ident err = %v, want ErrIdentTooLong", err)
	}
	if _, err := TokenizeAll("`" + strings.Repeat("a", 128) + "`"); err != nil {
		t.Errorf("128-byte quoted ident err = %v", err)
	}
	if _, err := TokenizeAll("`" + strings.Repeat("a", 129) + "`"); !errors.Is(err, ErrIdentTooLong) {
		t.Errorf("129-byte quoted ident err = %v, want ErrIdentTooLong", err)
	}
	if _, err := TokenizeAll("``"); !errors.Is(err, ErrEmptyIdent) {
		t.Errorf("empty quoted ident err = %v, want ErrEmptyIdent", err)
	}

	// Removed s"..." literal prefix.
	for _, s := range []string{`s"version()"`, `s'select 1'`} {
		if _, err := TokenizeAll(s); err == nil {
			t.Errorf("TokenizeAll(%s) succeeded, want error for removed s-string", s)
		}
	}
}

func TestV1TokenizeCapWithLargeLimit(t *testing.T) {
	// A 2 MiB hex blob literal contains only 1 token; capacity hint must be
	// capped at MaxQueryBytes/4+14 rather than scaling linearly with len(input).
	big := `x"` + strings.Repeat("aa", 1024*1024) + `"`
	toks, err := TokenizeAllWithLimit(big, 4<<20)
	if err != nil {
		t.Fatalf("TokenizeAllWithLimit err = %v", err)
	}
	maxHint := MaxQueryBytes/4 + 14
	if cap(toks) > maxHint {
		t.Fatalf("cap(toks) = %d, want <= %d (preallocation should be capped)", cap(toks), maxHint)
	}
}

func TestLexerNULLinearScansAndFStringEscapes(t *testing.T) {
	t.Run("raw_nul_does_not_truncate_stream", func(t *testing.T) {
		// Inside '#' comment, raw NUL must not terminate the stream early.
		toks, err := TokenizeAll("from users # x\x00\nfilter id == 1")
		if err != nil {
			t.Fatalf("TokenizeAll comment NUL err = %v", err)
		}
		foundFilter := false
		for _, tok := range toks {
			if tok.Literal == "filter" {
				foundFilter = true
			}
		}
		if !foundFilter {
			t.Fatalf("raw NUL in comment truncated tokens: %+v", toks)
		}

		// At top level, raw NUL must emit TokenIllegal (not TokenEOF).
		lex := NewLexer("\x00x")
		tok, err := lex.NextToken()
		if err != nil {
			t.Fatalf("top-level NUL NextToken err = %v", err)
		}
		if tok.Type != token.TokenIllegal {
			t.Fatalf("top-level NUL tok.Type = %v, want TokenIllegal", tok.Type)
		}

		// Inside regular string and f-string, raw NUL must not return ErrUnterminatedString.
		for _, s := range []string{"\"a\x00b\"", "f\"a\x00b\""} {
			got, err := TokenizeAll(s)
			if err != nil {
				t.Fatalf("TokenizeAll(%q) err = %v, want nil", s, err)
			}
			if len(got) == 0 || got[0].Literal != "a\x00b" {
				t.Fatalf("TokenizeAll(%q) = %+v, want literal a\\x00b", s, got)
			}
		}
	})

	t.Run("line_continues_linear_time", func(t *testing.T) {
		input := strings.Repeat("\n#", 50_000)
		start := time.Now()
		if _, err := TokenizeAll(input); err != nil {
			t.Fatalf("TokenizeAll alternating newline/# err = %v", err)
		}
		// Generous budget for -race -coverpkg=./... -covermode=atomic on shared CI runners.
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("lineContinues took %v on 100 KB input (quadratic scan)", elapsed)
		}
	})

	t.Run("multi_quote_run_linear_time", func(t *testing.T) {
		const n = 50_000
		payload := strings.Repeat(`"`, n+1) + "x" + strings.Repeat(`"`, n)
		for _, tc := range []struct {
			name  string
			input string
		}{
			{"string", payload},
			{"fstring", "f" + payload},
		} {
			start := time.Now()
			_, _ = TokenizeAll(tc.input)
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("%s multi-quote scan took %v (quadratic scan)", tc.name, elapsed)
			}
		}

		start := time.Now()
		_, _ = SkipQuotedString(payload, 0, '"', false)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("SkipQuotedString multi-quote scan took %v (quadratic scan)", elapsed)
		}
	})

	t.Run("fstring_outer_escapes_and_triple_quote_nested", func(t *testing.T) {
		// Unbalanced escaped '{' inside interpolation must fail closed.
		if _, err := ParsePipeline(`from t | derive { s = f"{\x7b a = 1 }" }`); err == nil {
			t.Fatalf("expected parse error for unclosed escaped brace inside f-string interpolation")
		}
		// Balanced escaped '{' inside interpolation must parse as an Expr (not literal "{ a = 1 }").
		toksEq, err := TokenizeAll(`f"{\x7b a = 1 }}"`)
		if err != nil {
			t.Fatalf("TokenizeAll balanced escaped brace: %v", err)
		}
		exprEq, err := NewParser(toksEq).ParseExpression(token.PrecLowest)
		if err != nil {
			t.Fatalf("ParseExpression balanced escaped brace: %v", err)
		}
		fsEq, ok := exprEq.(*FStringExpr)
		if !ok || len(fsEq.Parts) != 1 || fsEq.Parts[0].Expr == nil {
			t.Fatalf("balanced escaped brace parsed as %+v, want single Expr part", exprEq)
		}
		// Escaped '#' comment inside interpolation must not close early at quoted '}'.
		if _, err := TokenizeAll("f\"{\\x23 \\\"}\n1}\""); err != nil {
			t.Fatalf("TokenizeAll escaped # comment in f-string = %v, want nil", err)
		}
		// Triple-quoted f-string with nested double-quoted string containing an escaped '"'.
		toks, err := TokenizeAll(`f"""{"a\"b"}"""`)
		if err != nil {
			t.Fatalf("TokenizeAll triple-quoted f-string with nested double quote = %v, want nil", err)
		}
		if len(toks) == 0 || toks[0].Type != token.TokenFString {
			t.Fatalf("unexpected tokens: %+v", toks)
		}
		// Reject all single-quoted string/blob forms with ErrUnsupportedSyntax and a clear message.
		for _, bad := range []string{
			`'abc'`,
			`'''abc'''`,
			`r'abc'`,
			`f'abc'`,
			`x'00'`,
			`f"{ 'a' }"`,
			`f"{ r'a' }"`,
			`f"{ f'a' }"`,
			`f"{ x'00' }"`,
			`f"{ \'a\' }"`,
		} {
			if _, err := TokenizeAll(bad); !errors.Is(err, ErrUnsupportedSyntax) ||
				!strings.Contains(err.Error(), "single-quoted strings are not supported; use double quotes") {
				t.Fatalf("TokenizeAll(%s) err = %v, want ErrUnsupportedSyntax with double-quote hint", bad, err)
			}
		}
	})

	t.Run("nested_fstring_backtick_quotes", func(t *testing.T) {
		cases := []struct {
			name  string
			input string
		}{
			{"triple_deep", "f\"\"\"{f\"\"\"{f\"{`a\"b`}\"}\"\"\"}\"\"\""},
			{"double_escaped_both_quotes", "f\"{f\\\"{`a\\\"b'c`}\\\"}\""},
			{"indirect_nested", "f\"\"\"{coalesce f\"{`a\"b`}\" \"x\"}\"\"\""},
			{"outer_escaped_double_quote_brace", "f\"{f\\\"{\\\"a}b\\\"}\\\"}\""},
			{"outer_escaped_escaped_quote_brace", "f\"{f\\\"{coalesce(`a`, \\\\\\\"b}c\\\\\\\")}\\\"}\""},
			{"outer_escaped_brace_backtick", "f\"{f\\\"\\{`a\\\"b`\\}\\\"}\""},
			{"outer_escaped_comment_with_quote", "f\"{f\\\"{ # don't break \\\"here\\\"\n x }\\\"}\""},
			{"outer_escaped_doubled_braces", "f\"{f\\\"\\{\\{it's\\}\\}\\\"}\""},
			{"outer_escaped_mixed_doubled_braces", "f\"{f\\\"{\\{it's\\}}\\\"}\""},
			{"triple_quoted_outer_escaped_inner_brace", "f\"\"\"{f\\\"{\"{\"}\\\"}\"\"\""},
			{"formfeed_before_quote", "f\"\\f\\\"hello\\\"\""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				toks, err := TokenizeAll(tc.input)
				if err != nil {
					t.Fatalf("TokenizeAll(%s): %v", tc.input, err)
				}
				if len(toks) != 1 || toks[0].Type != token.TokenFString {
					t.Fatalf("TokenizeAll(%s) = %+v, want single TokenFString", tc.input, toks)
				}
				if tc.name == "outer_escaped_double_quote_brace" ||
					tc.name == "outer_escaped_escaped_quote_brace" ||
					tc.name == "outer_escaped_brace_backtick" ||
					tc.name == "outer_escaped_comment_with_quote" ||
					tc.name == "outer_escaped_doubled_braces" ||
					tc.name == "outer_escaped_mixed_doubled_braces" ||
					tc.name == "triple_quoted_outer_escaped_inner_brace" ||
					tc.name == "formfeed_before_quote" {
					return
				}
				if _, err := NewParser(toks).ParseExpression(token.PrecLowest); err != nil {
					t.Fatalf("ParseExpression(%s): %v", tc.input, err)
				}
			})
		}
		// Nesting deeper than maxFStringDepth must fail fast rather than recursing unboundedly.
		deep := strings.Repeat(`f"{`, maxFStringDepth+2) + "x" + strings.Repeat(`}"`, maxFStringDepth+2)
		if _, err := TokenizeAll(deep); err == nil {
			t.Fatalf("expected error for nesting depth > %d", maxFStringDepth)
		}
	})
}
