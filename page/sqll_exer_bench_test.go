package page

import (
	"testing"
)

func BenchmarkSQLLexer_Select(b *testing.B) {
	input := []byte("select name, age from users where age > $1 and name = 'alice'")

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		lex := NewSQLLexer(input)
		b.StartTimer()

		for {
			tok, err := lex.Next()
			if err != nil {
				b.Fatal(err)
			}
			if tok.Type == TokenEOF {
				break
			}
		}
	}
}
