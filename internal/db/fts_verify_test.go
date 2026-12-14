package db_test

import (
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/db"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
)

func TestDB_DefaultFTSVerifyFileLifecyclePlaintextEncryptedAndCorrupt(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "plaintext"
		if encrypted {
			name = "encrypted"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fs := vfs.NewMemFS()
			var key []byte
			if encrypted {
				key = make([]byte, 32)
				if _, err := rand.Read(key); err != nil {
					t.Fatalf("rand.Read: %v", err)
				}
			}

			opts := db.Options{
				FS:            fs,
				EncryptionKey: key,
			}
			eng, err := db.Open(ctx, "docs.db", opts)
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}

			big := strings.Repeat("telemetry ", 400) + "sentinel"
			if _, err := eng.Exec(ctx, `
				create table docs { id = int primary_key, title = text, body = text };
				insert docs [ { id = 1, title = "Alpha", body = "`+big+`" } ];
				create text index idx_docs_w on docs { title, body } tokenizer:words;
				create text index idx_docs_t on docs { body } tokenizer:trigram;
			`); err != nil {
				_ = eng.Close()
				t.Fatalf("setup script: %v", err)
			}

			// Engine.Verify verifies FTS indexes automatically without manual verifier options.
			rep, err := eng.Verify(ctx, db.VerifyOptions{})
			if err != nil {
				_ = eng.Close()
				t.Fatalf("eng.Verify: %v", err)
			}
			if rep.VerifiedTextIndexes != 2 || rep.TextIndexPages < 2 {
				_ = eng.Close()
				t.Fatalf("unexpected VerifyReport: %+v", rep)
			}

			// Verify ReadTx.Verify and WriteTx.Verify also use the default verifier,
			// and test Savepoint/RollbackTo with FTS mutations.
			rtx, err := eng.BeginRead(ctx)
			if err != nil {
				_ = eng.Close()
				t.Fatalf("BeginRead: %v", err)
			}
			if _, err := rtx.Verify(ctx, db.VerifyOptions{}); err != nil {
				_ = rtx.Close()
				_ = eng.Close()
				t.Fatalf("rtx.Verify: %v", err)
			}
			_ = rtx.Close()

			wtx, err := eng.BeginWrite(ctx)
			if err != nil {
				_ = eng.Close()
				t.Fatalf("BeginWrite: %v", err)
			}
			if err := wtx.Savepoint(ctx, "sp1"); err != nil {
				_ = eng.Close()
				t.Fatalf("Savepoint: %v", err)
			}
			if _, err := wtx.Exec(ctx, `
				insert docs [ { id = 2, title = "Beta", body = "temporary vector" } ];
				from docs | filter (id == 1) | delete;
			`); err != nil {
				_ = wtx.Rollback()
				_ = eng.Close()
				t.Fatalf("wtx.Exec: %v", err)
			}
			if _, err := wtx.Verify(ctx, db.VerifyOptions{}); err != nil {
				_ = wtx.Rollback()
				_ = eng.Close()
				t.Fatalf("wtx.Verify: %v", err)
			}
			if err := wtx.RollbackTo(ctx, "sp1"); err != nil {
				_ = eng.Close()
				t.Fatalf("RollbackTo: %v", err)
			}
			if err := wtx.Commit(ctx); err != nil {
				_ = eng.Close()
				t.Fatalf("Commit: %v", err)
			}

			tidxW, _, hasTidx := eng.Catalog().TextIndex("idx_docs_w")
			if !hasTidx {
				_ = eng.Close()
				t.Fatal("missing idx_docs_w")
			}
			manifestPageID := tidxW.RootPageID

			if err := eng.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// Persistent VerifyFile validates all FTS pages automatically!
			fileRep, err := db.VerifyFile(ctx, "docs.db", opts)
			if err != nil {
				t.Fatalf("db.VerifyFile: %v", err)
			}
			if fileRep.VerifiedTextIndexes != 2 {
				t.Fatalf("VerifyFile VerifiedTextIndexes = %d, want 2", fileRep.VerifiedTextIndexes)
			}

			// Drop text index & table, verify 0 text index pages and 100% free accounting.
			eng2, err := db.Open(ctx, "docs.db", opts)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			if _, err := eng2.Exec(ctx, `drop index idx_docs_t; drop table docs;`); err != nil {
				_ = eng2.Close()
				t.Fatalf("drop: %v", err)
			}
			if err := eng2.Close(); err != nil {
				t.Fatalf("Close2: %v", err)
			}
			dropRep, err := db.VerifyFile(ctx, "docs.db", opts)
			if err != nil {
				t.Fatalf("VerifyFile after drop: %v", err)
			}
			if dropRep.VerifiedTextIndexes != 0 || dropRep.TextIndexPages != 0 || dropRep.FreePages == 0 {
				t.Fatalf("expected reclaimed pages and 0 text indexes, got %+v", dropRep)
			}

			// Corrupting an FTS manifest page in a fresh DB must make VerifyFile return db.ErrCorrupt!
			corruptOpts := db.Options{FS: vfs.NewMemFS(), EncryptionKey: key}
			eng3, err := db.Open(ctx, "corrupt.db", corruptOpts)
			if err != nil {
				t.Fatalf("Open corrupt.db: %v", err)
			}
			if _, err := eng3.Exec(ctx, `
				create table d { id = int primary_key, s = text };
				insert d [ { id = 1, s = "hello world" } ];
				create text index ix_d on d { s };
			`); err != nil {
				_ = eng3.Close()
				t.Fatalf("setup corrupt.db: %v", err)
			}
			ixD, _, _ := eng3.Catalog().TextIndex("ix_d")
			corruptPageID := ixD.RootPageID
			if _, err := eng3.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
				_ = eng3.Close()
				t.Fatalf("Checkpoint corrupt.db: %v", err)
			}
			if err := eng3.Close(); err != nil {
				t.Fatalf("Close3: %v", err)
			}
			f, err := corruptOpts.FS.Open("corrupt.db", vfs.OpenOptions{})
			if err != nil {
				t.Fatalf("FS.Open: %v", err)
			}
			off := int64(corruptPageID)*int64(page.PageSize) + int64(page.EnvelopeSize) + 12
			if _, err := f.WriteAt([]byte{0xFF, 0xEE, 0xDD, 0xCC}, off); err != nil {
				_ = f.Close()
				t.Fatalf("WriteAt corrupt: %v", err)
			}
			_ = f.Close()

			_ = manifestPageID
			if _, err := db.VerifyFile(ctx, "corrupt.db", corruptOpts); !errors.Is(err, db.ErrCorrupt) {
				t.Fatalf("corrupted FTS VerifyFile err = %v, want db.ErrCorrupt", err)
			}
		})
	}
}
