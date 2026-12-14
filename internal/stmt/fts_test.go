package stmt_test

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/fts"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
)

func collectFTSRowKeys(t *testing.T, r pager.PageReader, manifestID page.ID, q string) []int64 {
	t.Helper()
	hits, err := ftsindex.Search(t.Context(), r, manifestID, q, ftsindex.SearchOptions{
		Mode: fts.ModeStrict,
	})
	if err != nil {
		t.Fatalf("ftsindex.Search(%q): %v", q, err)
	}
	out := make([]int64, len(hits))
	for i, hit := range hits {
		out[i] = hit.RowKey
	}
	return out
}

func TestFTSCreateBackfillDMLSavepointsAndDropPlaintextAndEncrypted(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "plaintext"
		if encrypted {
			name = "encrypted"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			popts := pager.Options{
				FS:             vfs.NewMemFS(),
				CacheSizeBytes: 4 * 1024 * 1024,
			}
			if encrypted {
				key := make([]byte, 32)
				if _, err := rand.Read(key); err != nil {
					t.Fatalf("rand.Read: %v", err)
				}
				popts.EncryptionKey = key
			}
			p, err := pager.Open(ctx, "fts.db", popts)
			if err != nil {
				t.Fatalf("pager.Open: %v", err)
			}
			defer func() { _ = p.Close() }()

			rtx, err := p.BeginRead()
			if err != nil {
				t.Fatalf("BeginRead: %v", err)
			}
			mgr, err := catalog.Load(ctx, rtx)
			_ = rtx.Close()
			if err != nil {
				t.Fatalf("catalog.Load: %v", err)
			}

			bigJazz := strings.Repeat("bebop sax ", 350) + "midnight"
			runScript := func(rw pager.PageReadWriter, wcat *catalog.WriteCatalog, src string) error {
				parsed, perr := prql.ParseStatements(src)
				if perr != nil {
					return perr
				}
				comp := prql.NewCompiler()
				sctx := &stmt.StmtContext{RW: rw, WCat: wcat}
				for _, ps := range parsed {
					irStmt, lerr := comp.Lower(ps, wcat.Current())
					if lerr != nil {
						return lerr
					}
					switch s := irStmt.(type) {
					case *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
						op, _, derr := stmt.ExecuteDML(ctx, sctx, s)
						if derr != nil {
							return derr
						}
						if op != nil {
							_ = op.Close()
						}
					default:
						if derr := stmt.ExecuteDDL(ctx, sctx, s); derr != nil {
							return derr
						}
					}
				}
				return nil
			}

			// 1. Create table and insert inline + TOAST + NULL rows BEFORE creating text indexes.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				wcat, err := mgr.BeginWrite(ctx, rw)
				if err != nil {
					return err
				}
				return runScript(rw, wcat, `
					create table articles {
						id = int primary_key,
						title = text,
						body = text,
						views = int default 0
					};
					insert articles [
						{ id = 1, title = "Go Concurrency", body = "channels and goroutines" },
						{ id = 2, title = "Jazz Radio", body = "`+bigJazz+`" },
						{ id = 3, title = null, body = null }
					];
				`)
			}); err != nil {
				t.Fatalf("seed rows: %v", err)
			}

			// 2. Create words & trigram text indexes; Verify both + test intra-WriteTx RYOW DML & savepoints.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				wcat, err := mgr.BeginWrite(ctx, rw)
				if err != nil {
					return err
				}
				if err := runScript(rw, wcat, `
					create text index idx_art_words on articles { title, body } tokenizer:words;
					create text index idx_art_tri on articles { title, body } tokenizer:trigram;
				`); err != nil {
					return err
				}
				tidxW, _, ok := wcat.Current().TextIndex("idx_art_words")
				if !ok {
					t.Fatal("missing idx_art_words")
				}
				tidxT, _, ok := wcat.Current().TextIndex("idx_art_tri")
				if !ok {
					t.Fatal("missing idx_art_tri")
				}

				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "midnight"); len(hits) != 1 || hits[0] != 2 {
					t.Fatalf("TOAST backfill hits = %v, want [2]", hits)
				}
				if _, _, err := ftsindex.Verify(ctx, rw, tidxW.RootPageID); err != nil {
					t.Fatalf("Verify idx_art_words after backfill: %v", err)
				}
				if _, _, err := ftsindex.Verify(ctx, rw, tidxT.RootPageID); err != nil {
					t.Fatalf("Verify idx_art_tri after backfill: %v", err)
				}

				// Trigram mandatory intersection on "orouti" matches row 1 ("goroutines").
				tris, accelerable, err := fts.ExtractMandatoryTrigrams("orouti", false)
				if err != nil || !accelerable {
					t.Fatalf("ExtractMandatoryTrigrams = (%v, %v, %v)", tris, accelerable, err)
				}
				cands, err := ftsindex.IntersectTrigrams(ctx, rw, tidxT.RootPageID, tris, ftsindex.TrigramOptions{})
				if err != nil || len(cands) != 1 || cands[0] != 1 {
					t.Fatalf("IntersectTrigrams = (%v, %v), want ([1], nil)", cands, err)
				}

				// Intra-WriteTx savepoint -> insert/update/delete -> verify RYOW -> rollback to savepoint!
				if err := rw.Savepoint(ctx, "sp_dml"); err != nil {
					return err
				}
				if err := wcat.Savepoint("sp_dml"); err != nil {
					return err
				}
				if err := runScript(rw, wcat, `
					insert articles [ { id = 4, title = "Rust Ownership", body = "borrow checker" } ];
					insert articles [ { id = 1, title = "Go Storage", body = "btree pages" } ] on conflict id do update { title = excluded.title, body = excluded.body };
					from articles | filter (id == 2) | delete;
				`); err != nil {
					return err
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "borrow"); len(hits) != 1 || hits[0] != 4 {
					t.Fatalf("RYOW insert hits = %v, want [4]", hits)
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "btree"); len(hits) != 1 || hits[0] != 1 {
					t.Fatalf("RYOW upsert new terms hits = %v, want [1]", hits)
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "channels"); len(hits) != 0 {
					t.Fatalf("RYOW upsert stale terms hits = %v, want []", hits)
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "midnight"); len(hits) != 0 {
					t.Fatalf("RYOW delete hits = %v, want []", hits)
				}

				// Rollback to savepoint restores pre-savepoint FTS index state completely!
				if err := wcat.RollbackTo("sp_dml"); err != nil {
					return err
				}
				if err := rw.RollbackTo(ctx, "sp_dml"); err != nil {
					return err
				}
				_ = wcat.ReleaseSavepoint("sp_dml")
				_ = rw.ReleaseSavepoint("sp_dml")

				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "borrow"); len(hits) != 0 {
					t.Fatalf("post-rollback insert hits = %v, want []", hits)
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "channels"); len(hits) != 1 || hits[0] != 1 {
					t.Fatalf("post-rollback original term hits = %v, want [1]", hits)
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "midnight"); len(hits) != 1 || hits[0] != 2 {
					t.Fatalf("post-rollback deleted row hits = %v, want [2]", hits)
				}

				// Apply a real non-text UPDATE (unchanged title/body) then real text UPDATE + DELETE.
				if err := runScript(rw, wcat, `
					from articles | filter (id == 1) | update { views = 99 };
					from articles | filter (id == 1) | update { body = "vectorized execution" };
					from articles | filter (id == 2) | delete;
				`); err != nil {
					return err
				}
				if _, _, err := ftsindex.Verify(ctx, rw, tidxW.RootPageID); err != nil {
					t.Fatalf("Verify after committed DML: %v", err)
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "vectorized"); len(hits) != 1 || hits[0] != 1 {
					t.Fatalf("updated term hits = %v, want [1]", hits)
				}
				if hits := collectFTSRowKeys(t, rw, tidxW.RootPageID, "midnight"); len(hits) != 0 {
					t.Fatalf("deleted term hits = %v, want []", hits)
				}

				// Drop one text index explicitly, then drop the table to free the second text index!
				freeBefore := rw.Superblock().FreeListHead
				if err := runScript(rw, wcat, `drop index idx_art_words;`); err != nil {
					return err
				}
				if _, _, stillExists := wcat.Current().TextIndex("idx_art_words"); stillExists {
					t.Fatal("expected dropped text index idx_art_words to be removed from catalog")
				}
				if rw.Superblock().FreeListHead == 0 && freeBefore == 0 {
					t.Fatal("expected drop index to link freed FTS pages into freelist")
				}
				if err := runScript(rw, wcat, `drop table articles;`); err != nil {
					return err
				}
				if _, _, stillExists := wcat.Current().TextIndex("idx_art_tri"); stillExists {
					t.Fatal("expected dropped table text index idx_art_tri to be removed from catalog")
				}
				return nil
			}); err != nil {
				t.Fatalf("FTS DDL/DML tx: %v", err)
			}
		})
	}
}

func TestFTSBackfillWorkMemAndDeleteFKOrderingAndBatchFlush(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "mem.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: 2 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	mgr, err := catalog.Load(ctx, rtx)
	_ = rtx.Close()
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}

	// Setup parent table (with FTS + mockable FK test) and multi-row backfill table.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		parsed, err := prql.ParseStatements(`
			create table parents { id = int primary_key, label = text };
			create table children {
				id = int primary_key,
				parent_id = int references parents(id) on delete restrict
			};
			insert parents [ { id = 1, label = "parent alpha" } ];
			insert children [ { id = 10, parent_id = 1 } ];

			create table corpus { id = int primary_key, body = text };
		`)
		if err != nil {
			return err
		}
		comp := prql.NewCompiler()
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat}
		for _, ps := range parsed {
			irStmt, lerr := comp.Lower(ps, wcat.Current())
			if lerr != nil {
				return lerr
			}
			switch s := irStmt.(type) {
			case *prql.InsertStmt:
				op, _, derr := stmt.ExecuteDML(ctx, sctx, s)
				if derr != nil {
					return derr
				}
				if op != nil {
					_ = op.Close()
				}
			default:
				if derr := stmt.ExecuteDDL(ctx, sctx, s); derr != nil {
					return derr
				}
			}
		}

		// Seed 40 corpus rows (~200 bytes each = ~8 KiB total).
		for i := 1; i <= 40; i++ {
			ins, lerr := comp.Lower(mustParseSingle(t,
				`insert corpus [ { id = `+itoa(i)+`, body = "`+strings.Repeat("word ", 35)+`tok_`+itoa(i)+`" } ]`,
			), wcat.Current())
			if lerr != nil {
				return lerr
			}
			if _, _, err := stmt.ExecuteDML(ctx, sctx, ins); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// 1. Delete blocked by RESTRICT must NOT invoke FTSHooks.OnDelete!
	recHooks := &recordingFTSHooks{}
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		comp := prql.NewCompiler()
		delIR, err := comp.Lower(mustParseSingle(t, `from parents | filter (id == 1) | delete`), wcat.Current())
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, FTSHooks: recHooks}
		_, _, derr := stmt.ExecuteDML(ctx, sctx, delIR)
		if !errors.Is(derr, stmt.ErrForeignKeyViolation) {
			t.Fatalf("delete err = %v, want ErrForeignKeyViolation", derr)
		}
		return nil
	}); err != nil {
		t.Fatalf("fk restrict check: %v", err)
	}
	if recHooks.deletes != 0 {
		t.Fatalf("RESTRICT-failed delete called FTSHooks.OnDelete %d times, want 0", recHooks.deletes)
	}

	// 2. Backfill under tight WorkMem (1500 B — smaller than full 40 rows ~8 KiB, larger than 1 row ~250 B)
	// MUST stream multi-batch flushes successfully!
	// Backfill under impossibly tight WorkMem (64 B — smaller than 1 doc) MUST fail with ErrMemoryLimitExceeded!
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		comp := prql.NewCompiler()
		idxIR, err := comp.Lower(mustParseSingle(t, `create text index idx_corpus on corpus { body }`), wcat.Current())
		if err != nil {
			return err
		}

		tooTight := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: exec.NewMemoryAccount(64, nil)}
		if err := stmt.ExecuteDDL(ctx, tooTight, idxIR); !errors.Is(err, exec.ErrMemoryLimitExceeded) {
			t.Fatalf("tiny WorkMem backfill err = %v, want ErrMemoryLimitExceeded", err)
		}

		smallBatch := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: exec.NewMemoryAccount(1500, nil)}
		if err := stmt.ExecuteDDL(ctx, smallBatch, idxIR); err != nil {
			t.Fatalf("multi-batch WorkMem backfill err = %v", err)
		}
		tidx, _, ok := wcat.Current().TextIndex("idx_corpus")
		if !ok {
			t.Fatal("idx_corpus not registered")
		}
		if _, _, err := ftsindex.Verify(ctx, rw, tidx.RootPageID); err != nil {
			t.Fatalf("Verify multi-batch index: %v", err)
		}
		if hits := collectFTSRowKeys(t, rw, tidx.RootPageID, "tok_37"); len(hits) != 1 || hits[0] != 37 {
			t.Fatalf("tok_37 hits = %v, want [37]", hits)
		}
		if smallBatch.Mem.Used() != 0 {
			t.Fatalf("WorkMem leaked %d bytes after CreateTextIndex", smallBatch.Mem.Used())
		}

		// DML delta buffer under tight WorkMem (200 B) across updating 40 rows must fail with ErrMemoryLimitExceeded!
		updIR, err := comp.Lower(
			mustParseSingle(t, `from corpus | update { body = "updated delta overflow test" }`),
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		dmlTight := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: exec.NewMemoryAccount(200, nil)}
		if _, _, err := stmt.ExecuteDML(ctx, dmlTight, updIR); !errors.Is(err, exec.ErrMemoryLimitExceeded) {
			t.Fatalf("DML delta WorkMem err = %v, want ErrMemoryLimitExceeded", err)
		}
		if dmlTight.Mem.Used() != 0 {
			t.Fatalf("WorkMem leaked %d bytes after aborted DML", dmlTight.Mem.Used())
		}
		return nil
	}); err != nil {
		t.Fatalf("WorkMem backfill/DML test: %v", err)
	}
}

type recordingFTSHooks struct {
	deletes int
}

func (r *recordingFTSHooks) OnInsert(context.Context, *catalog.TableDef, int64, []record.Value) error {
	return nil
}

func (r *recordingFTSHooks) OnUpdate(context.Context, *catalog.TableDef, int64, []record.Value, []record.Value) error {
	return nil
}

func (r *recordingFTSHooks) OnDelete(context.Context, *catalog.TableDef, int64, []record.Value) error {
	r.deletes++
	return nil
}

func (r *recordingFTSHooks) Flush(context.Context, pager.PageReadWriter) error {
	return nil
}

func (r *recordingFTSHooks) CreateTextIndex(
	context.Context,
	pager.PageReadWriter,
	*catalog.TableDef,
	*prql.CreateIndexStmt,
) (page.ID, error) {
	return 1, nil
}

func (r *recordingFTSHooks) DropTextIndex(context.Context, pager.PageReadWriter, *catalog.TextIndexDef) error {
	return nil
}

func mustParseSingle(t *testing.T, src string) prql.ParsedStatement {
	t.Helper()
	ps, err := prql.ParseStatements(src)
	if err != nil || len(ps) != 1 {
		t.Fatalf("ParseStatements(%q) = (%d, %v)", src, len(ps), err)
	}
	return ps[0]
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
