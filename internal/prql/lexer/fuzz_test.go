package lexer

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"ghala.dev/internal/prql/token"
)

// Fuzz targets for the PRQL lexer. Every target asserts one contract: the
// tokenize entry points return a result or an error — they never panic and
// never hang, regardless of input bytes.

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
				errors.Is(err, ErrUnterminatedQuotedIdent) ||
				errors.Is(err, ErrInvalidDate) ||
				errors.Is(err, ErrInvalidEscape) ||
				errors.Is(err, ErrInputTooLarge) ||
				errors.Is(err, ErrIdentTooLong) ||
				errors.Is(err, ErrEmptyIdent) ||
				errors.Is(err, ErrInvalidBlob) ||
				errors.Is(err, ErrUnsupportedSyntax)
			if !validErr {
				tb.Fatalf("unexpected error type %T: %v", err, err)
			}
			return
		}
		if tok.Type == token.TokenEOF {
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
		"`quoted ident`",
		"`unterminated-ident",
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
	for _, b := range []byte{'|', ';', '[', ']', '{', '}', '(', ')', ':', ',', '.', '=', '!', '<', '>', '&', '+', '-', '*', '/', '%', '$', '@', '`', '\'', '"', '#', '\\', 0x00, 0xFF} {
		f.Add([]byte{b})
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		drainLexer(t, string(data))
	})
}

// FuzzTokenizeAll asserts TokenizeAll never panics or hangs on arbitrary bytes
// and that it agrees with a manual NextToken drain — the same tokens, in the
// same order, with the same SpaceBefore flags. TokenizeAll is the entry point
// the parser uses, so this pins the contract the parser relies on (and guards
// against a future change that filters or reorders tokens in one path only).
func FuzzTokenizeAll(f *testing.F) {
	seeds := []string{
		"",
		" ",
		"from users | filter id == 1",
		"a..b",
		"a .. b",
		"..10",
		"5..",
		"..",
		"# comment\nfrom t",
		"\\\nfrom t",
		"`quoted ident` == 'x'",
		`"unterminated`,
		"@",
		"$1 $abc",
		"[1, 2, {a: [3, {b: 4}]}]",
		"ident_Ünïcødé != 1 && flag == true",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	for _, b := range []byte{'|', ';', '[', ']', '{', '}', '(', ')', ':', ',', '.', '=', '!', '<', '>', '&', '+', '-', '*', '/', '%', '$', '@', '`', '\'', '"', '#', '\\', 0x00, 0xFF} {
		f.Add([]byte{b})
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)
		got, err := TokenizeAll(input)
		want, drainErr := drainTokens(input)
		if (err == nil) != (drainErr == nil) {
			t.Fatalf("TokenizeAll err=%v but drain err=%v for %q", err, drainErr, input)
		}
		if err != nil {
			return
		}
		if len(got) != len(want) {
			t.Fatalf(
				"TokenizeAll produced %d tokens, drain produced %d for %q",
				len(got),
				len(want),
				input,
			)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf(
					"token %d differs for %q: TokenizeAll=%+v drain=%+v",
					i,
					input,
					got[i],
					want[i],
				)
			}
		}
	})
}

// drainTokens collects tokens via NextToken until EOF, mirroring TokenizeAll's
// loop but without its preallocation, so the two paths can be compared.
func drainTokens(input string) ([]token.Token, error) {
	l := NewLexer(input)
	var tokens []token.Token
	for range maxTokenDrain {
		tok, err := l.NextToken()
		if err != nil {
			return nil, err
		}
		if tok.Type == token.TokenEOF {
			return tokens, nil
		}
		tokens = append(tokens, tok)
	}
	return nil, errors.New("lexer failed to reach EOF")
}

// FuzzTokenizeAssertUTF8 checks that every literal the lexer emits for valid
// UTF-8 input remains valid UTF-8 (raw slice or unescaped rewrite must not
// corrupt multi-byte runes).
func FuzzTokenizeAssertUTF8(f *testing.F) {
	seeds := []string{
		"from üsers | filter náme == 'Ünïcødé ✓'",
		`"日本語テキスト"`,
		"'emoji 🎉🚀 literal'",
		"`quoted ñ`",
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
				t.Fatalf(
					"token %v emitted invalid UTF-8 literal %q for input %q",
					tok.Type,
					tok.Literal,
					input,
				)
			}
		}
	})
}
