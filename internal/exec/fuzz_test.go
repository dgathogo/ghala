package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func fuzzExecSeeds() []string {
	return []string{
		"",
		"from users",
		"from users | select { id, name }",
		"from users | filter age > 18 | select { id, name }",
		`from users | filter status == "active" | sort { -age } | take 2`,
		"from users | join side:left orders (id == orders.user_id) | select { id, name, orders.price }",
		"from users | join orders (age)",
		"from users | derive { total = age * 2 } | select { id, total }",
		"from users | filter name == true",
		"from users | derive { x = name + 1 }",
		"from users | filter missing == 1",
		"from users | filter age == \"thirty\"",
		"from users | sort { location.city } | take 1000000",
		"from users | select { location.city } | take 0",
		"from users | derive { a = id, b = a + 1 } | select { b }",
		"from nope",
		"from users | take -1",
		"from users | filter id == null",
		"from users | window rolling:3 (derive { s = sum age })",
		"from users | group {status} (aggregate { n = count, avg_age = average age })",
		"let a = (from users | filter age > 20)\nfrom a | join orders (a.id == orders.user_id)",
		"from users | select { id } | append (from orders | select { id })",
		"from users | select { id } | remove (from orders | select { id = user_id })",
		"from users | select { id } | intersect (from orders | select { id = user_id })",
		`from users | derive { tier = case [ age > 30 => "hi", true => "lo" ] }`,
	}
}

func renderCanonicalRows(rows [][]any) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		var sb strings.Builder
		for _, v := range r {
			fmt.Fprintf(&sb, "%v|", v)
		}
		out[i] = sb.String()
	}
	slices.Sort(out)
	return out
}

// FuzzExecPipeline drives the full parse -> plan -> execute path over hostile
// query text against a fixed mock catalog, and verifies batch-seam execution
// (AsBatch) agrees with row-by-row execution on error/EOF and emitted rows.
func FuzzExecPipeline(f *testing.F) {
	provider := newMockCatalog(f)
	for _, s := range fuzzExecSeeds() {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, query string) {
		plan, err := resolveAndBuild(query, provider, nil, nil)
		if err != nil {
			return
		}

		ctx := context.Background()
		if err := plan.Init(ctx); err != nil {
			_ = plan.Close()
			return
		}

		const maxRows = 10_000
		var (
			rowVals  [][]any
			rowErr   error
			hitLimit bool
		)
		for i := range maxRows {
			tup, nerr := plan.Next(ctx)
			if nerr != nil {
				if !errors.Is(nerr, io.EOF) {
					rowErr = nerr
				}
				break
			}
			rowVals = append(rowVals, slices.Clone(tup.Values))
			if i == maxRows-1 {
				hitLimit = true
			}
		}
		_ = plan.Close()

		if hitLimit {
			return
		}

		plan2, err2 := resolveAndBuild(query, provider, nil, nil)
		if err2 != nil {
			t.Fatalf("second resolveAndBuild failed: %v", err2)
		}
		bo := AsBatch(plan2)
		if ierr := bo.Init(ctx); ierr != nil {
			_ = bo.Close()
			if rowErr == nil {
				t.Fatalf("batch Init failed (%v) where row-by-row succeeded", ierr)
			}
			return
		}
		var (
			batchVals [][]any
			batchErr  error
		)
		for range maxRows {
			b, berr := bo.NextBatch(ctx)
			if berr != nil {
				if !errors.Is(berr, io.EOF) {
					batchErr = berr
				}
				break
			}
			for _, r := range b.Rows {
				batchVals = append(batchVals, slices.Clone(r))
			}
		}
		_ = bo.Close()

		if (rowErr == nil) != (batchErr == nil) {
			t.Fatalf("row vs batch error mismatch for %q: row=%v batch=%v", query, rowErr, batchErr)
		}
		if rowErr == nil {
			gotRow := renderCanonicalRows(rowVals)
			gotBatch := renderCanonicalRows(batchVals)
			if !slices.Equal(gotRow, gotBatch) {
				t.Fatalf("row vs batch output diverged for %q:\n  row:   %v\n  batch: %v", query, gotRow, gotBatch)
			}
		}
	})
}

// TestFuzzExecSeedsFast pins that every seed in FuzzExecPipeline runs quickly,
// catching super-linear planner or executor slowdowns early.
func TestFuzzExecSeedsFast(t *testing.T) {
	provider := newMockCatalog(t)
	ctx := context.Background()
	start := time.Now()
	for _, query := range fuzzExecSeeds() {
		plan, err := resolveAndBuild(query, provider, nil, nil)
		if err != nil {
			continue
		}
		if err := plan.Init(ctx); err != nil {
			_ = plan.Close()
			continue
		}
		for range 1000 {
			if _, err := plan.Next(ctx); err != nil {
				break
			}
		}
		_ = plan.Close()
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("FuzzExecPipeline seeds took %v, want < 2s", elapsed)
	}
}
