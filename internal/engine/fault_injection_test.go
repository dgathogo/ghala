package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func TestEngine_FaultInjection_StorageAndWAL(t *testing.T) {
	t.Run("header0_bit_flip_returns_checksum_mismatch", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "bad_h0.zdb")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open 1: %v", err)
		}
		if _, err := db.Exec(context.Background(), `create table t { id = int primary_key }`); err != nil {
			t.Fatalf("create table: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close 1: %v", err)
		}

		f, err := os.OpenFile(dbPath, os.O_RDWR, 0o600)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		var b [1]byte
		if _, err := f.ReadAt(b[:], 28); err != nil {
			_ = f.Close()
			t.Fatalf("ReadAt: %v", err)
		}
		b[0] ^= 0x01 // flip bit inside Header0 CheckpointLSN
		if _, err := f.WriteAt(b[:], 28); err != nil {
			_ = f.Close()
			t.Fatalf("WriteAt: %v", err)
		}
		_ = f.Close()

		if _, err := Open(dbPath); !errors.Is(err, storage.ErrChecksumMismatch) {
			t.Fatalf("Open with corrupt Header0 err = %v, want ErrChecksumMismatch", err)
		}
	})

	t.Run("user_heap_page_bit_flip_returns_checksum_mismatch", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "bad_heap.zdb")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open 1: %v", err)
		}
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table items { id = int primary_key, name = text }
insert items [ { id = 1, name = "alpha" } ]
`); err != nil {
			t.Fatalf("setup: %v", err)
		}
		tbl, err := db.provider.GetPhysical("items")
		if err != nil {
			t.Fatalf("GetPhysical: %v", err)
		}
		rootID := tbl.RootPageID()
		db.maybeCheckpointSweep(true)
		if err := db.Close(); err != nil {
			t.Fatalf("Close 1: %v", err)
		}

		// Flip a bit near the end of the checkpointed heap page on disk.
		f, err := os.OpenFile(dbPath, os.O_RDWR, 0o600)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		off := int64(rootID)*page.PageSize + page.PageSize - 4
		var b [1]byte
		if _, err := f.ReadAt(b[:], off); err != nil {
			_ = f.Close()
			t.Fatalf("ReadAt: %v", err)
		}
		b[0] ^= 0x08
		if _, err := f.WriteAt(b[:], off); err != nil {
			_ = f.Close()
			t.Fatalf("WriteAt: %v", err)
		}
		_ = f.Close()

		// Buffer pool CRC32 check rejects the corrupted heap page on RestoreChain during Open.
		if _, err := Open(dbPath); !errors.Is(err, page.ErrChecksumMismatch) {
			t.Fatalf("Open corrupt heap page err = %v, want ErrChecksumMismatch", err)
		}
	})

	t.Run("wal_bit_flip_and_torn_tail_preserve_prior_overflow_index_fts_commits", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "wal_torn_tail.zdb")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open 1: %v", err)
		}
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table docs { id = int primary_key, code = text, body = text }
create unique index idx_docs_code on docs { code }
create text index idx_docs_fts on docs { body }
`); err != nil {
			t.Fatalf("DDL: %v", err)
		}
		if err := db.forcedCheckpoint(); err != nil {
			t.Fatalf("checkpoint: %v", err)
		}

		// Transaction 1 (must survive): overflow + unique index + FTS index.
		big := strings.Repeat("jazz-overflow-payload-", 450)
		if _, err := db.Exec(ctx, `insert docs [ { id = 1, code = "A1", body = $1 } ]`, big); err != nil {
			t.Fatalf("insert tx 1: %v", err)
		}
		walBeforeTx2, err := os.ReadFile(dbPath + ".wal")
		if err != nil {
			t.Fatalf("read wal after tx1: %v", err)
		}

		// Transaction 2 (we will corrupt a bit / tear inside its WAL frames).
		if _, err := db.Exec(ctx, `insert docs [ { id = 2, code = "B2", body = "rock radio" } ]`); err != nil {
			t.Fatalf("insert tx 2: %v", err)
		}
		walAfterTx2, err := os.ReadFile(dbPath + ".wal")
		if err != nil {
			t.Fatalf("read wal after tx2: %v", err)
		}
		if len(walAfterTx2) <= len(walBeforeTx2)+wal.WALFrameHeaderSize {
			t.Fatalf("expected tx2 WAL growth (%d <= %d)", len(walAfterTx2), len(walBeforeTx2))
		}

		// Snapshot base file before Close (without running final checkpoint) alongside corrupted WAL.
		dbBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("read db: %v", err)
		}
		_ = db.Close()

		corruptPath := filepath.Join(t.TempDir(), "recover_corrupt_wal.zdb")
		if err := os.WriteFile(corruptPath, dbBytes, 0o600); err != nil {
			t.Fatalf("write corruptPath: %v", err)
		}
		// Bit-flip inside tx2's first frame AND tear final trailing bytes.
		tornWAL := make([]byte, len(walAfterTx2)-7)
		copy(tornWAL, walAfterTx2)
		tornWAL[len(walBeforeTx2)+10] ^= 0x10
		if err := os.WriteFile(corruptPath+".wal", tornWAL, 0o600); err != nil {
			t.Fatalf("write corrupt wal: %v", err)
		}

		reopened, err := Open(corruptPath)
		if err != nil {
			t.Fatalf("Open with corrupted/torn tx2 WAL: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if _, err := reopened.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity: %v", err)
		}
		ids := queryIDs(t, reopened, ctx, "docs")
		if len(ids) != 1 || ids[0] != 1 {
			t.Fatalf("recovered doc ids = %v, want [1] (tx1 kept, corrupt tx2 dropped)", ids)
		}
		// Database remains writable after recovery.
		if _, err := reopened.Exec(ctx, `insert docs [ { id = 3, code = "C3", body = "smooth jazz" } ]`); err != nil {
			t.Fatalf("insert after recovery: %v", err)
		}
		if _, err := reopened.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity after follow-up write: %v", err)
		}
	})

	t.Run("power_loss_sync_failure_and_pre_mark_commit_failure_leave_db_healthy", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "sync_fault.zdb")
		db, err := GetOrCreateWithOptions(dbPath, Options{Durability: DurabilityPowerLoss})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = db.Close() }()

		ctx := context.Background()
		if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
			t.Fatalf("create table: %v", err)
		}

		// 1. Pre-mark WAL commit failure rolls back cleanly and releases the write gate.
		origMark := writeCommitMark
		writeCommitMark = func(*wal.Writer, uint32) (uint64, error) { return 0, syscall.ENOSPC }
		tx1, err := db.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx 1: %v", err)
		}
		if _, err := tx1.Exec(ctx, `insert t [ { id = 1 } ]`); err != nil {
			t.Fatalf("insert 1: %v", err)
		}
		cerr := tx1.Commit()
		writeCommitMark = origMark
		if !errors.Is(cerr, syscall.ENOSPC) {
			t.Fatalf("pre-mark Commit err = %v, want ENOSPC", cerr)
		}
		if ids := queryIDs(t, db, ctx, "t"); len(ids) != 0 {
			t.Fatalf("ids after pre-mark rollback = %v, want []", ids)
		}
		if _, err := db.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity after pre-mark failure: %v", err)
		}

		// 2. Post-mark fsync EIO under power-loss returns error, releases write gate, and subsequent commits succeed.
		var failNextWALSync atomic.Bool
		failNextWALSync.Store(true)
		origSync := storage.SyncFile
		storage.SyncFile = func(f *os.File) error {
			if strings.HasSuffix(f.Name(), ".wal") && failNextWALSync.Swap(false) {
				return syscall.EIO
			}
			return origSync(f)
		}
		defer func() { storage.SyncFile = origSync }()

		tx2, err := db.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx 2: %v", err)
		}
		if _, err := tx2.Exec(ctx, `insert t [ { id = 2 } ]`); err != nil {
			t.Fatalf("insert 2: %v", err)
		}
		if err := tx2.Commit(); !errors.Is(err, syscall.EIO) {
			t.Fatalf("post-mark fsync Commit err = %v, want EIO", err)
		}
		if _, err := db.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity after fsync EIO: %v", err)
		}

		// Subsequent commit succeeds cleanly with SyncFile restored.
		if _, err := db.Exec(ctx, `insert t [ { id = 3 } ]`); err != nil {
			t.Fatalf("follow-up insert 3: %v", err)
		}
		if _, err := db.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity final: %v", err)
		}
	})
}
