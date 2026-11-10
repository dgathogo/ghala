package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestEngine_BulkWriteExceedingPoolCapacity covers a chunked bulk write whose
// committed pages outnumber the buffer pool's frames. Under deferred durability
// the pool holds committed pages whose WAL frames are not yet fsynced, so the
// write-ahead tripwire refuses to write them back. Eviction must pass over those
// frames and reuse a clean one; before that, the pool filled with undurable
// pages and the next transaction failed with "page lsn exceeds durable wal lsn"
// even though clean frames were available.
//
// Wide rows keep the test small: a few thousand rows exceed the 1024-frame pool
// in well under a second, where narrow rows would need tens of thousands.
func TestEngine_BulkWriteExceedingPoolCapacity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pool_pressure.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, blob = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	blob := strings.Repeat("x", 4000)
	const chunk, total = 200, 4000
	for start := 0; start < total; start += chunk {
		tx, err := db.BeginTx(ctx)
		if err != nil {
			t.Fatalf("begin at %d: %v", start, err)
		}
		var sb strings.Builder
		sb.WriteString("insert t [ ")
		for i := start; i < start+chunk; i++ {
			if i > start {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{ id: %d, blob: "%s" }`, i, blob)
		}
		sb.WriteString(" ]")
		if _, err := tx.Exec(ctx, sb.String()); err != nil {
			t.Fatalf("insert at %d: %v", start, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit at %d (pool resident=%d): %v", start, db.pool.ResidentCount(), err)
		}
	}

	plan, err := db.Query(ctx, `from t | aggregate { n = count }`)
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("count next: %v", err)
	}
	if n, ok := tup.Values[0].(int64); !ok || n != total {
		t.Fatalf("row count = %v, want %d", tup.Values[0], total)
	}
}
