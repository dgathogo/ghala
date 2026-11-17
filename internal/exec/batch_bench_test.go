package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// benchScanDrain drains a bare scan of the wide 17-column table either through
// the batch seam (one NextBatch call per page) or per row (one Next call per
// row). The two share everything but the transport, so the gap is the per-row
// call overhead the batch amortizes across a page.
func benchScanDrain(b *testing.B, batch bool) {
	b.Helper()
	tbl := benchWideTable(b, 70000)
	provider := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}
	p := mustResolve(b, `from stations`, provider, nil)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		plan, err := BuildPlan(p, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
		if batch {
			bo := AsBatch(plan)
			if err := bo.Init(ctx); err != nil {
				b.Fatal(err)
			}
			for {
				_, err := bo.NextBatch(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			_ = bo.Close()
			continue
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if errors.Is(err, io.EOF) || tup == nil {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		_ = plan.Close()
	}
}

// BenchmarkScanRowsDrain drains a wide scan one row at a time through Next.
func BenchmarkScanRowsDrain(b *testing.B) { benchScanDrain(b, false) }

// BenchmarkScanBatchDrain drains the same wide scan one page at a time through
// the batch seam. It is the Phase 2 gate: the batch-aware scan beats the
// per-row path on the scan floor.
func BenchmarkScanBatchDrain(b *testing.B) { benchScanDrain(b, true) }
