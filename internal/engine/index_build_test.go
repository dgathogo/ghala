package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// Contract tests for transactional index builds and key maintenance:
//
// - create index over a table with existing rows builds one entry per
//   non-NULL value of the indexed column, and the index survives reopen.
// - A unique index whose existing rows contain duplicates fails to build and
//   registers nothing (build-failure rollback).
// - Inserts maintain keys: a duplicate into a unique index violates the
//   constraint; a new value is added.
// - Updates maintain keys surgically: moving a value onto an occupied key
//   violates uniqueness; once the conflicting row is deleted, the update
//   succeeds.
// - Index builds are transactional: rollback removes the index, commit
//   persists it across reopen.
// - drop index removes the catalog entry and runtime enforcement.

func TestIndexBuild_OverExistingRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "idxbuild.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table users [ id: int64 primary_key, email: varchar ]`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [
		{ id: 1, email: "a@x" }, { id: 2, email: "b@x" }, { id: 3 }
	]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create unique index idx_email on users [ email ]`); err != nil {
		t.Fatalf("create unique index failed: %v", err)
	}

	users, err := db.provider.GetTable("users")
	if err != nil {
		t.Fatalf("users missing: %v", err)
	}
	tree, ok := users.IndexTrees["idx_email"]
	if !ok || tree == nil {
		t.Fatal("index tree not registered at runtime")
	}
	// Two non-NULL emails; the NULL row is excluded by index semantics.
	if got := tree.Count(); got != 2 {
		t.Fatalf("index holds %d entries, want 2 (NULL keys excluded)", got)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// The index survives reopen and still enforces uniqueness.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.Exec(ctx, `insert users [ { id: 4, email: "a@x" } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected unique violation after reopen, got %v", err)
	}

	// Equality filters on the indexed column resolve through the tree via the
	// planner's index-scan route.
	plan, err := db2.Query(ctx, `from users | filter email == "b@x"`)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	var ids []int64
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	_ = plan.Close()
	if len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("index-scan query returned %v, want [2]", ids)
	}
}

func TestIndexBuild_DuplicateBuildFails(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "idxdup.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(ctx, `create table users [ id: int64 primary_key, email: varchar ]`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, email: "dup@x" }, { id: 2, email: "dup@x" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	buildErr := `create unique index idx_email on users [ email ]`
	if _, err := db.Exec(ctx, buildErr); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected duplicate build to fail with constraint violation, got %v", err)
	}

	// Build-failure rollback: no index registered, no enforcement.
	users, err := db.provider.GetTable("users")
	if err != nil {
		t.Fatalf("users missing: %v", err)
	}
	if _, ok := users.IndexTrees["idx_email"]; ok {
		t.Fatal("failed build left a runtime index behind")
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 3, email: "dup@x" } ]`); err != nil {
		t.Fatalf("insert after failed build should not be constrained: %v", err)
	}
}

func TestIndexMaintenance_InsertAndUpdate(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "idxmaint.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(ctx, `create table users [ id: int64 primary_key, email: varchar ]`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, email: "a@x" }, { id: 2, email: "b@x" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create unique index idx_email on users [ email ]`); err != nil {
		t.Fatalf("create unique index failed: %v", err)
	}

	// Insert maintaining keys: duplicate violates, new value is added.
	if _, err := db.Exec(ctx, `insert users [ { id: 3, email: "a@x" } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected unique violation on duplicate insert, got %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 3, email: "c@x" } ]`); err != nil {
		t.Fatalf("insert of new key failed: %v", err)
	}

	// Update maintaining keys: moving onto an occupied key violates.
	upd := `from users | filter id == 3 | update { email: "b@x" }`
	if _, err := db.Exec(ctx, upd); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected unique violation on conflicting update, got %v", err)
	}
	// Delete frees the key; the same update now succeeds.
	if _, err := db.Exec(ctx, `from users | filter id == 2 | delete`); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if _, err := db.Exec(ctx, `from users | filter id == 3 | update { email: "b@x" }`); err != nil {
		t.Fatalf("update onto freed key failed: %v", err)
	}
}

func TestIndexBuild_Transactional(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "idxtx.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table users [ id: int64 primary_key, email: varchar ]`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, email: "a@x" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// Rolled-back build leaves no index.
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `create unique index idx_email on users [ email ]`); err != nil {
		t.Fatalf("create index in tx failed: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	users, _ := db.provider.GetTable("users")
	if _, ok := users.IndexTrees["idx_email"]; ok {
		t.Fatal("rolled-back index still registered at runtime")
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 2, email: "a@x" } ]`); err != nil {
		t.Fatalf("rolled-back index still enforcing: %v", err)
	}
	// Remove the duplicate so the committed unique build below can succeed.
	if _, err := db.Exec(ctx, `from users | filter id == 2 | delete`); err != nil {
		t.Fatalf("cleanup delete failed: %v", err)
	}

	// Committed build persists across reopen.
	tx2, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin 2 failed: %v", err)
	}
	if _, err := tx2.Exec(ctx, `create unique index idx_email on users [ email ]`); err != nil {
		t.Fatalf("create index in tx 2 failed: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.Exec(ctx, `insert users [ { id: 3, email: "a@x" } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("committed index not enforcing after reopen, got %v", err)
	}
}

// Multi-page index chain exercised through the engine's planner and DML.
// The rows live only in memory (the single-page heap caps durable rows below
// index-split territory), so this verifies chain integrity, cross-page
// uniqueness, and tree-backed equality lookups without reopen.

// The heap is a single 8KB slotted page per table: inserts beyond its
// capacity must fail loudly rather than silently dropping rows from durable
// storage while keeping them in memory.
func TestHeapPageFull_InsertFailsLoud(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "heapfull.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table big [ id: int64 primary_key, tag: varchar ]`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	inserted := 0
	for i := 1; i <= 5000; i++ {
		q := fmt.Sprintf(`insert big [ { id: %d, tag: "tag-%04d" } ]`, i, i)
		if _, err := db.Exec(ctx, q); err != nil {
			break // heap capacity reached: the failure must be loud
		}
		inserted++
	}
	if inserted == 0 || inserted >= 5000 {
		t.Fatalf("expected a heap capacity bound between 1 and 5000, got %d", inserted)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// Reopen: exactly the acknowledged rows exist — nothing silently lost.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	big, err := db2.provider.GetTable("big")
	if err != nil {
		t.Fatalf("big missing: %v", err)
	}
	if len(big.Rows) != inserted {
		t.Fatalf("durable rows %d != acknowledged inserts %d", len(big.Rows), inserted)
	}
}

// NOTE: an engine-level e2e forcing multi-page index chains is structurally
// impossible until the heap itself is multi-page: an index entry (key +
// RowID) is always smaller than the heap row containing that key, so the
// single-page heap fills before the index can split. Chain mechanics —
// calibrated splits, cross-page duplicates, deletes, flush/load round trip —
// are covered by the IndexTree unit tests.
func TestDropIndex_RemovesEnforcement(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "idxdrop.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table users [ id: int64 primary_key, email: varchar ]`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, email: "a@x" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create unique index idx_email on users [ email ]`); err != nil {
		t.Fatalf("create unique index failed: %v", err)
	}
	if _, err := db.Exec(ctx, `drop index idx_email`); err != nil {
		t.Fatalf("drop index failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.Exec(ctx, `insert users [ { id: 2, email: "a@x" } ]`); err != nil {
		t.Fatalf("dropped index still enforcing after reopen: %v", err)
	}
}
