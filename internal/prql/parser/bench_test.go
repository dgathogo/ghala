package parser

import "testing"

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

func BenchmarkParseNullCheck(b *testing.B) {
	input := `location.zip == null`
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
	input := `user.location.city == "New York" && age >= 21 || !is_blocked`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseExpr(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseExprRange(b *testing.B) {
	input := `age | in 25..40`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParseExpr(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseExprPipe(b *testing.B) {
	input := `name | in ["IT", "HR", "Sales"]`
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
filter total > 100.0 && status != "canceled"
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

func BenchmarkParsePipelineJoin(b *testing.B) {
	input := `from users | join side:left profiles (this.id == that.user_id) | select { id, name, profiles.bio }`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParsePipelineSubquery(b *testing.B) {
	input := `from (from users | filter id == 1) | select { id, name }`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParsePipelineRelationLiteral(b *testing.B) {
	input := `from [{a = 1, b = 2}, {a = 3, b = 4}] | select { a }`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParsePipelineRangeFilter(b *testing.B) {
	input := `from users | filter (age | in 25..40) | select { id, name }`
	b.ReportAllocs()

	for b.Loop() {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
