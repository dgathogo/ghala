package prql

import "testing"

func BenchmarkParseInsert(b *testing.B) {
	input := `insert users [ { id: $1, name: "Alice", role: "admin" } ]`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ParseDML(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseUpdate(b *testing.B) {
	input := `from users | filter id == $1 | update { status: "inactive", updated_at: @2026-09-15 }`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ParseDML(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseDelete(b *testing.B) {
	input := `from users | filter id == $1 | delete`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ParseDML(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
