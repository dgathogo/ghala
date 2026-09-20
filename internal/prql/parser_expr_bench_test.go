package prql

import "testing"

func BenchmarkParseExprSimple(b *testing.B) {
	input := "id == $1"
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseExpr(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseExprComplex(b *testing.B) {
	input := `user.location.city == "New York" and age >= 21 or not is_blocked`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseExpr(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
