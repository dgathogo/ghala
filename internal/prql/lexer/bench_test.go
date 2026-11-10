package lexer

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/token"
)

func BenchmarkLexerPipeline(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	b.ReportAllocs()

	for b.Loop() {
		l := NewLexer(input)
		for {
			tok, err := l.NextToken()
			if err != nil || tok.Type == token.TokenEOF {
				break
			}
		}
	}
}

func BenchmarkLexerRangesAndPipes(b *testing.B) {
	input := `from users | filter (age | in 25..40) | filter (name | in ["IT", "HR"]) | take 101..110`
	b.ReportAllocs()

	for b.Loop() {
		l := NewLexer(input)
		for {
			tok, err := l.NextToken()
			if err != nil || tok.Type == token.TokenEOF {
				break
			}
		}
	}
}

func BenchmarkLexerDDL(b *testing.B) {
	input := `
create table Users {
  id = uuid primary_key,
  name = text not_null,
  role = UserRole,
  location = Address
}
`
	b.ReportAllocs()

	for b.Loop() {
		l := NewLexer(input)
		for {
			tok, err := l.NextToken()
			if err != nil || tok.Type == token.TokenEOF {
				break
			}
		}
	}
}

// BenchmarkTokenizeAll covers the entry point the parser uses, which the
// NextToken-drain benchmarks above do not: it allocates the token slice.
func BenchmarkTokenizeAll(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	b.ReportAllocs()

	for b.Loop() {
		if _, err := TokenizeAll(input); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTokenizeInto covers the pooled-buffer path the parser uses, where
// the token slice is reused across calls.
func BenchmarkTokenizeInto(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	var buf []token.Token
	b.ReportAllocs()

	for b.Loop() {
		var err error
		buf, err = TokenizeInto(buf, input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
