package exec

import (
	"context"
	"testing"

	"zenithdb/prql"
)

func BenchmarkNestedLoopJoinInner(b *testing.B) {
	cat := newMockCatalog()
	input := `from users | join orders [on: id == orders.user_id] | select { id, name, orders.price }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		plan, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}

func BenchmarkNestedLoopJoinLeft(b *testing.B) {
	cat := newMockCatalog()
	input := `from users | join orders [on: id == orders.user_id, side: left] | select { id, name, orders.price }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		plan, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}
