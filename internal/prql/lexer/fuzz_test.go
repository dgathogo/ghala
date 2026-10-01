package lexer

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dgathogo/zenithdb/internal/prql/token"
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
				errors.Is(err, ErrInvalidEscape)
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
	for _, b := range []byte{'|', '[', ']', '{', '}', '(', ')', ':', ',', '.', '=', '!', '<', '>', '&', '+', '-', '*', '/', '%', '$', '@', '`', '\'', '"', '#', '\\', 0x00, 0xFF} {
		f.Add([]byte{b})
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		drainLexer(t, string(data))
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
				t.Fatalf("token %v emitted invalid UTF-8 literal %q for input %q", tok.Type, tok.Literal, input)
			}
		}
	})
}
