package prql

import "testing"

func BenchmarkLexerPipeline(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name, location.city } | take 10`
	b.ReportAllocs()

	for b.Loop() {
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
	b.ReportAllocs()

	for b.Loop() {
		l := NewLexer(input)
		for {
			tok, err := l.NextToken()
			if err != nil || tok.Type == TokenEOF {
				break
			}
		}
	}
}

func BenchmarkParseCreateTable(b *testing.B) {
	input := `
create table users [
  id: int64 primary_key,
  name: string not_null,
  role: UserRole,
  location: Address
]
`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDDL(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseCreateEnum(b *testing.B) {
	input := `create enum UserRole [ 'admin', 'member', 'guest' ]`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDDL(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseCreateType(b *testing.B) {
	input := `create type Address [ street: string, zip: int64 not_null ]`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDDL(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseDropType(b *testing.B) {
	input := `drop type Address`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDDL(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseIsNull(b *testing.B) {
	input := `location.zip is not null`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseExpr(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseInsert(b *testing.B) {
	input := `insert users [ { id: $1, name: "Alice", role: "admin" } ]`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDML(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseUpdate(b *testing.B) {
	input := `from users | filter id == $1 | update { status: "inactive", updated_at: @2026-09-15 }`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDML(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseDelete(b *testing.B) {
	input := `from users | filter id == $1 | delete`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseDML(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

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

func BenchmarkParsePipelineSimple(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name } | take 10`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParsePipelineComplex(b *testing.B) {
	input := `
from orders
filter total > 100.0 and status != "canceled"
derive { discounted = total * 0.9, tax = total * 0.08 }
sort { id, -created_at }
take 20
`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
