package fts_test

import (
	"errors"
	"sync"
	"testing"

	"ghala.dev/internal/fts"
)

func TestParseTokenizerKind(t *testing.T) {
	tests := []struct {
		in      string
		want    fts.TokenizerKind
		wantErr error
	}{
		{"words", fts.TokenizerWords, nil},
		{"WORDS", fts.TokenizerWords, nil},
		{"trigram", fts.TokenizerTrigram, nil},
		{"TriGram", fts.TokenizerTrigram, nil},
		{"", "", fts.ErrInvalidTokenizer},
		{"ngram", "", fts.ErrInvalidTokenizer},
	}
	for _, tc := range tests {
		got, err := fts.ParseTokenizerKind(tc.in)
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("ParseTokenizerKind(%q) err = %v, want %v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("ParseTokenizerKind(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTokenizeWords(t *testing.T) {
	got, err := fts.TokenizeWords("Hello, Café-42! don't STOP: hello_world v2.")
	if err != nil {
		t.Fatalf("TokenizeWords: %v", err)
	}
	wantTokens := []fts.Token{
		{Term: "hello", Position: 0},
		{Term: "café", Position: 1},
		{Term: "42", Position: 2},
		{Term: "don", Position: 3},
		{Term: "t", Position: 4},
		{Term: "stop", Position: 5},
		{Term: "hello", Position: 6},
		{Term: "world", Position: 7},
		{Term: "v2", Position: 8},
	}
	if len(got.Tokens) != len(wantTokens) {
		t.Fatalf("len(Tokens) = %d, want %d: %+v", len(got.Tokens), len(wantTokens), got.Tokens)
	}
	for i, w := range wantTokens {
		if got.Tokens[i] != w {
			t.Errorf("Tokens[%d] = %+v, want %+v", i, got.Tokens[i], w)
		}
	}
	if got.Length != uint32(len(wantTokens)) {
		t.Errorf("Length = %d, want %d", got.Length, len(wantTokens))
	}
	if got.Freqs["hello"] != 2 || got.Freqs["café"] != 1 || got.Freqs["v2"] != 1 {
		t.Errorf("unexpected Freqs: %+v", got.Freqs)
	}
	// Terms slice must be sorted lexicographically.
	for i := 1; i < len(got.Terms); i++ {
		if got.Terms[i-1].Term >= got.Terms[i].Term {
			t.Errorf("Terms not strictly sorted at %d: %+v", i, got.Terms)
		}
	}

	// Empty / punctuation-only text produces 0 tokens.
	empty, err := fts.TokenizeWords("   --- !!! \t\n")
	if err != nil {
		t.Fatalf("TokenizeWords empty: %v", err)
	}
	if empty.Length != 0 || len(empty.Tokens) != 0 || len(empty.Freqs) != 0 || len(empty.Terms) != 0 {
		t.Errorf("expected empty FieldTokens, got %+v", empty)
	}

	// Invalid UTF-8 rejected.
	if _, err := fts.TokenizeWords("bad\xffutf8"); !errors.Is(err, fts.ErrInvalidUTF8) {
		t.Errorf("invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}
}

func TestTokenizeTrigrams(t *testing.T) {
	// Strings shorter than 3 runes emit zero trigrams.
	for _, s := range []string{"", "a", "ab", "éö"} {
		ft, err := fts.TokenizeTrigrams(s)
		if err != nil {
			t.Fatalf("TokenizeTrigrams(%q): %v", s, err)
		}
		if ft.Length != 0 || len(ft.Tokens) != 0 || len(ft.Freqs) != 0 {
			t.Errorf("TokenizeTrigrams(%q) = %+v, want empty", s, ft)
		}
	}

	// Multi-byte UTF-8 3-rune windows and duplicate counts.
	ft, err := fts.TokenizeTrigrams("Café")
	if err != nil {
		t.Fatalf("TokenizeTrigrams(Café): %v", err)
	}
	want := []string{"caf", "afé"}
	if len(ft.Tokens) != len(want) || ft.Length != 2 {
		t.Fatalf("Tokens = %+v, want %v", ft.Tokens, want)
	}
	for i, w := range want {
		if ft.Tokens[i].Term != w || ft.Tokens[i].Position != uint32(i) {
			t.Errorf("Tokens[%d] = %+v, want (%q, %d)", i, ft.Tokens[i], w, i)
		}
	}

	rep, err := fts.TokenizeTrigrams("ABABA")
	if err != nil {
		t.Fatalf("TokenizeTrigrams(ABABA): %v", err)
	}
	if rep.Length != 3 || rep.Freqs["aba"] != 2 || rep.Freqs["bab"] != 1 {
		t.Errorf("rep = %+v", rep)
	}

	if _, err := fts.TokenizeTrigrams("abc\x80"); !errors.Is(err, fts.ErrInvalidUTF8) {
		t.Errorf("invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}
}

func TestTokenizeDocumentAndConcurrent(t *testing.T) {
	fields := []string{"Fast Search Engine", "Block-Max WAND & BM25F"}
	doc, err := fts.TokenizeDocument(fts.TokenizerWords, fields)
	if err != nil {
		t.Fatalf("TokenizeDocument: %v", err)
	}
	if len(doc) != 2 || doc[0].Length != 3 || doc[1].Length != 4 {
		t.Fatalf("unexpected doc lengths: %+v", doc)
	}
	if _, err := fts.TokenizeDocument(
		fts.TokenizerWords,
		[]string{"ok", "bad\xfe"},
	); !errors.Is(
		err,
		fts.ErrInvalidUTF8,
	) {
		t.Errorf("expected ErrInvalidUTF8, got %v", err)
	}
	if _, err := fts.TokenizeDocument("bogus", fields); !errors.Is(err, fts.ErrInvalidTokenizer) {
		t.Errorf("expected ErrInvalidTokenizer, got %v", err)
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			kind := fts.TokenizerWords
			if id%2 == 1 {
				kind = fts.TokenizerTrigram
			}
			for range 50 {
				res, err := fts.TokenizeDocument(kind, fields)
				if err != nil || len(res) != 2 {
					t.Errorf("concurrent TokenizeDocument failed: %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}
