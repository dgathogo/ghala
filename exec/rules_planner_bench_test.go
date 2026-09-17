package exec

import (
	"context"
	"testing"

	"zenithdb/prql"
)

func BenchmarkPlannerIndexScan(b *testing.B) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := BuildPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExplainPlan(b *testing.B) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ExplainPlan(stmt, cat, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIndexScanExecution(b *testing.B) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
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
