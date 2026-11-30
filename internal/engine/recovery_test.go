package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Contract tests for startup recovery and clean WAL truncation:
//
//   - A clean open captures the replayed state in the base file (automatic
//     checkpoint) and then truncates the WAL file to zero bytes, so the log
//     does not grow across sessions.
//   - The frame sequence continues across a cleared log: rows inserted after
//     a truncating open survive a close/reopen cycle. (A truncation that
//     reset the LSN watermark would make replay skip the new frames, since
//     replay only applies frames newer than a page's stamp.)
//   - Uncommitted frames (no commit mark) are dropped by replay and by the
//     truncation: a reopen sees committed rows only.
//   - A failed replay refuses the open and leaves the WAL file untouched —
//     truncation must never destroy the log a later good open needs.

func walSize(t *testing.T, dbPath string) int64 {
	t.Helper()
	fi, err := os.Stat(dbPath + ".wal")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		t.Fatalf("stat WAL: %v", err)
	}
	return fi.Size()
}

func queryIDs(t *testing.T, db *Database, ctx context.Context, table string) []int64 {
	t.Helper()
	plan, err := db.Query(ctx, "from "+table+" | select { id } | sort { id }")
	if err != nil {
		t.Fatalf("query %s: %v", table, err)
	}
	defer func() { _ = plan.Close() }()

	var ids []int64
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	return ids
}

func idsEqual(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestStartupTruncatesWALAfterCleanRecovery(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "truncate.zdb")
	ctx := t.Context()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}

	if walSize(t, dbPath) == 0 {
		t.Fatal("expected a non-empty WAL after session 1 (nothing to truncate yet)")
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	defer func() { _ = db2.Close() }()

	if got := walSize(t, dbPath); got != 0 {
		t.Fatalf("WAL size after clean recovery = %d, want 0", got)
	}
	if got := queryIDs(t, db2, ctx, "t"); !idsEqual(got, []int64{1}) {
		t.Fatalf("rows after recovery = %v, want [1]", got)
	}
}

func TestCommittedDataSurvivesClearedLogAcrossSessions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "continuity.zdb")
	ctx := t.Context()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}

	// Session 2 opens over a cleared log and inserts more rows. If the LSN
	// watermark reset with the log, these frames would carry stale-low LSNs
	// and replay after a crash would skip them.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	if _, err := db2.Exec(ctx, `insert t [ { id = 2 } ]`); err != nil {
		t.Fatalf("insert 2: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close 2: %v", err)
	}

	db3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 3: %v", err)
	}
	defer func() { _ = db3.Close() }()

	if got := queryIDs(t, db3, ctx, "t"); !idsEqual(got, []int64{1, 2}) {
		t.Fatalf("rows after cleared-log session = %v, want [1 2]", got)
	}
}

func TestUncommittedFramesDroppedByCleanRecovery(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "uncommitted.zdb")
	ctx := t.Context()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert committed: %v", err)
	}

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert t [ { id = 2 } ]`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}

	// Close with the transaction open: the shutdown checkpoint skips, so the
	// WAL retains the uncommitted frames without a commit mark.
	if err := db.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	defer func() { _ = db2.Close() }()

	if got := queryIDs(t, db2, ctx, "t"); !idsEqual(got, []int64{1}) {
		t.Fatalf("rows after recovery = %v, want [1] (uncommitted row must be dropped)", got)
	}
	if got := walSize(t, dbPath); got != 0 {
		t.Fatalf("WAL size after clean recovery = %d, want 0", got)
	}
}

func TestTruncationSkippedWhenReplayFails(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "replayfail.zdb")
	ctx := t.Context()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}

	sizeBefore := walSize(t, dbPath)
	if sizeBefore == 0 {
		t.Fatal("expected a non-empty WAL before the failed open")
	}

	orig := replayWAL
	replayWAL = func([]byte, storage.IO) (int, error) {
		return 0, errors.New("injected replay failure")
	}
	_, openErr := Open(dbPath)
	replayWAL = orig

	if openErr == nil {
		t.Fatal("open with failing replay must be refused")
	}
	if got := walSize(t, dbPath); got != sizeBefore {
		t.Fatalf("WAL size changed across the failed open: %d -> %d", sizeBefore, got)
	}
}

// Contract: a corrupt index tree refuses the open instead of silently dropping
// the index. An unenforced unique constraint is worse than a failed open.
func TestRecovery_RefusesCorruptIndexTree(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "corrupt_idx.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: 10 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(ctx, `create index idx_v on t { v }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	idx, ok := db.cat.GetIndexByName("idx_v")
	if !ok {
		t.Fatal("index not in catalog")
	}
	rootID := idx.RootPageID
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Overwrite the index root page with a valid heap page stamped with the
	// maximum LSN, so replay skips its WAL frame and LoadTree sees the wrong
	// page type.
	f, err := os.OpenFile(dbPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open base file: %v", err)
	}
	corrupt := page.NewSlottedPage(page.PageTypeHeap)
	corrupt.SetPageLSN(^uint64(0))
	off := int64(rootID) * int64(page.PageSize)
	if _, err := f.WriteAt(corrupt.Data(), off); err != nil {
		_ = f.Close()
		t.Fatalf("corrupt index page: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close base file: %v", err)
	}

	_, err = Open(dbPath)
	if err == nil {
		t.Fatal("Open succeeded with a corrupt index tree")
	}
	if !strings.Contains(err.Error(), "restore index") || !strings.Contains(err.Error(), "idx_v") {
		t.Fatalf("error does not name the corrupt index restore: %v", err)
	}
}

func TestRecovery_CrashPreservesWatermarkAboveOverflowPages(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "wm_overflow.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table docs { id = int primary_key, body = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint 1: %v", err)
	}

	bigA := strings.Repeat("overflow-a-", 900)
	if _, err := db.Exec(ctx, `insert docs [ { id = 1, body = $1 } ]`, bigA); err != nil {
		t.Fatalf("insert overflow 1: %v", err)
	}

	// Copy db + wal prior to close/checkpoint to simulate crash right after committing overflow page allocation.
	crashDB := filepath.Join(dir, "crashed.db")
	dbBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile db: %v", err)
	}
	if err := os.WriteFile(crashDB, dbBytes, 0o600); err != nil {
		t.Fatalf("WriteFile crashDB: %v", err)
	}
	walBytes, err := os.ReadFile(dbPath + ".wal")
	if err != nil {
		t.Fatalf("ReadFile wal: %v", err)
	}
	if err := os.WriteFile(crashDB+".wal", walBytes, 0o600); err != nil {
		t.Fatalf("WriteFile crashWAL: %v", err)
	}
	_ = db.Close()

	// Artificially rewind Header0.NextUserPageID in crashed.db to simulate a pre-overflow checkpoint watermark.
	f, err := os.OpenFile(crashDB, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("OpenFile crashDB: %v", err)
	}
	hdrBuf := make([]byte, page.PageSize)
	if _, err := f.ReadAt(hdrBuf, 0); err != nil {
		_ = f.Close()
		t.Fatalf("ReadAt hdr: %v", err)
	}
	var hdr storage.Header0
	if err := hdr.Decode(hdrBuf); err != nil {
		_ = f.Close()
		t.Fatalf("Decode hdr: %v", err)
	}
	hdr.NextUserPageID = uint32(storage.FirstUserPageID)
	if err := hdr.Encode(hdrBuf); err != nil {
		_ = f.Close()
		t.Fatalf("Encode hdr: %v", err)
	}
	if _, err := f.WriteAt(hdrBuf, 0); err != nil {
		_ = f.Close()
		t.Fatalf("WriteAt hdr: %v", err)
	}
	_ = f.Close()

	reopened, err := Open(crashDB)
	if err != nil {
		t.Fatalf("Open crashed: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	bigB := strings.Repeat("overflow-b-", 900)
	if _, err := reopened.Exec(ctx, `insert docs [ { id = 2, body = $1 } ]`, bigB); err != nil {
		t.Fatalf("insert overflow 2 after crash: %v", err)
	}
	if _, err := reopened.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity: %v", err)
	}
}

func TestRecovery_CrashAfterFreelistPopClearsStaleHeaderFreeListHead(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "freelist_crash.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, `
create table docs { id = int primary_key, body = text }
create table scratch { id = int primary_key }
`); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	if _, err := db.Exec(ctx, `drop table scratch`); err != nil {
		t.Fatalf("drop table scratch: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint 1: %v", err)
	}
	if len(db.freePages) == 0 {
		t.Fatal("expected reclaimed free page on freelist after dropping scratch + checkpoint")
	}

	// Capture Header0 before inserting overflow row (still has FreeListHead pointing at reclaimed page).
	if err := db.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	preCrashHdr := make([]byte, page.PageSize)
	origBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile db 1: %v", err)
	}
	copy(preCrashHdr, origBytes[:page.PageSize])

	// Reopen, pop the freelist page for an overflow doc, copy db+wal WITHOUT checkpointing/closing,
	// and overwrite copied Page 0 with preCrashHdr (stale FreeListHead).
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	big := strings.Repeat("popped-freelist-overflow-", 450)
	if _, err := db2.Exec(ctx, `insert docs [ { id = 1, body = $1 } ]`, big); err != nil {
		_ = db2.Close()
		t.Fatalf("insert overflow: %v", err)
	}

	crashDB := filepath.Join(dir, "crashed_freelist.db")
	curDBBytes, err := os.ReadFile(dbPath)
	if err != nil {
		_ = db2.Close()
		t.Fatalf("ReadFile db 2: %v", err)
	}
	copy(curDBBytes[:page.PageSize], preCrashHdr)
	if err := os.WriteFile(crashDB, curDBBytes, 0o600); err != nil {
		_ = db2.Close()
		t.Fatalf("WriteFile crashDB: %v", err)
	}
	curWALBytes, err := os.ReadFile(dbPath + ".wal")
	if err != nil {
		_ = db2.Close()
		t.Fatalf("ReadFile wal 2: %v", err)
	}
	if err := os.WriteFile(crashDB+".wal", curWALBytes, 0o600); err != nil {
		_ = db2.Close()
		t.Fatalf("WriteFile crashWAL: %v", err)
	}
	_ = db2.Close()

	reopened, err := Open(crashDB)
	if err != nil {
		t.Fatalf("Open crashed freelist db: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if _, err := reopened.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity after freelist pop crash: %v", err)
	}
}

func TestRecovery_CleanOpenSkipsCheckpointSync(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "clean_open.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, "create table t { id = int primary_key, v = text }"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id = 1, v = "a" } ]`); err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}

	// Perform recovery open + close so the WAL is cleared cleanly (no uncheckpointed log).
	dbRec, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open recovery: %v", err)
	}
	if err := dbRec.Close(); err != nil {
		t.Fatalf("Close recovery: %v", err)
	}

	var syncCalls atomic.Int64
	origSync := storage.SyncFile
	storage.SyncFile = func(f *os.File) error {
		syncCalls.Add(1)
		return origSync(f)
	}
	t.Cleanup(func() { storage.SyncFile = origSync })

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	if got := syncCalls.Load(); got != 0 {
		_ = db2.Close()
		t.Fatalf("clean reopen invoked storage.SyncFile %d times, want 0", got)
	}
	storage.SyncFile = origSync

	rows := collectQueryRows(t, db2, ctx, "from t | select { id, v }")
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][1] != "a" {
		_ = db2.Close()
		t.Fatalf("unexpected rows after clean reopen: %v", rows)
	}
	if _, err := db2.Exec(ctx, `insert t [ { id = 2, v = "b" } ]`); err != nil {
		_ = db2.Close()
		t.Fatalf("insert 2: %v", err)
	}
	if _, err := db2.VerifyIntegrity(); err != nil {
		_ = db2.Close()
		t.Fatalf("VerifyIntegrity: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}

	db3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open 3: %v", err)
	}
	defer func() { _ = db3.Close() }()
	rows3 := collectQueryRows(t, db3, ctx, "from t | sort { id } | select { id, v }")
	if len(rows3) != 2 || rows3[1][0] != int64(2) || rows3[1][1] != "b" {
		t.Fatalf("unexpected rows after post-clean write reopen: %v", rows3)
	}
}
