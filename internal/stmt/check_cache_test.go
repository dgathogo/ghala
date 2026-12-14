package stmt

import (
	"errors"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func TestCheckCacheReuseAndDDLInvalidation(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "check_cache.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: 2 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	mgr, err := catalog.Load(ctx, rtx)
	_ = rtx.Close()
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	var cache CheckCache

	execDDL := func(src string) {
		t.Helper()
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			parsed, err := prql.ParseStatements(src)
			if err != nil {
				return err
			}
			comp := prql.NewCompiler()
			irStmt, err := comp.Lower(parsed[0], wcat.Current())
			if err != nil {
				return err
			}
			sctx := &StmtContext{RW: rw, WCat: wcat, Now: time.Unix(0, 0).UTC(), Checks: &cache}
			if err := ExecuteDDL(ctx, sctx, irStmt); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("DDL %q: %v", src, err)
		}
	}

	execDDL(`create table plain { id = int primary_key, name = text }`)
	execDDL(`create table checked { id = int primary_key, qty = int check (qty > 0) }`)

	// Tables without CHECK constraints take a zero-alloc fast path in getTableChecksCached.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		cat := wcat.Current()
		tbl, _ := cat.Table("plain")
		allocs := testing.AllocsPerRun(50, func() {
			compiled, err := getTableChecksCached(cat, tbl, &cache)
			if err != nil || len(compiled.checks) != 0 {
				t.Fatalf("plain checks = (%d, %v)", len(compiled.checks), err)
			}
		})
		if allocs != 0 {
			t.Fatalf("plain table check lookup allocs = %.1f, want 0", allocs)
		}
		return nil
	}); err != nil {
		t.Fatalf("Update plain check: %v", err)
	}

	// Table with CHECK compiles once into cache, reuses across calls, enforces 3VL,
	// and invalidates when DDL changes the table definition.
	var firstEval *eval.ExprEvaluator
	runDML := func(src string, wantErr error) {
		t.Helper()
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			cat := wcat.Current()
			parsed, err := prql.ParseStatements(src)
			if err != nil {
				return err
			}
			comp := prql.NewCompiler()
			lowered, err := comp.Lower(parsed[0], cat)
			if err != nil {
				return err
			}
			sctx := &StmtContext{RW: rw, WCat: wcat, Now: time.Unix(0, 0).UTC(), Checks: &cache}
			op, _, err := ExecuteDML(ctx, sctx, lowered)
			if op != nil {
				_ = op.Close()
			}
			if err != nil {
				return err
			}
			return nil
		})
		if wantErr != nil {
			if !errors.Is(err, wantErr) {
				t.Fatalf("DML %q err = %v, want %v", src, err, wantErr)
			}
			return
		}
		if err != nil {
			t.Fatalf("DML %q: %v", src, err)
		}
	}

	// Null passes 3VL CHECK; qty=0 fails with ErrCheckViolation; qty=5 passes.
	runDML(`insert checked [{id = 1, qty = null}]`, nil)
	runDML(`insert checked [{id = 2, qty = 0}]`, ErrCheckViolation)
	runDML(`insert checked [{id = 3, qty = 5}]`, nil)

	_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, _ := mgr.BeginWrite(ctx, rw)
		cat := wcat.Current()
		tbl, _ := cat.Table("checked")
		c1, err := getTableChecksCached(cat, tbl, &cache)
		if err != nil || len(c1.checks) != 1 || c1.checks[0].eval == nil {
			t.Fatalf("c1 = %+v, err=%v", c1, err)
		}
		firstEval = c1.checks[0].eval
		c2, err := getTableChecksCached(cat, tbl, &cache)
		if err != nil || c2.checks[0].eval != firstEval {
			t.Fatalf("expected cached evaluator reuse on same snapshot")
		}
		return nil
	})

	// Alter table to add another CHECK; cache must recompile on new TableDef/Catalog.
	execDDL(`alter table checked add price = int check (price >= 10)`)
	runDML(`insert checked [{id = 4, qty = 5, price = 5}]`, ErrCheckViolation)
	runDML(`insert checked [{id = 5, qty = 5, price = 12}]`, nil)

	_ = p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, _ := mgr.BeginWrite(ctx, rw)
		cat := wcat.Current()
		tbl, _ := cat.Table("checked")
		c3, err := getTableChecksCached(cat, tbl, &cache)
		if err != nil || len(c3.checks) != 2 || c3.checks[0].eval == firstEval {
			t.Fatalf("expected cache invalidation after ALTER TABLE")
		}
		_ = record.NullValue()
		return nil
	})

	// Savepoint rollback across DDL + Drop/Rename + AutoIncrement sequence updates
	// must never serve stale CHECK evaluators.
	errAbort := errors.New("abort_tx")
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		if err := rw.Savepoint(ctx, "sp_ddl"); err != nil {
			return err
		}
		if err := wcat.Savepoint("sp_ddl"); err != nil {
			return err
		}
		parsed, err := prql.ParseStatements(`alter table checked add bonus = int check (bonus > 100)`)
		if err != nil {
			return err
		}
		irStmt, err := prql.NewCompiler().Lower(parsed[0], wcat.Current())
		if err != nil {
			return err
		}
		sctx := &StmtContext{RW: rw, WCat: wcat, Now: time.Unix(0, 0).UTC(), Checks: &cache}
		if err := ExecuteDDL(ctx, sctx, irStmt); err != nil {
			return err
		}
		tblAfterAlter, _ := wcat.Current().Table("checked")
		cAlter, err := getTableChecksCached(wcat.Current(), tblAfterAlter, &cache)
		if err != nil || len(cAlter.checks) != 3 {
			t.Fatalf("after alter checks = (%d, %v), want 3", len(cAlter.checks), err)
		}
		if err := wcat.RollbackTo("sp_ddl"); err != nil {
			return err
		}
		if err := rw.RollbackTo(ctx, "sp_ddl"); err != nil {
			return err
		}
		_ = wcat.ReleaseSavepoint("sp_ddl")
		_ = rw.ReleaseSavepoint("sp_ddl")

		tblRestored, _ := wcat.Current().Table("checked")
		cRestored, err := getTableChecksCached(wcat.Current(), tblRestored, &cache)
		if err != nil || len(cRestored.checks) != 2 {
			t.Fatalf("after RollbackTo checks = (%d, %v), want 2", len(cRestored.checks), err)
		}
		return errAbort
	}); !errors.Is(err, errAbort) {
		t.Fatalf("savepoint rollback test err = %v", err)
	}

	// Rename/Drop column invalidates checks, and AutoIncrement sequence updates preserve validity.
	execDDL(
		`create table seq_checked { ` +
			`id = int primary_key autoincrement, ` +
			`qty = int check (qty > 0), ` +
			`extra = int check (extra >= 0) }`,
	)
	runDML(`insert seq_checked [{qty = 1, extra = 0}]`, nil)
	runDML(`insert seq_checked [{qty = -1, extra = 0}]`, ErrCheckViolation)
	execDDL(`alter table seq_checked drop column extra`)
	runDML(`insert seq_checked [{qty = 2}]`, nil)
	execDDL(`alter table seq_checked rename column qty to amount`)
	runDML(`insert seq_checked [{amount = 0}]`, ErrCheckViolation)
	runDML(`insert seq_checked [{amount = 3}]`, nil)

	// Concurrent readers/compilers sharing one CheckCache stay race-free.
	rtx2, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead 2: %v", err)
	}
	catSnap, err := mgr.CatalogForReadTx(ctx, rtx2)
	_ = rtx2.Close()
	if err != nil {
		t.Fatalf("CatalogForReadTx: %v", err)
	}
	tblSeq, _ := catSnap.Table("seq_checked")
	tblChk, _ := catSnap.Table("checked")

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 40 {
				targetTbl := tblChk
				if (g+i)%2 == 1 {
					targetTbl = tblSeq
				}
				c, err := getTableChecksCached(catSnap, targetTbl, &cache)
				if err != nil || len(c.checks) == 0 {
					t.Errorf(
						"concurrent getTableChecksCached(%s): err=%v len=%d",
						targetTbl.Name, err, len(c.checks),
					)
					return
				}
			}
		})
	}
	wg.Wait()
}
