package exec

import (
	"context"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

func BenchmarkPlannerIndexScan(b *testing.B) {
	cat := newMockCatalogWithIndexes()
	input := `from users | filter id == 2 | select { id, name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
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

	b.ReportAllocs()

	for b.Loop() {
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

	b.ReportAllocs()

	for b.Loop() {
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
