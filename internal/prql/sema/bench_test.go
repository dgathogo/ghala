package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func BenchmarkResolvePipeline(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name, location.city } | sort { id } | take 10`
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

func BenchmarkResolveJoin(b *testing.B) {
	input := `from users | join side:left profiles (this.id == that.user_id) | select { id, name, profiles.bio }`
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
