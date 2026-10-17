package engine

import (
	"errors"
	"testing"
)

// Contract tests for the statement coordinator:
//
//   - The pipeline cache is keyed by (query text, catalog epoch): an entry is
//     valid only while the catalog epoch it was compiled against matches the
//     current one. DDL must not discard the whole cache — entries compiled
//     against older epochs are retained and simply miss; each query text
//     carries at most one entry (its latest compile).
//   - A missing table is reported through a structured sentinel: the compile
//     path's error satisfies errors.Is for the engine's table-not-found
//     sentinel, without matching error strings.

func TestCoordinator_CacheEntriesSurviveDDLAndRetireByEpoch(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table users { id = int, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	q1 := "from users | select { id, name }"
	q2 := "from users | filter id == 1 | select { name }"
	for _, q := range []string{q1, q2} {
		plan, err := db.Query(ctx, q)
		if err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		if err := plan.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}

	db.stmtCacheMu.RLock()
	n := len(db.stmtCache)
	db.stmtCacheMu.RUnlock()
	if n != 2 {
		t.Fatalf("expected 2 cached pipelines after two distinct queries, got %d", n)
	}

	// DDL advances the epoch. Recompiling q1 must retain q2's entry (keyed
	// retirement), not flush the whole cache.
	before := db.cat.Epoch()
	if _, err := db.Exec(ctx, `create enum role { admin = 0, user = 1 }`); err != nil {
		t.Fatalf("create enum: %v", err)
	}
	if db.cat.Epoch() <= before {
		t.Fatalf("expected epoch advance after DDL: %d -> %d", before, db.cat.Epoch())
	}

	plan, err := db.Query(ctx, q1)
	if err != nil {
		t.Fatalf("re-query q1: %v", err)
	}
	if err := plan.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db.stmtCacheMu.RLock()
	c1, ok1 := db.stmtCache[q1]
	c2, ok2 := db.stmtCache[q2]
	db.stmtCacheMu.RUnlock()
	if !ok1 || !ok2 {
		t.Fatalf("entries missing after DDL: q1=%v q2=%v (whole-cache flush superseded)", ok1, ok2)
	}
	if c1.epoch != db.cat.Epoch() {
		t.Fatalf("q1 entry epoch %d, want current %d", c1.epoch, db.cat.Epoch())
	}
	if c2.epoch != before {
		t.Fatalf(
			"q2 entry epoch %d, want its compile epoch %d (not yet recompiled)",
			c2.epoch,
			before,
		)
	}

	// q2 recompiles against the current epoch on its next use and must be
	// served correctly despite the stale cached entry.
	plan2, err := db.Query(ctx, q2)
	if err != nil {
		t.Fatalf("re-query q2 after DDL: %v", err)
	}
	if err := plan2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db.stmtCacheMu.RLock()
	c2, ok2 = db.stmtCache[q2]
	db.stmtCacheMu.RUnlock()
	if !ok2 || c2.epoch != db.cat.Epoch() {
		t.Fatalf(
			"q2 entry after re-query: ok=%v epoch=%d, want epoch %d",
			ok2,
			c2.epoch,
			db.cat.Epoch(),
		)
	}
}

func TestCoordinator_MissingTableIsStructuredSentinel(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.provider.GetTable("missing"); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("provider.GetTable error = %v, want errors.Is ErrTableNotFound", err)
	}
	if _, err := db.provider.GetPhysical("missing"); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("provider.GetPhysical error = %v, want errors.Is ErrTableNotFound", err)
	}

	ctx := t.Context()
	if _, err := db.Query(ctx, "from missing | select { id }"); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("Query error = %v, want errors.Is ErrTableNotFound", err)
	}
}
