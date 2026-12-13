package fts

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TokenizerKind selects the text tokenization strategy for an FTS index or query.
type TokenizerKind string

const (
	// TokenizerWords splits text into Unicode letter/number tokens folded via unicode.ToLower.
	TokenizerWords TokenizerKind = "words"
	// TokenizerTrigram emits sliding 3-rune windows folded via unicode.ToLower.
	TokenizerTrigram TokenizerKind = "trigram"
)

// Token represents a single normalized token occurrence at a 0-based position within a field.
type Token struct {
	Term     string
	Position uint32
}

// TokenFreq pairs a normalized term with its within-field term frequency.
type TokenFreq struct {
	Term string
	Freq uint32
}

// FieldTokens holds the tokenized output, term frequencies, and total token length of a field.
type FieldTokens struct {
	Tokens []Token
	Freqs  map[string]uint32
	Terms  []TokenFreq
	Length uint32
}

// ParseTokenizerKind validates and normalizes a tokenizer kind string.
func ParseTokenizerKind(s string) (TokenizerKind, error) {
	switch strings.ToLower(s) {
	case string(TokenizerWords):
		return TokenizerWords, nil
	case string(TokenizerTrigram):
		return TokenizerTrigram, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidTokenizer, s)
	}
}

// Tokenize tokenizes text using the requested tokenizer kind.
func Tokenize(kind TokenizerKind, text string) (FieldTokens, error) {
	k, err := ParseTokenizerKind(string(kind))
	if err != nil {
		return FieldTokens{}, err
	}
	if k == TokenizerTrigram {
		return TokenizeTrigrams(text)
	}
	return TokenizeWords(text)
}

// TokenizeWords splits valid UTF-8 text into lowercased Unicode letter/number tokens.
func TokenizeWords(text string) (FieldTokens, error) {
	if !utf8.ValidString(text) {
		return FieldTokens{}, ErrInvalidUTF8
	}

	var tokens []Token
	var buf strings.Builder
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		tokens = append(tokens, Token{
			Term:     buf.String(),
			Position: uint32(len(tokens)),
		})
		buf.Reset()
	}

	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			buf.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()

	return finalizeFieldTokens(tokens), nil
}

// TokenizeTrigrams emits lowercased sliding 3-rune windows from valid UTF-8 text.
func TokenizeTrigrams(text string) (FieldTokens, error) {
	if !utf8.ValidString(text) {
		return FieldTokens{}, ErrInvalidUTF8
	}
	runeCount := utf8.RuneCountInString(text)
	if runeCount < 3 {
		return FieldTokens{}, nil
	}

	runes := make([]rune, 0, runeCount)
	for _, r := range text {
		runes = append(runes, unicode.ToLower(r))
	}

	nWin := len(runes) - 2
	tokens := make([]Token, nWin)
	var triBuf [3 * utf8.UTFMax]byte
	for i := range nWin {
		n := 0
		for j := range 3 {
			n += utf8.EncodeRune(triBuf[n:], runes[i+j])
		}
		tokens[i] = Token{
			Term:     string(triBuf[:n]),
			Position: uint32(i),
		}
	}
	return finalizeFieldTokens(tokens), nil
}

// TokenizeDocument tokenizes each field in a multi-column document using the given tokenizer.
func TokenizeDocument(kind TokenizerKind, fields []string) ([]FieldTokens, error) {
	k, err := ParseTokenizerKind(string(kind))
	if err != nil {
		return nil, err
	}
	out := make([]FieldTokens, len(fields))
	for i, field := range fields {
		ft, err := Tokenize(k, field)
		if err != nil {
			return nil, err
		}
		out[i] = ft
	}
	return out, nil
}

func finalizeFieldTokens(tokens []Token) FieldTokens {
	if len(tokens) == 0 {
		return FieldTokens{}
	}
	freqs := make(map[string]uint32, len(tokens))
	for _, tok := range tokens {
		freqs[tok.Term]++
	}
	terms := make([]TokenFreq, 0, len(freqs))
	for term, freq := range freqs {
		terms = append(terms, TokenFreq{Term: term, Freq: freq})
	}
	slices.SortFunc(terms, func(a, b TokenFreq) int {
		return strings.Compare(a.Term, b.Term)
	})
	return FieldTokens{
		Tokens: tokens,
		Freqs:  freqs,
		Terms:  terms,
		Length: uint32(len(tokens)),
	}
}
