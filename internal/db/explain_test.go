package db_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/vfs"
)

func assertNoStats(t *testing.T, n db.ExplainNode) {
	t.Helper()
	if n.Stats != nil {
		t.Fatalf("expected nil Stats when Analyze=false, got %+v on %s", n.Stats, n.Name)
	}
	for _, ch := range n.Children {
		assertNoStats(t, ch)
	}
}

func assertHasLeafStats(t *testing.T, n db.ExplainNode) bool {
	t.Helper()
	if n.Stats != nil && n.Stats.RowsOut > 0 {
		return true
	}
	for _, ch := range n.Children {
		if assertHasLeafStats(t, ch) {
			return true
		}
	}
	return false
}

func TestEngine_ExplainStructured(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e, err := db.Open(ctx, "explain.db", db.Options{
		FS:            vfs.NewMemFS(),
		WorkMemBytes:  4 << 20,
		PlanCacheSize: 32,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := e.Exec(ctx, `
		create table items { id = int primary_key, name = text not_null };
		insert items [{ id = 1, name = "a" }, { id = 2, name = "b" }, { id = 3, name = "c" }];
	`); err != nil {
		_ = e.Close()
		t.Fatalf("seed: %v", err)
	}

	q := `from items | filter id >= $1 | sort { -id }`

	// 1. Cold non-analyze Explain: PlanCacheHit=false, Stats=nil everywhere.
	rep1, err := e.Explain(ctx, q, db.ExplainOptions{Args: []any{2}})
	if err != nil {
		_ = e.Close()
		t.Fatalf("Explain(cold): %v", err)
	}
	if rep1.Analyze || rep1.PlanCacheHit || rep1.Plan.Name == "" || rep1.Text == "" {
		_ = e.Close()
		t.Fatalf("unexpected cold ExplainReport: %+v", rep1)
	}
	exRows, err := e.Query(ctx, "explain "+q, 2)
	if err != nil {
		_ = e.Close()
		t.Fatalf("Query explain: %v", err)
	}
	if !exRows.Next() {
		_ = exRows.Close()
		_ = e.Close()
		t.Fatal("expected explain row")
	}
	exRow, rerr := exRows.Row()
	_ = exRows.Close()
	if rerr != nil {
		_ = e.Close()
		t.Fatalf("explain Row: %v", rerr)
	}
	if rep1.Text != exRow[0].Text() {
		_ = e.Close()
		t.Fatalf("Explain Text mismatch:\ngot:\n%s\nwant:\n%s", rep1.Text, exRow[0].Text())
	}
	if rep1.WorkMemLimitBytes != 4<<20 {
		_ = e.Close()
		t.Fatalf("WorkMemLimitBytes = %d, want %d", rep1.WorkMemLimitBytes, 4<<20)
	}
	assertNoStats(t, rep1.Plan)

	// Populate plan cache via Query, then verify Explain peeks cache without mutating hit/miss stats.
	rows, err := e.Query(ctx, q, 2)
	if err != nil {
		_ = e.Close()
		t.Fatalf("Query: %v", err)
	}
	_ = rows.Close()
	beforeStats := e.Stats()

	rep2, err := e.Explain(ctx, q, db.ExplainOptions{Analyze: true, Args: []any{2}})
	if err != nil {
		_ = e.Close()
		t.Fatalf("Explain(analyze): %v", err)
	}
	afterStats := e.Stats()
	if afterStats.PlanCacheHits != beforeStats.PlanCacheHits ||
		afterStats.PlanCacheMisses != beforeStats.PlanCacheMisses {
		_ = e.Close()
		t.Fatalf("Explain mutated plan cache counters: before=%+v after=%+v", beforeStats, afterStats)
	}
	if !rep2.Analyze || !rep2.PlanCacheHit || !strings.Contains(rep2.Text, "rows_out=") {
		_ = e.Close()
		t.Fatalf("unexpected analyze ExplainReport: %+v", rep2)
	}
	if !assertHasLeafStats(t, rep2.Plan) || rep2.WorkMemPeakBytes <= 0 {
		_ = e.Close()
		t.Fatalf("expected runtime operator stats and WorkMemPeakBytes > 0: %+v", rep2)
	}

	// Stripped `explain analyze` prefix also probes underlying cached query key.
	rep3, err := e.Explain(ctx, "# comment\nexplain analyze "+q, db.ExplainOptions{Args: []any{2}})
	if err != nil {
		_ = e.Close()
		t.Fatalf("Explain(prefixed analyze): %v", err)
	}
	if !rep3.Analyze || !rep3.PlanCacheHit {
		_ = e.Close()
		t.Fatalf("expected Analyze=true and PlanCacheHit=true for prefixed query, got %+v", rep3)
	}

	// Non-pipeline / multi-statement / canceled errors.
	badQueries := []string{
		"",
		`create table t2 { id = int primary_key }`,
		`insert items [{ id = 9, name = "z" }]`,
		`let a = 1; from items`,
	}
	for _, bad := range badQueries {
		if _, err := e.Explain(ctx, bad, db.ExplainOptions{}); !errors.Is(err, db.ErrInvalidArgument) {
			_ = e.Close()
			t.Fatalf("Explain(%q) err = %v, want ErrInvalidArgument", bad, err)
		}
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := e.Explain(cctx, q, db.ExplainOptions{}); !errors.Is(err, context.Canceled) {
		_ = e.Close()
		t.Fatalf("Explain(canceled) err = %v, want context.Canceled", err)
	}

	_ = e.Close()
	if _, err := e.Explain(ctx, q, db.ExplainOptions{}); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("Explain(closed) err = %v, want ErrClosed", err)
	}
}
