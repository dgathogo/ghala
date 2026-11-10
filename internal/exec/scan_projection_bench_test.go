package exec

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// benchWideTable builds a 17-column table shaped like the Skiza stations table:
// a wide row where most columns are text, so a full scan decodes far more than
// any single query reads.
func benchWideTable(b *testing.B, rows int) *table.Table {
	b.Helper()
	names := []string{
		"stationuuid", "name", "url", "url_resolved", "homepage", "favicon",
		"tags", "country", "countrycode", "language", "codec", "bitrate",
		"votes", "clickcount", "clicktrend", "lastcheckok", "lastchecktime",
	}
	meta := make([]table.ColumnMeta, len(names))
	for i, n := range names {
		meta[i] = table.ColumnMeta{Name: n, TypeID: encoding.TypeVarchar}
	}
	data := make([][]any, rows)
	for i := range data {
		row := make([]any, len(names))
		for j := range row {
			row[j] = fmt.Sprintf("v-%06d-%02d", i, j)
		}
		data[i] = row
	}
	return newSeededTable(b, names, meta, data)
}

// BenchmarkCountWideTable measures an ungrouped `count` over a wide table. The
// planner routes it to the RowCountOperator fast path, so the cost is the view's
// live-row count, not a scan: it is the read-path counterpart to
// BenchmarkScanWideCountDistinct, which must decode the column it counts.
func BenchmarkCountWideTable(b *testing.B) {
	tbl := benchWideTable(b, 70000)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	p := mustResolve(b, `from stations | aggregate {n = count}`, provider, nil)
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

// BenchmarkScanWideCountDistinct measures a `count_distinct` over a wide table:
// the projection pushdown decodes only the counted column, but the scan still
// walks every row.
func BenchmarkScanWideCountDistinct(b *testing.B) {
	tbl := benchWideTable(b, 70000)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	p := mustResolve(b, `from stations | aggregate {n = count_distinct stationuuid}`, provider, nil)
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
