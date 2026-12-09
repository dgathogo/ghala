package lexer

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/prql/token"
)

func TestV1HexBlobLiterals(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty double", `x""`, ""},
		{"empty single", `x''`, ""},
		{"lowercase double", `x"deadbeef"`, "deadbeef"},
		{"mixed case single", `x'01aBcD'`, "01aBcD"},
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

	for _, bad := range []string{`x"abc"`, `x'a'`, `x"zz"`, `x"dead beef"`, `x"dead\nbeef"`, `x"abc`} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			if _, err := TokenizeAll(bad); err == nil {
				t.Errorf("TokenizeAll(%s) succeeded, want error", bad)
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

func TestV1Round1_TokenizeCapWithLargeLimit(t *testing.T) {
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
