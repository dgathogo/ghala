package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// Bulk-write throughput benchmarks (roadmap 3.3). Skiza's sync writes tens of
// thousands of rows per run; these measure the shape it uses — one multi-row
// statement per batch, with `on conflict … do update` for the upsert path.

// buildBulkInsert builds an `insert stations [ … ]` statement with n rows whose
// keys are prefixed with batch. When upsert is true it appends an
// `on conflict … do update` clause.
func buildBulkInsert(batch, n int, upsert bool) string {
	var sb strings.Builder
	sb.WriteString("insert stations [\n")
	for i := range n {
		if i > 0 {
			sb.WriteString(",\n")
		}
		fmt.Fprintf(
			&sb,
			`{ stationuuid: "b%d-uuid-%08d", name: "Station %d", country: "US", votes: %d }`,
			batch, i, i, i%1000,
		)
	}
	sb.WriteString("\n]")
	if upsert {
		sb.WriteString(" on conflict stationuuid do update { name = excluded.name, votes = excluded.votes }")
	}
	return sb.String()
}

func benchBulkDB(b *testing.B) (*Database, context.Context) {
	b.Helper()
	dbPath := filepath.Join(b.TempDir(), "bulk.db")
	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	})
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table stations {
		stationuuid = text primary_key,
		name = text not_null,
		country = text,
		votes = int
	}`); err != nil {
		b.Fatal(err)
	}
	return db, ctx
}

func BenchmarkEngine_BulkInsert(b *testing.B) {
	const rows = 10_000
	db, ctx := benchBulkDB(b)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		// Build the statement outside the timed region: the caller supplies the
		// SQL, so its construction is not part of the engine's insert cost. A
		// fresh batch each iteration keeps the keys unique (no primary-key
		// clash).
		b.StopTimer()
		stmt := buildBulkInsert(i, rows, false)
		b.StartTimer()

		if _, err := db.Exec(ctx, stmt); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(rows*b.N)/b.Elapsed().Seconds(), "rows/sec")
}

func BenchmarkEngine_BulkUpsert(b *testing.B) {
	const rows = 10_000
	db, ctx := benchBulkDB(b)
	stmt := buildBulkInsert(0, rows, true)

	// Seed once so every measured iteration takes the update path.
	if _, err := db.Exec(ctx, stmt); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := db.Exec(ctx, stmt); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(rows*b.N)/b.Elapsed().Seconds(), "rows/sec")
}
