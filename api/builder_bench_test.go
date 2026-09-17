package api

import (
	"context"
	"testing"
)

func BenchmarkBuilderAST(b *testing.B) {
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_ = From("users").
			Filter(And(Eq("status", "active"), Gte("age", 18))).
			Select("id", "name", "age").
			Sort("-age").
			Take(10).
			Build()
	}
}

func BenchmarkBuilderExecute(b *testing.B) {
	cat := newMockCatalog()
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := From("users").
			Filter(And(Eq("status", "active"), Gte("age", 18))).
			Select("id", "name", "age").
			Sort("-age").
			Take(10).
			Execute(ctx, cat)
		if err != nil {
			b.Fatal(err)
		}
	}
}
