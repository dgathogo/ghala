package exec

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// benchStationTags builds the Skiza station_tags table: rows of
// (stationuuid, tag) over a small tag vocabulary, so a facet group-by hashes
// into a handful of groups.
func benchStationTags(b *testing.B, rows int) *table.Table {
	b.Helper()
	tags := []string{
		"jazz", "news", "talk", "rock", "pop", "classical", "electronic",
		"hiphop", "country", "blues", "folk", "metal", "reggae", "soul", "latin",
	}
	data := make([][]any, rows)
	for i := range data {
		data[i] = []any{fmt.Sprintf("uuid-%06d", i), tags[i%len(tags)]}
	}
	return newSeededTable(b,
		[]string{"stationuuid", "tag"},
		[]table.ColumnMeta{
			{Name: "stationuuid", TypeID: encoding.TypeVarchar},
			{Name: "tag", TypeID: encoding.TypeVarchar},
		},
		data,
	)
}

// benchEmptyBlocks builds the empty blocks table the facet query left-joins.
func benchEmptyBlocks(b *testing.B) *table.Table {
	b.Helper()
	return newSeededTable(b,
		[]string{"stationuuid"},
		[]table.ColumnMeta{{Name: "stationuuid", TypeID: encoding.TypeVarchar}},
		nil,
	)
}

// BenchmarkFacetTags measures the Skiza facet query: a left join of station_tags
// against the (empty) blocks table, a null filter, a group-by-tag count, a sort,
// and a take.
func BenchmarkFacetTags(b *testing.B) {
	tags := benchStationTags(b, 210000)
	blocks := benchEmptyBlocks(b)
	provider := &MockTableProvider{tables: map[string]*table.Table{
		"station_tags": tags,
		"blocks":       blocks,
	}}
	const query = `from station_tags
		| join side:left blocks (stationuuid == blocks.stationuuid)
		| filter blocks.stationuuid == null
		| group {tag} (aggregate {n = count})
		| sort {-n, tag}
		| take 200`
	p := mustResolve(b, query, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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

// BenchmarkFacetTagsNoJoin is BenchmarkFacetTags without the left join, so the
// join's share of the facet cost is the difference between the two.
func BenchmarkFacetTagsNoJoin(b *testing.B) {
	tags := benchStationTags(b, 210000)
	provider := &MockTableProvider{tables: map[string]*table.Table{"station_tags": tags}}
	const query = `from station_tags
		| group {tag} (aggregate {n = count})
		| sort {-n, tag}
		| take 200`
	p := mustResolve(b, query, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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

// BenchmarkScanStationTags measures a bare scan of station_tags, the floor the
// facet query builds on.
func BenchmarkScanStationTags(b *testing.B) {
	tags := benchStationTags(b, 210000)
	provider := &MockTableProvider{tables: map[string]*table.Table{"station_tags": tags}}
	p := mustResolve(b, `from station_tags | select { tag }`, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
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
