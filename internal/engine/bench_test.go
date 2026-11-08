package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"testing"
)

// BenchmarkEngine_QueryCacheHit and BenchmarkEngine_QueryCacheMiss isolate
// the Task 3.2 IR pipeline cache. Both run the same query shape; the hit case
// repeats one query text (epoch stable, cache serves the compiled pipeline),
// the miss case alternates between two texts (every iteration compiles).
// The hit-vs-miss delta is the cache's per-query value.
func BenchmarkEngine_QueryCacheHit(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_engine_cache_hit.db")

	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	_, _ = db.Exec(ctx, "create table users { id = int, name = text }")
	_, _ = db.Exec(ctx, `insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`)

	// Warm the cache once so the loop measures hits, not the first compile.
	plan, err := db.Query(ctx, "from users | select { id, name }")
	if err != nil {
		b.Fatal(err)
	}
	_ = plan.Close()

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		plan, err := db.Query(ctx, "from users | select { id, name }")
		if err != nil {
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

func BenchmarkEngine_QueryCacheMiss(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_engine_cache_miss.db")

	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	_, _ = db.Exec(ctx, "create table users { id = int, name = text }")
	_, _ = db.Exec(ctx, `insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`)

	// The statement cache is keyed by exact query text and bounded at 512
	// entries, so alternating a small set of texts would leave them all
	// resident — a hit, not a miss. Use a unique text per iteration instead: the
	// trailing comment is stripped by the lexer, so the compiled pipeline is
	// identical while the cache key is not, forcing a miss and the full
	// lex/parse/resolve cost every iteration.
	const base = "from users | select { id, name } # "

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		plan, err := db.Query(ctx, base+strconv.Itoa(i))
		if err != nil {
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

func BenchmarkEngine_ExecInsert(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_engine_exec.db")

	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	_, err = db.Exec(ctx, "create table users { id = int, name = text }")
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		_, err := db.Exec(ctx, `insert users [ { id: 1, name: "bench" } ]`)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEngine_QueryPipeline(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_engine_query.db")

	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	_, _ = db.Exec(ctx, "create table users { id = int, name = text }")
	_, _ = db.Exec(ctx, `insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`)

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		plan, err := db.Query(ctx, "from users | select { id, name }")
		if err != nil {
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

func BenchmarkEngine_TxCommit(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_engine_tx_commit.db")

	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	_, _ = db.Exec(ctx, "create table ledger { id = int, val = text }")

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		tx, err := db.BeginTx(ctx)
		if err != nil {
			b.Fatal(err)
		}
		_, err = tx.Exec(ctx, `insert ledger [ { id: 1, val: "entry" } ]`)
		if err != nil {
			b.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEngine_TxRollback(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_engine_tx_rollback.db")

	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	_, _ = db.Exec(ctx, "create table ledger { id = int, val = text }")

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		tx, err := db.BeginTx(ctx)
		if err != nil {
			b.Fatal(err)
		}
		_, err = tx.Exec(ctx, `insert ledger [ { id: 1, val: "entry" } ]`)
		if err != nil {
			b.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEngine_SessionLifecycle(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench_engine_session.db")

	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	_, _ = db.Exec(ctx, "create table items { id = int }")
	_, _ = db.Exec(ctx, "insert items [ { id: 1 } ]")

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		sess := db.NewSession()
		rows, err := sess.Query(ctx, "from items | select { id }", nil)
		if err != nil {
			b.Fatal(err)
		}
		var dest [1]driver.Value
		_ = rows.Next(dest[:])
		_ = rows.Close()
		_ = sess.Close()
	}
}

func BenchmarkEngine_MemoryMode(b *testing.B) {
	db, err := Open(":memory:")
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(":memory:")
	}()

	ctx := context.Background()
	_, _ = db.Exec(ctx, "create table fast { id = int, name = text }")

	b.ResetTimer()
	b.ReportAllocs()

	i := 0
	for b.Loop() {
		_, err := db.Exec(ctx, `insert fast [ { id: 1, name: "ram" } ]`)
		if err != nil {
			b.Fatal(err)
		}
		// Bound memory: an in-memory insert per iteration would otherwise
		// accumulate millions of rows over a full run.
		i++
		if i%10_000 == 0 {
			b.StopTimer()
			if _, err := db.Exec(ctx, `from fast | delete`); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	}
}
