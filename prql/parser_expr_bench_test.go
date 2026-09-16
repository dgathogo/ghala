package prql

import "testing"

func BenchmarkParseExprSimple(b *testing.B) {
	input := "id == $1"
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ParseExpr(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseExprComplex(b *testing.B) {
	input := `user.location.city == "New York" and age >= 21 or not is_blocked`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ParseExpr(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
