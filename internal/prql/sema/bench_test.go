package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// benchResolve parses input once and benchmarks resolving it against the fake
// provider. The statement is reused across iterations because Resolve does not
// mutate it.
func benchResolve(b *testing.B, input string) {
	b.Helper()
	stmt, err := parser.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	provider := usersProvider()
	b.ReportAllocs()

	for b.Loop() {
		if _, err := Resolve(stmt, provider); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResolvePipeline(b *testing.B) {
	benchResolve(
		b,
		`from users | filter name == "Alice" | select { id, name, location.city } | sort { id } | take 10`,
	)
}

func BenchmarkResolveJoin(b *testing.B) {
	benchResolve(
		b,
		`from users | join side:left profiles (this.id == that.user_id) | select { id, name, profiles.bio }`,
	)
}

func BenchmarkResolveRangeIn(b *testing.B) {
	benchResolve(b, `from users | filter (id | in 1..10) | select { id, name }`)
}

func BenchmarkResolveSubquery(b *testing.B) {
	benchResolve(b, `from (from users | filter id == 1) | select { id, name }`)
}

func BenchmarkResolveRelationLiteral(b *testing.B) {
	benchResolve(b, `from [{a = 1, b = 2}, {a = 3, b = 4}] | select { a }`)
}

// BenchmarkParseAndResolve measures the full front-end cost of a query — lex,
// parse, and resolve — which is what the engine pays per statement.
func BenchmarkParseAndResolve(b *testing.B) {
	input := `from users | filter name == "Alice" | select { id, name, location.city } | sort { id } | take 10`
	provider := usersProvider()
	b.ReportAllocs()

	for b.Loop() {
		stmt, err := parser.ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := Resolve(stmt, provider); err != nil {
			b.Fatal(err)
		}
	}
}
