package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Tests that catalog changes (DDL) bump the catalog epoch and automatically
// invalidate prepared statement and AST execution caches.
func TestEngine_CatalogEpochCacheInvalidation(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "epoch_cache.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// Initial epoch
	initialEpoch := db.cat.Epoch()

	// 1. DDL: Create table
	_, err = db.Exec(ctx, "create table users { id = int, name = text }")
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if db.cat.Epoch() <= initialEpoch {
		t.Errorf(
			"expected epoch to increase after create table, got %d (was %d)",
			db.cat.Epoch(),
			initialEpoch,
		)
	}
	epoch1 := db.cat.Epoch()

	// 2. Insert and query to populate query cache
	_, err = db.Exec(ctx, "insert users [ { id: 1, name: 'Alice' } ]")
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	plan, err := db.Query(ctx, "from users | select { id, name }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	_ = plan.Close()

	// Cache should have 1 entry
	db.stmtCacheMu.RLock()
	cacheLen := len(db.stmtCache)
	db.stmtCacheMu.RUnlock()
	if cacheLen != 1 {
		t.Fatalf("expected 1 cached query, got %d", cacheLen)
	}

	// 3. DDL: Create enum -> epoch increases, cache is cleared on next parse
	_, err = db.Exec(ctx, "create enum UserRole { admin = 0, user = 1 }")
	if err != nil {
		t.Fatalf("create enum failed: %v", err)
	}
	if db.cat.Epoch() <= epoch1 {
		t.Errorf(
			"expected epoch to increase after create enum, got %d (was %d)",
			db.cat.Epoch(),
			epoch1,
		)
	}

	// Query again: the entry is recompiled against the current epoch and
	// re-cached under it (per-epoch keying; no whole-cache flush).
	plan2, err := db.Query(ctx, "from users | select { id, name }")
	if err != nil {
		t.Fatalf("query 2 failed: %v", err)
	}
	_ = plan2.Close()

	db.stmtCacheMu.RLock()
	c, ok := db.stmtCache["from users | select { id, name }"]
	db.stmtCacheMu.RUnlock()
	if !ok || c.epoch != db.cat.Epoch() {
		t.Errorf(
			"expected re-cached entry at the current epoch, got ok=%v epoch=%d (current %d)",
			ok,
			c.epoch,
			db.cat.Epoch(),
		)
	}
}
