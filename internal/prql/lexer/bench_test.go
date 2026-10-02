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
