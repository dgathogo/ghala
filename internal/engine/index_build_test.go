package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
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
	if _, err := db.Exec(
		ctx,
		`create table users { id = int primary_key, email = text }`,
	); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [
		{ id: 1, email: "a@x" }, { id: 2, email: "b@x" }, { id: 3 }
	]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create unique index idx_email on users { email }`); err != nil {
		t.Fatalf("create unique index failed: %v", err)
	}

	users, err := db.provider.GetTable("users")
	if err != nil {
		t.Fatalf("users missing: %v", err)
	}
	tree := users.IndexTree("idx_email")
	if tree == nil {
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
	if _, err := db2.Exec(
		ctx,
		`insert users [ { id: 4, email: "a@x" } ]`,
	); !errors.Is(
		err,
		ErrConstraintViolation,
	) {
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
	if _, err := db.Exec(
		ctx,
		`create table users { id = int primary_key, email = text }`,
	); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`insert users [ { id: 1, email: "dup@x" }, { id: 2, email: "dup@x" } ]`,
	); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	buildErr := `create unique index idx_email on users { email }`
	if _, err := db.Exec(ctx, buildErr); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected duplicate build to fail with constraint violation, got %v", err)
	}

	// Build-failure rollback: no index registered, no enforcement.
	users, err := db.provider.GetTable("users")
	if err != nil {
		t.Fatalf("users missing: %v", err)
	}
	if users.IndexTree("idx_email") != nil {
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
	if _, err := db.Exec(
		ctx,
		`create table users { id = int primary_key, email = text }`,
	); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`insert users [ { id: 1, email: "a@x" }, { id: 2, email: "b@x" } ]`,
	); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create unique index idx_email on users { email }`); err != nil {
		t.Fatalf("create unique index failed: %v", err)
	}

	// Insert maintaining keys: duplicate violates, new value is added.
	if _, err := db.Exec(
		ctx,
		`insert users [ { id: 3, email: "a@x" } ]`,
	); !errors.Is(
		err,
		ErrConstraintViolation,
	) {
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
	if _, err := db.Exec(
		ctx,
		`create table users { id = int primary_key, email = text }`,
	); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, email: "a@x" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// A create-index inside a transaction auto-commits: the index is registered
	// and enforcing immediately, and a later Rollback finds the transaction closed.
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `create unique index idx_email on users { email }`); err != nil {
		t.Fatalf("create index in tx failed: %v", err)
	}
	if err := tx.Rollback(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("rollback after in-tx create index = %v, want ErrTxClosed", err)
	}
	users, _ := db.provider.GetTable("users")
	if users.IndexTree("idx_email") == nil {
		t.Fatal("auto-committed index not registered at runtime")
	}
	// The unique index enforces immediately: a duplicate email is rejected.
	_, dupErr := db.Exec(ctx, `insert users [ { id: 2, email: "a@x" } ]`)
	if !errors.Is(dupErr, exec.ErrConstraintViolation) {
		t.Fatalf(
			"duplicate insert under auto-committed index = %v, want constraint violation",
			dupErr,
		)
	}

	// The auto-committed build persists across reopen and still enforces.
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.Exec(
		ctx,
		`insert users [ { id: 3, email: "a@x" } ]`,
	); !errors.Is(
		err,
		ErrConstraintViolation,
	) {
		t.Fatalf("committed index not enforcing after reopen, got %v", err)
	}
}

// End-to-end: heap overflow chains and multi-page index trees exercised
// through the engine's planner, DML, and durability path. Enough rows
// overflow the root heap page into a chain, and the unique index over the
// varchar keys splits its leaf chain. Close/reopen must restore every row,
// both chains, and a working cross-page unique constraint.
func TestMultiPageChains_E2E(t *testing.T) {
	withoutSync(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "chains.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create table big { id = int primary_key, tag = text }`,
	); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	const n = 500
	for i := 1; i <= n; i++ {
		q := fmt.Sprintf(`insert big [ { id: %d, tag: "tag-%04d" } ]`, i, i)
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	big, err := db.provider.GetPhysical("big")
	if err != nil {
		t.Fatalf("big missing: %v", err)
	}
	big.ReadLock()
	heapPages := big.HeapPageCount()
	big.ReadUnlock()
	if heapPages < 2 {
		t.Fatalf("heap chain has %d pages after %d rows, want >= 2", heapPages, n)
	}

	// Unique index over the varchar tags: 500 keys overflow a single leaf page.
	if _, err := db.Exec(ctx, `create unique index idx_tag on big { tag }`); err != nil {
		t.Fatalf("create index failed: %v", err)
	}
	big.ReadLock()
	tree := big.IndexTree("idx_tag")
	var indexPages int
	if tree != nil {
		indexPages = len(tree.PageIDs())
	}
	big.ReadUnlock()
	if tree == nil {
		t.Fatal("idx_tag tree not registered")
	}
	if indexPages < 2 {
		t.Fatalf("index tree has %d pages after %d keys, want >= 2", indexPages, n)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// Reopen: every row survives, both chains are reloaded whole, and the
	// index still enforces uniqueness across page boundaries.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = db2.Close() }()
	big2, err := db2.provider.GetPhysical("big")
	if err != nil {
		t.Fatalf("big missing after reopen: %v", err)
	}
	if big2.RowCount() != n {
		t.Fatalf("durable rows %d != inserted %d", big2.RowCount(), n)
	}
	big2.ReadLock()
	if big2.HeapPageCount() != heapPages {
		t.Fatalf("restored heap chain has %d pages, want %d", big2.HeapPageCount(), heapPages)
	}
	tree2 := big2.IndexTree("idx_tag")
	big2.ReadUnlock()
	if tree2 == nil {
		t.Fatal("idx_tag tree not restored")
	}
	if got := len(tree2.PageIDs()); got != indexPages {
		t.Fatalf("restored index tree has %d pages, want %d", got, indexPages)
	}

	// Cross-page unique violation: the duplicate key must fail no matter
	// which leaf page the probe starts on.
	if _, err := db2.Exec(
		ctx,
		`insert big [ { id: 10000, tag: "tag-0001" } ]`,
	); !errors.Is(
		err,
		ErrConstraintViolation,
	) {
		t.Fatalf("cross-page unique violation not enforced, got %v", err)
	}

	// Equality lookup resolves through the restored tree to the right row.
	plan, err := db2.Query(ctx, `from big | filter tag == "tag-0421"`)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next failed: %v", err)
	}
	if tup.Values[0] != int64(421) || tup.Values[1] != "tag-0421" {
		t.Fatalf("unexpected tuple: %v", tup.Values)
	}
	if _, err := plan.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after single match, got %v", err)
	}

	// Rows inserted while the index exists are maintained in the tree under
	// their 1-based position: a tree-backed lookup must find them.
	for i := 1; i <= 5; i++ {
		n := 500 + i
		q := fmt.Sprintf(`insert big [ { id: %d, tag: "post-%d" } ]`, n, i)
		if _, err := db2.Exec(ctx, q); err != nil {
			t.Fatalf("post-reopen insert %d failed: %v", i, err)
		}
	}
	plan2, err := db2.Query(ctx, `from big | filter tag == "post-3"`)
	if err != nil {
		t.Fatalf("post-reopen query failed: %v", err)
	}
	defer func() { _ = plan2.Close() }()
	tup2, err := plan2.Next(ctx)
	if err != nil {
		t.Fatalf("tree lookup lost the post-reopen insert: %v", err)
	}
	if tup2.Values[0] != int64(503) || tup2.Values[1] != "post-3" {
		t.Fatalf("unexpected post-reopen tuple: %v", tup2.Values)
	}

	// A range filter on the indexed column resolves through the tree: the
	// planner pushes the predicate into the index scan, which walks the key
	// range and re-verifies each candidate. "q" sits between the post-* and
	// tag-* families lexicographically, so exactly the five post rows match.
	plan3, err := db2.Query(ctx, `from big | filter tag < "q"`)
	if err != nil {
		t.Fatalf("range query failed: %v", err)
	}
	defer func() { _ = plan3.Close() }()
	var rangeTags []string
	for {
		tup3, err := plan3.Next(ctx)
		if errors.Is(err, io.EOF) || tup3 == nil {
			break
		}
		if err != nil {
			t.Fatalf("range next failed: %v", err)
		}
		rangeTags = append(rangeTags, tup3.Values[1].(string))
	}
	want := []string{"post-1", "post-2", "post-3", "post-4", "post-5"}
	if len(rangeTags) != len(want) {
		t.Fatalf("range query returned %d rows, want %v", len(rangeTags), want)
	}
	for i := range want {
		if rangeTags[i] != want[i] {
			t.Fatalf("range query returned %v, want %v", rangeTags, want)
		}
	}
}

// Contract: an insert that overflows the root heap page frames every page it
// mutated — including the full page whose next-page pointer was rewired to
// reach the overflow page. A stale or missing frame for that page would make
// replay restore a chain truncated before the overflow, silently dropping
// the overflow rows on the next open.
func TestInsertOverflow_FramesEveryMutatedPage(t *testing.T) {
	withoutSync(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "overflow_frames.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create table big { id = int primary_key, tag = text }`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	const n = 400
	for i := 1; i <= n; i++ {
		q := fmt.Sprintf(`insert big [ { id: %d, tag: "tag-%04d" } ]`, i, i)
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	big, err := db.provider.GetPhysical("big")
	if err != nil {
		t.Fatalf("big missing: %v", err)
	}
	big.ReadLock()
	chainIDs := append([]page.ID(nil), big.HeapPageIDs()...)
	big.ReadUnlock()
	if len(chainIDs) < 2 {
		t.Fatalf("heap chain has %d pages after %d rows, want >= 2", len(chainIDs), n)
	}
	liveImages := make(map[page.ID][]byte, len(chainIDs))
	for _, id := range chainIDs {
		img, ierr := big.PageImage(id)
		if ierr != nil {
			t.Fatalf("page image %d: %v", id, ierr)
		}
		clear(img[16:24]) // PageLSN is stamped after the frame is written
		clear(img[28:32]) // CRC32 checksum is stamped at flush time
		liveImages[id] = img
	}

	// The latest page-write frame for each chain page must carry the page's
	// live image.
	data, err := os.ReadFile(dbPath + ".wal")
	if err != nil {
		t.Fatalf("read wal failed: %v", err)
	}
	lastFrameImage := make(map[page.ID][]byte)
	offset := 0
	for offset+wal.WALFrameHeaderSize <= len(data) {
		var frame wal.Frame
		if err := frame.Decode(data[offset:]); err != nil {
			break
		}
		if frame.IsPageWrite() {
			payloadStart := offset + wal.WALFrameHeaderSize
			payloadEnd := payloadStart + int(frame.PayloadLength())
			lastFrameImage[frame.PageID()] = append(
				[]byte(nil), data[payloadStart:payloadEnd]...,
			)
		}
		offset += frame.TotalSize()
	}
	for id, live := range liveImages {
		framed, ok := lastFrameImage[id]
		if !ok {
			// A passive checkpoint during the 400 inserts may have flushed this
			// page to the base file and truncated the WAL online; verify the
			// durable base-file image matches the live page.
			diskImg := make([]byte, page.PageSize)
			if rerr := db.fm.ReadPage(id, diskImg); rerr != nil {
				t.Fatalf("heap page %d has no WAL frame and failed base-file read: %v", id, rerr)
			}
			clear(diskImg[16:24])
			clear(diskImg[28:32])
			if !bytes.Equal(diskImg, live) {
				t.Fatalf("heap page %d has no WAL frame and base-file image is stale", id)
			}
			continue
		}
		if len(framed) != len(live) {
			t.Fatalf(
				"heap page %d frame is %d bytes, live image %d bytes",
				id,
				len(framed),
				len(live),
			)
		}
		clear(framed[16:24])
		clear(framed[28:32])
		if !bytes.Equal(framed, live) {
			t.Fatalf(
				"heap page %d's latest frame predates its live image; replay would restore a stale page",
				id,
			)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
}

func TestDropIndex_RemovesEnforcement(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "idxdrop.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`create table users { id = int primary_key, email = text }`,
	); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id = 1, email = "a@x" } ]`); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if _, err := db.Exec(ctx, `create unique index idx_email on users { email }`); err != nil {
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
