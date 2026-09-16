package prql

import "testing"

func BenchmarkLexerPipeline(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		l := NewLexer(input)
		for {
			tok, err := l.NextToken()
			if err != nil || tok.Type == TokenEOF {
				break
			}
		}
	}
}

func BenchmarkLexerDDL(b *testing.B) {
	input := `
create table Users [
  id: uuid primary_key,
  name: string not_null,
  role: UserRole,
  location: Address
]
`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		l := NewLexer(input)
		for {
			tok, err := l.NextToken()
			if err != nil || tok.Type == TokenEOF {
				break
			}
		}
	}
}
