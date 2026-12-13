package db

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"ghala.dev/internal/vfs"
)

func setupDBFTSTestEngine(t *testing.T, name string) *Engine {
	t.Helper()
	ctx := t.Context()
	eng, err := Open(ctx, name, Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatalf("Open(%s): %v", name, err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	if _, err := eng.Exec(ctx, `
		create table docs { id = int primary_key, title = text, body = text };
		create text index idx_docs_w on docs { title, body } tokenizer:words;
		create text index idx_docs_t on docs { body } tokenizer:trigram;
		insert docs [
			{ id = 1, title = "jazz station", body = "smooth channel stream alpha" },
			{ id = 2, title = "rock station", body = "guitar riff channel beta" }
		];
	`); err != nil {
		t.Fatalf("setup %s: %v", name, err)
	}
	return eng
}

func countQueryRows(t *testing.T, r *Rows) int {
	t.Helper()
	defer func() { _ = r.Close() }()
	n := 0
	for r.Next() {
		n++
	}
	if err := r.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return n
}

func TestDB_FTSCacheLifecycleIsolationAndVacuum(t *testing.T) {
	ctx := t.Context()
	engA := setupDBFTSTestEngine(t, "fts_cache_a.db")
	engB := setupDBFTSTestEngine(t, "fts_cache_b.db")

	// 1. Multi-DB isolation + warm cache hits on ReadTx/Query.
	if _, err := engB.Exec(ctx, `insert docs [ { id = 3, title = "jazz", body = "uniqueengineb" } ]`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		rowsA, err := engA.Query(ctx, `from docs | search "uniqueengineb" score:score | select { id, score }`)
		if err != nil {
			t.Fatal(err)
		}
		if n := countQueryRows(t, rowsA); n != 0 {
			t.Fatalf("engA leaked engB term: got %d rows", n)
		}
		rowsB, err := engB.Query(ctx, `from docs | filter (body ~ "uniqueengineb") | select { id }`)
		if err != nil {
			t.Fatal(err)
		}
		if n := countQueryRows(t, rowsB); n != 1 {
			t.Fatalf("engB trigram rows = %d, want 1", n)
		}
	}
	if engA.ftsCache.Stats().SegHits == 0 || engB.ftsCache.Stats().SegHits == 0 {
		t.Fatalf("expected cache hits on repeated queries: A=%+v B=%+v", engA.ftsCache.Stats(), engB.ftsCache.Stats())
	}

	// 2. Uncommitted WriteTx inserts & DDL + Rollback must not pollute Engine.ftsCache.
	if err := engA.Update(ctx, func(wtx *WriteTx) error {
		if _, err := wtx.Exec(ctx, `insert docs [ { id = 99, title = "ghost", body = "phantomtoken" } ]`); err != nil {
			return err
		}
		r, err := wtx.Query(ctx, `from docs | search "phantomtoken" score:score | select { id }`)
		if err != nil {
			return err
		}
		if n := countQueryRows(t, r); n != 1 {
			return fmt.Errorf("WriteTx uncommitted search rows = %d, want 1", n)
		}
		return errors.New("force rollback")
	}); err == nil {
		t.Fatal("expected rollback error")
	}
	afterRB, err := engA.Query(ctx, `from docs | search "phantomtoken" score:score | select { id }`)
	if err != nil {
		t.Fatal(err)
	}
	if n := countQueryRows(t, afterRB); n != 0 {
		t.Fatalf("rolled-back term visible in engA: %d rows", n)
	}

	// 3. Committed DROP + CREATE TEXT INDEX + stale concurrent ReadTx epoch isolation.
	oldRead, err := engA.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = oldRead.Close() }()
	rOldWarm, err := oldRead.Query(ctx, `from docs | search "jazz" score:score | select { id }`)
	if err != nil {
		t.Fatal(err)
	}
	if n := countQueryRows(t, rOldWarm); n != 1 {
		t.Fatalf("oldRead warm rows = %d, want 1", n)
	}

	if _, err := engA.Exec(ctx, `
		drop index idx_docs_w;
		drop index idx_docs_t;
		create text index idx_docs_w on docs { title, body } tokenizer:words;
		create text index idx_docs_t on docs { body } tokenizer:trigram;
		insert docs [ { id = 50, title = "jazz", body = "rebornchannel" } ];
	`); err != nil {
		t.Fatal(err)
	}

	rNew, err := engA.Query(ctx, `from docs | search "rebornchannel" score:score | select { id }`)
	if err != nil {
		t.Fatal(err)
	}
	if n := countQueryRows(t, rNew); n != 1 {
		t.Fatalf("post-DDL search rows = %d, want 1", n)
	}
	rTri, err := engA.Query(ctx, `from docs | filter (body ~ "rebornchannel") | select { id }`)
	if err != nil {
		t.Fatal(err)
	}
	if n := countQueryRows(t, rTri); n != 1 {
		t.Fatalf("post-DDL trigram rows = %d, want 1", n)
	}

	// Close stale reader before VACUUM.
	_ = oldRead.Close()
	if err := engA.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if engA.ftsCache.UsedBytes() != 0 {
		t.Fatalf("ftsCache not reset by Vacuum: UsedBytes=%d", engA.ftsCache.UsedBytes())
	}
	rPostVac, err := engA.Query(ctx, `from docs | search "rebornchannel" score:score | select { id }`)
	if err != nil {
		t.Fatal(err)
	}
	if n := countQueryRows(t, rPostVac); n != 1 {
		t.Fatalf("post-Vacuum search rows = %d, want 1", n)
	}

	// 4. Concurrent readers sharing engA.ftsCache under -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 8 {
				r, qerr := engA.Query(ctx, `from docs | search "jazz" score:score | select { id }`)
				if qerr != nil {
					t.Errorf("concurrent search: %v", qerr)
					return
				}
				if countQueryRows(t, r) == 0 {
					t.Errorf("concurrent search returned 0 rows")
					return
				}
			}
		})
	}
	wg.Wait()
}
