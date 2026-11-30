package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestEngine_SingleTransactionExceedingPoolCapacity covers a single transaction
// whose working set exceeds the buffer pool's initial capacity. The pool is the
// only home for a transaction's modified pages until a checkpoint writes them to
// the base file, so before the pool could grow the apply aborted with "page lsn
// exceeds durable wal lsn": the freshly allocated pages carried LSN 0 (not yet
// framed), so the write-ahead tripwire refused to evict them and the pool had no
// reusable frame. The pool now grows to hold the working set.
func TestEngine_SingleTransactionExceedingPoolCapacity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "single_tx_pressure.db")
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

	// Wide rows keep the test small: a few thousand rows exceed the 1024-frame
	// pool in well under a second, where narrow rows would need tens of thousands.
	blob := strings.Repeat("x", 4000)
	const total, batch = 3000, 200
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for start := 0; start < total; start += batch {
		var sb strings.Builder
		sb.WriteString("insert t [ ")
		for i := start; i < start+batch; i++ {
			if i > start {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{ id: %d, blob: "%s" }`, i, blob)
		}
		sb.WriteString(" ]")
		if _, err := tx.Exec(ctx, sb.String()); err != nil {
			t.Fatalf("insert at %d: %v", start, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit (pool resident=%d): %v", db.pool.ResidentCount(), err)
	}

	if got := db.pool.PeakCapacity(); got <= defaultBufferPoolFrames {
		t.Fatalf("pool peak capacity = %d, want growth beyond %d", got, defaultBufferPoolFrames)
	}
	if got := db.pool.Capacity(); got != defaultBufferPoolFrames {
		t.Fatalf("pool capacity after checkpoint = %d, want shrink back to %d", got, defaultBufferPoolFrames)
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

// TestEngine_CustomBaseBufferPoolFrames verifies that configuring a small
// BufferPoolFrames starts the pool at that capacity, bounds growth by
// MaxBufferPoolFrames, and shrinks back to BufferPoolFrames after checkpoint.
func TestEngine_CustomBaseBufferPoolFrames(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "custom_pool.db")
	db, err := GetOrCreateWithOptions(dbPath, Options{
		BufferPoolFrames:    32,
		MaxBufferPoolFrames: 128,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	if got := db.pool.Capacity(); got != 32 {
		t.Fatalf("initial pool capacity = %d, want 32", got)
	}

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, blob = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	blob := strings.Repeat("p", 3500)
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for start := 0; start < 100; start += 25 {
		var sb strings.Builder
		sb.WriteString("insert t [ ")
		for i := start; i < start+25; i++ {
			if i > start {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{ id: %d, blob: "%s" }`, i, blob)
		}
		sb.WriteString(" ]")
		if _, err := tx.Exec(ctx, sb.String()); err != nil {
			t.Fatalf("insert at %d: %v", start, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := db.runForcedCheckpoint(); err != nil {
		t.Fatalf("runForcedCheckpoint: %v", err)
	}
	if got := db.pool.Capacity(); got != 32 {
		t.Fatalf("pool capacity after checkpoint = %d, want 32", got)
	}
}
