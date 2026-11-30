package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func populateVerifyFixture(t *testing.T, db *Database) {
	t.Helper()
	ctx := context.Background()
	ddl := `
create table parents { id = int primary_key, name = text }
create table children {
  id = int primary_key,
  parent_id = int references parents (id) on delete cascade,
  code = text,
  tag = text,
  body = text
}
create unique index idx_children_code on children { code }
create index idx_children_comp on children { code, tag }
create text index idx_children_fts on children { body }
create table scratch_drop { id = int primary_key }
`
	if _, err := db.Exec(ctx, ddl); err != nil {
		t.Fatalf("DDL: %v", err)
	}
	if _, err := db.Exec(ctx, `insert parents [ { id = 1, name = "p1" }, { id = 2, name = "p2" } ]`); err != nil {
		t.Fatalf("insert parents: %v", err)
	}
	big := strings.Repeat("overflow-payload-chunk-", 450)
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `
insert children [
  { id = 10, parent_id = 1, code = "US", tag = "jazz", body = "cool jazz station" },
  { id = 11, parent_id = 1, code = "", tag = null, body = "ambient station" },
  { id = 12, parent_id = 2, code = null, tag = "rock", body = $1 },
  { id = 13, parent_id = null, code = "GB", tag = "pop", body = "indie pop" }
]
`, big); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert children: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit children: %v", err)
	}
	if _, err := db.Exec(ctx, `drop table scratch_drop`); err != nil {
		t.Fatalf("drop table scratch_drop: %v", err)
	}
	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("forcedCheckpoint: %v", err)
	}
}

func TestDatabase_VerifyIntegrity_AndReplayIdempotency(t *testing.T) {
	t.Run("file_backed_clean_and_idempotent", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "verify.db")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		populateVerifyFixture(t, db)

		rep, err := db.VerifyIntegrity()
		if err != nil {
			t.Fatalf("VerifyIntegrity: %v", err)
		}
		if rep.TablesChecked < 2 || rep.IndexesChecked < 3 || rep.ForeignKeysChecked < 1 || rep.UnaccountedPages != 0 {
			t.Fatalf("unexpected IntegrityReport: %+v", rep)
		}

		// Write an uncheckpointed transaction, leave WAL populated, then verify idempotency.
		ctx := context.Background()
		if _, err := db.Exec(
			ctx,
			`insert children [ { id = 14, parent_id = 2, code = "FR", tag = "electro", body = "french electro" } ]`,
		); err != nil {
			t.Fatalf("insert uncheckpointed: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if err := VerifyWALReplayIdempotency(dbPath); err != nil {
			t.Fatalf("VerifyWALReplayIdempotency: %v", err)
		}
	})

	t.Run("memory_mode_clean", func(t *testing.T) {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open memory: %v", err)
		}
		defer func() { _ = db.Close() }()
		populateVerifyFixture(t, db)

		if _, err := db.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity memory: %v", err)
		}
	})

	t.Run("closed_database_returns_err", func(t *testing.T) {
		db, err := Open(filepath.Join(t.TempDir(), "closed.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := db.VerifyIntegrity(); !errors.Is(err, ErrDatabaseClosed) {
			t.Fatalf("VerifyIntegrity closed err = %v, want ErrDatabaseClosed", err)
		}
	})

	t.Run("empty_table_and_index_clean_across_checkpoint_and_reopen", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "empty_tbl.db")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		ctx := context.Background()
		if _, err := db.Exec(ctx, `
create table empty_t { id = int primary_key, tag = text }
create index idx_empty_tag on empty_t { tag }
`); err != nil {
			t.Fatalf("create empty table + index: %v", err)
		}
		if _, err := db.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity before checkpoint: %v", err)
		}
		if err := db.runForcedCheckpoint(); err != nil {
			t.Fatalf("runForcedCheckpoint: %v", err)
		}
		if _, err := db.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity after checkpoint: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		reopened, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()
		if _, err := reopened.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity after reopen: %v", err)
		}
	})
}

func TestDatabase_VerifyIntegrity_DetectsFaults(t *testing.T) {
	t.Run("corrupted_heap_page_checksum", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "bad_crc.db")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = db.Close() }()
		populateVerifyFixture(t, db)

		tbl, err := db.provider.GetPhysical("parents")
		if err != nil {
			t.Fatalf("GetPhysical: %v", err)
		}
		hid := page.ID(tbl.RootPageID())
		f, err := db.pool.FetchPage(hid)
		if err != nil {
			t.Fatalf("FetchPage: %v", err)
		}
		sp, err := page.WrapSlottedPage(f.Data())
		if err != nil {
			_ = db.pool.UnpinPage(hid, false)
			t.Fatalf("WrapSlottedPage: %v", err)
		}
		sp.StampChecksum()
		f.Data()[page.PageSize-1] ^= 0x01 // flip bit after stamping CRC
		_ = db.pool.UnpinPage(hid, false)

		if _, err := db.VerifyIntegrity(); !errors.Is(err, ErrIntegrityViolation) {
			t.Fatalf("VerifyIntegrity err = %v, want ErrIntegrityViolation", err)
		}
	})

	t.Run("missing_index_entry", func(t *testing.T) {
		db, err := Open(filepath.Join(t.TempDir(), "bad_idx.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = db.Close() }()
		populateVerifyFixture(t, db)

		tbl, err := db.provider.GetPhysical("children")
		if err != nil {
			t.Fatalf("GetPhysical: %v", err)
		}
		if err := tbl.IndexTree("idx_children_code").Clear(); err != nil {
			t.Fatalf("Clear index: %v", err)
		}

		if _, err := db.VerifyIntegrity(); !errors.Is(err, ErrIntegrityViolation) {
			t.Fatalf("VerifyIntegrity err = %v, want ErrIntegrityViolation", err)
		}
	})

	t.Run("dangling_foreign_key_reference", func(t *testing.T) {
		db, err := Open(filepath.Join(t.TempDir(), "bad_fk.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = db.Close() }()
		populateVerifyFixture(t, db)

		// Bypass engine FK checks by inserting directly into child table.
		tbl, err := db.provider.GetPhysical("children")
		if err != nil {
			t.Fatalf("GetPhysical: %v", err)
		}
		if _, _, _, err := tbl.InsertRows(
			[][]any{{int64(99), int64(99999), "ZZ", "bad", "orphan fk row"}},
			db.cat,
		); err != nil {
			t.Fatalf("InsertRows: %v", err)
		}

		if _, err := db.VerifyIntegrity(); !errors.Is(err, ErrIntegrityViolation) {
			t.Fatalf("VerifyIntegrity err = %v, want ErrIntegrityViolation", err)
		}
	})

	t.Run("unaccounted_page_on_disk", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "unaccounted.db")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = db.Close() }()
		populateVerifyFixture(t, db)

		pg := page.NewSlottedPage(page.PageTypeHeap)
		pg.StampChecksum()
		extraID, err := db.fm.PageCount()
		if err != nil {
			t.Fatalf("PageCount: %v", err)
		}
		if err := db.fm.WritePage(extraID, pg.Data()); err != nil {
			t.Fatalf("WritePage: %v", err)
		}

		if _, err := db.VerifyIntegrity(); !errors.Is(err, ErrIntegrityViolation) {
			t.Fatalf("VerifyIntegrity err = %v, want ErrIntegrityViolation", err)
		}
	})
}
