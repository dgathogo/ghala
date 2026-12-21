package fts_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"ghala.dev/internal/fts"
)

func FuzzExtractMandatoryTrigrams(f *testing.F) {
	f.Add("hello.*world", "hello brave world", true)
	f.Add("(?:foo|bar)+baz", "zzfoobarbaz", true)
	f.Add("Café", "my Café shop", false)
	f.Add("(?:a|b){2,4}xyz", "abxyz", true)
	f.Fuzz(func(t *testing.T, pat, doc string, isRegex bool) {
		if len(pat) > 256 || len(doc) > 512 {
			return
		}
		tris, acc, err := fts.ExtractMandatoryTrigrams(pat, isRegex)
		if err != nil {
			if !errors.Is(err, fts.ErrInvalidUTF8) && !errors.Is(err, fts.ErrInvalidRegex) {
				t.Fatalf("unexpected error for %q: %v", pat, err)
			}
			return
		}
		if !acc || len(tris) == 0 || !utf8.ValidString(doc) {
			return
		}
		if isRegex {
			re, err := regexp.Compile(pat)
			if err != nil || !re.MatchString(doc) {
				return
			}
		} else {
			if !strings.Contains(doc, pat) {
				return
			}
		}
		ft, err := fts.TokenizeTrigrams(doc)
		if err != nil {
			t.Fatalf("TokenizeTrigrams(%q): %v", doc, err)
		}
		for _, tri := range tris {
			if ft.Freqs[tri] == 0 {
				t.Fatalf("FALSE NEGATIVE: pat=%q isRegex=%v doc=%q missing trigram %q", pat, isRegex, doc, tri)
			}
		}
	})
}

func FuzzParseQuery(f *testing.F) {
	f.Add(`title:ghala AND -legacy`, true, false)
	f.Add(`alpha AND NOT (-beta)`, false, false)
	f.Add(`alpha AND -(gamma OR -beta)`, false, false)
	f.Add(`-title: foo 12:30`, false, true)
	f.Fuzz(func(t *testing.T, input string, strict, trigram bool) {
		if len(input) > 1024 {
			return
		}
		mode := fts.ModeForgiving
		if strict {
			mode = fts.ModeStrict
		}
		tk := fts.TokenizerWords
		if trigram {
			tk = fts.TokenizerTrigram
		}
		parsed, err := fts.ParseQuery(input, fts.ParseOptions{
			Mode:           mode,
			Tokenizer:      tk,
			AllowedColumns: []string{"title", "body"},
		})
		if err != nil {
			if !errors.Is(err, fts.ErrInvalidQuery) &&
				!errors.Is(err, fts.ErrInvalidUTF8) &&
				!errors.Is(err, fts.ErrInvalidMode) &&
				!errors.Is(err, fts.ErrInvalidTokenizer) {
				t.Fatalf("unexpected error for %q: %v", input, err)
			}
			return
		}
		assertCompilableAST(t, parsed.Root)
	})
}

func FuzzTokenize(f *testing.F) {
	f.Add("Hello World", false)
	f.Add("Café 日本語", true)
	f.Add("bad\xffutf8", false)
	f.Fuzz(func(t *testing.T, text string, trigram bool) {
		if len(text) > 1024 {
			return
		}
		kind := fts.TokenizerWords
		if trigram {
			kind = fts.TokenizerTrigram
		}
		ft, err := fts.Tokenize(kind, text)
		if !utf8.ValidString(text) {
			if !errors.Is(err, fts.ErrInvalidUTF8) {
				t.Fatalf("invalid UTF-8 returned %v, want ErrInvalidUTF8", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("valid UTF-8 returned unexpected error: %v", err)
		}
		if int(ft.Length) != len(ft.Tokens) {
			t.Fatalf("Length=%d != len(Tokens)=%d", ft.Length, len(ft.Tokens))
		}
		if len(ft.Freqs) != len(ft.Terms) {
			t.Fatalf("len(Freqs)=%d != len(Terms)=%d", len(ft.Freqs), len(ft.Terms))
		}
		var sum uint32
		for i, tf := range ft.Terms {
			if i > 0 && ft.Terms[i-1].Term >= tf.Term {
				t.Fatalf("Terms not strictly sorted: %q >= %q", ft.Terms[i-1].Term, tf.Term)
			}
			if ft.Freqs[tf.Term] != tf.Freq {
				t.Fatalf("Freqs[%q]=%d != Terms.Freq=%d", tf.Term, ft.Freqs[tf.Term], tf.Freq)
			}
			sum += tf.Freq
		}
		if sum != ft.Length {
			t.Fatalf("sum(Freqs)=%d != Length=%d", sum, ft.Length)
		}
	})
}
