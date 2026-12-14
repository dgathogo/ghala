package stmt_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
)

type stmtFolder struct{}

func (stmtFolder) FoldConst(expr prql.Expr) (record.Value, bool, error) {
	return exec.FoldConstant(expr)
}

type harness struct {
	t   *testing.T
	p   *pager.Pager
	mgr *catalog.Manager
	now time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := t.Context()
	p, err := pager.Open(ctx, "stmt.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: 4 * 1024 * 1024,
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
	return &harness{
		t:   t,
		p:   p,
		mgr: mgr,
		now: time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC),
	}
}

func (h *harness) execScript(src string, opts ...func(*stmt.StmtContext)) ([]stmt.ExecResult, [][][]record.Value) {
	h.t.Helper()
	var results []stmt.ExecResult
	var rowsList [][][]record.Value
	err := h.p.Update(h.t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(h.t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{
			RW:   rw,
			WCat: wcat,
			Now:  h.now,
		}
		for _, fn := range opts {
			fn(sctx)
		}
		parsed, err := prql.ParseStatements(src)
		if err != nil {
			return err
		}
		compiler := prql.NewCompiler()
		for _, ps := range parsed {
			irStmt, err := compiler.Lower(ps, wcat.Current())
			if err != nil {
				return err
			}
			switch s := irStmt.(type) {
			case *prql.LetStmt:
			case *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
				op, res, err := stmt.ExecuteDML(h.t.Context(), sctx, s)
				if err != nil {
					return err
				}
				results = append(results, res)
				if op != nil {
					rows, err := drainOp(h.t.Context(), op)
					if err != nil {
						return err
					}
					rowsList = append(rowsList, rows)
				}
			default:
				if err := stmt.ExecuteDDL(h.t.Context(), sctx, s); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("execScript(%q): %v", src, err)
	}
	return results, rowsList
}

func (h *harness) query(src string, params ...record.Value) [][]record.Value {
	h.t.Helper()
	ctx := h.t.Context()
	rtx, err := h.p.BeginRead()
	if err != nil {
		h.t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	cat, err := h.mgr.CatalogForReadTx(ctx, rtx)
	if err != nil {
		h.t.Fatalf("CatalogForReadTx: %v", err)
	}
	return h.queryWithReader(ctx, rtx, cat, src, params...)
}

func (h *harness) queryWithReader(
	ctx context.Context,
	r pager.PageReader,
	cat *catalog.Catalog,
	src string,
	params ...record.Value,
) [][]record.Value {
	h.t.Helper()
	pl, err := prql.CompileQuery(src, cat)
	if err != nil {
		h.t.Fatalf("CompileQuery(%q): %v", src, err)
	}
	phys, err := plan.OptimizeQuery(pl, plan.OptimizeOptions{Catalog: cat, Folder: stmtFolder{}})
	if err != nil {
		h.t.Fatalf("OptimizeQuery(%q): %v", src, err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		h.t.Fatalf("exec.Build(%q): %v", src, err)
	}
	op, err := cp.NewExecution(&exec.ExecContext{
		PageReader: r,
		Catalog:    cat,
		Params:     params,
		Now:        h.now,
	})
	if err != nil {
		h.t.Fatalf("NewExecution(%q): %v", src, err)
	}
	rows, err := drainOp(ctx, op)
	if err != nil {
		h.t.Fatalf("drainOp(%q): %v", src, err)
	}
	return rows
}

func drainOp(ctx context.Context, op exec.Operator) ([][]record.Value, error) {
	if err := op.Open(ctx); err != nil {
		_ = op.Close()
		return nil, err
	}
	defer func() { _ = op.Close() }()
	var all [][]record.Value
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			return nil, err
		}
		if ch == nil {
			break
		}
		for i := range ch.LogicalLen() {
			row := make([]record.Value, len(ch.Cols))
			if err := ch.GetRow(i, row); err != nil {
				return nil, err
			}
			all = append(all, row)
		}
	}
	return all, nil
}

func TestInsertAutoIncrementCompositeAndHalloweenSelfInsert(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create type Address = { city = text, zip = int };
		create table users {
			id = int primary_key autoincrement,
			name = text not_null,
			addr = Address,
			created_at = timestamp default date.now
		};
		create unique index idx_users_name on users { name };
	`)

	// AutoIncrement + explicit PK advancing sequence watermark + composite struct literal & dotted path.
	res, retRows := h.execScript(`
		insert users [
			{ name = "alice", addr = { city = "NYC", zip = 10001 } },
			{ id = 10, name = "bob", addr.city = "SFO", addr.zip = 94107 },
			{ name = "carol", addr = { city = "BOS" } }
		] | returning { id, name, addr.zip, created_at };
	`)
	if len(res) != 1 || res[0].RowsAffected != 3 || res[0].LastInsertID != 11 {
		t.Fatalf("insert res = %+v, want RowsAffected=3, LastInsertID=11", res)
	}
	if len(retRows) != 1 || len(retRows[0]) != 3 {
		t.Fatalf("returning rows = %d, want 3", len(retRows[0]))
	}
	if retRows[0][0][0].Int64() != 1 || retRows[0][1][0].Int64() != 10 || retRows[0][2][0].Int64() != 11 {
		t.Fatalf("auto_increment ids = [%d, %d, %d], want [1, 10, 11]",
			retRows[0][0][0].Int64(), retRows[0][1][0].Int64(), retRows[0][2][0].Int64())
	}
	if retRows[0][2][2].IsNull() == false {
		t.Fatalf("carol addr.zip = %+v, want NULL", retRows[0][2][2])
	}
	sec, _ := retRows[0][0][3].Timestamp()
	if sec != h.now.Unix() {
		t.Fatalf("default date.now = %d, want %d", sec, h.now.Unix())
	}

	// Halloween self-insert: `from users | select ... | insert users` must not loop infinitely.
	res2, _ := h.execScript(`
		from users | sort id | select { name = f"{name}_copy", addr } | insert users;
	`)
	if len(res2) != 1 || res2[0].RowsAffected != 3 || res2[0].LastInsertID != 14 {
		t.Fatalf("self-insert res = %+v, want RowsAffected=3, LastInsertID=14", res2)
	}

	rows := h.query(`from users | sort id | select { id, name }`)
	if len(rows) != 6 {
		t.Fatalf("total rows = %d, want 6", len(rows))
	}
	if rows[3][0].Int64() != 12 || rows[3][1].Text() != "alice_copy" {
		t.Fatalf("row[3] = (%d, %q), want (12, alice_copy)", rows[3][0].Int64(), rows[3][1].Text())
	}
}

func TestInsertNonClusteredPKAndUniqueNullSemantics(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table items {
			tenant = text not_null,
			code = int not_null,
			tag = text,
			primary_key { tenant, code }
		};
		create unique index idx_items_tag on items { tag };
	`)

	// Multiple NULL tags must coexist in a UNIQUE index; non-NULL duplicates must fail.
	h.execScript(`
		insert items [
			{ tenant = "t1", code = 1, tag = null },
			{ tenant = "t1", code = 2, tag = null },
			{ tenant = "t2", code = 1, tag = "alpha" }
		];
	`)
	rows := h.query(`from items | sort { tenant, code } | select { tenant, code, tag }`)
	if len(rows) != 3 {
		t.Fatalf("items count = %d, want 3", len(rows))
	}

	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		stmts, err := prql.Compile(`insert items [ { tenant = "t2", code = 2, tag = "alpha" } ]`, wcat.Current())
		if err != nil {
			return err
		}
		_, _, err = stmt.ExecuteDML(t.Context(), sctx, stmts[0])
		return err
	})
	if !errors.Is(err, btree.ErrDuplicateKey) && !errors.Is(err, stmt.ErrUniqueViolation) {
		t.Fatalf("duplicate unique tag err = %v, want ErrDuplicateKey/ErrUniqueViolation", err)
	}
}

func TestOnConflictDoNothingAndDoUpdateFilterWithTOAST(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table docs {
			id = int primary_key,
			email = text not_null unique,
			ver = int not_null,
			body = text not_null,
			extra = text not_null
		};
	`)

	bigBody1 := "body1-" + strings.Repeat("a", 12000)
	bigExtra := "extra-" + strings.Repeat("b", 12000)
	bigBody2 := "body2-" + strings.Repeat("c", 12000)

	h.execScript(`
		insert docs [
			{ id = 1, email = "a@x.com", ver = 10, body = $1, extra = $2 }
		];
	`, func(s *stmt.StmtContext) {
		s.Params = exec.Params{record.TextValue(bigBody1), record.TextValue(bigExtra)}
	})

	// 1. Targeted `on conflict email do nothing` skips email conflict, but MUST reject PK `id` conflict.
	res, _ := h.execScript(`
		insert docs [
			{ id = 99, email = "a@x.com", ver = 1, body = "skip", extra = "skip" }
		] on conflict email do nothing;
	`)
	if res[0].RowsAffected != 0 {
		t.Fatalf("do nothing RowsAffected = %d, want 0", res[0].RowsAffected)
	}

	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		stmts, err := prql.Compile(
			`insert docs [ { id = 1, email = "other@x.com", ver = 1, body = "x", extra = "y" } ] on conflict email do nothing`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		_, _, err = stmt.ExecuteDML(t.Context(), sctx, stmts[0])
		return err
	})
	if !errors.Is(err, btree.ErrDuplicateKey) && !errors.Is(err, stmt.ErrUniqueViolation) {
		t.Fatalf("different constraint conflict err = %v, want ErrDuplicateKey", err)
	}

	// 2. `do update ... filter excluded.ver > ver`:
	//    First with excluded.ver = 5 (filter false -> no update, 0 rows affected).
	//    Then with excluded.ver = 20 (filter true -> replaces body TOAST, preserves extra TOAST).
	resSkip, retSkip := h.execScript(`
		insert docs [
			{ id = 1, email = "a@x.com", ver = 5, body = "ignored", extra = "ignored" }
		] on conflict id do update {
			ver = excluded.ver,
			body = excluded.body
		} filter excluded.ver > ver | returning { id, ver };
	`)
	if resSkip[0].RowsAffected != 0 || len(retSkip[0]) != 0 {
		t.Fatalf("filtered-out do update = (%+v, %v), want 0 rows", resSkip[0], retSkip[0])
	}

	resUpd, retUpd := h.execScript(`
		insert docs [
			{ id = 1, email = "a@x.com", ver = 20, body = $1, extra = "ignored" }
		] on conflict id do update {
			ver = excluded.ver,
			body = excluded.body
		} filter excluded.ver > ver | returning { id, ver, body, extra };
	`, func(s *stmt.StmtContext) {
		s.Params = exec.Params{record.TextValue(bigBody2)}
	})
	if resUpd[0].RowsAffected != 1 || len(retUpd[0]) != 1 {
		t.Fatalf("applied do update = (%+v, %d), want 1 row", resUpd[0], len(retUpd[0]))
	}
	if retUpd[0][0][1].Int64() != 20 || retUpd[0][0][2].Text() != bigBody2 || retUpd[0][0][3].Text() != bigExtra {
		t.Fatalf("do update returning mismatch: ver=%d bodyLen=%d extraLen=%d",
			retUpd[0][0][1].Int64(), len(retUpd[0][0][2].Text()), len(retUpd[0][0][3].Text()))
	}

	// Verify untouched `extra` TOAST chain is still intact and freelist is valid.
	rtx, err := h.p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	if _, err := h.p.VerifyFreeList(t.Context(), rtx); err != nil {
		t.Fatalf("VerifyFreeList: %v", err)
	}
}

func TestUpdateCompositeClusteredPKHalloweenAndSelectiveToastFree(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create type Addr = { city = text, zip = int };
		create table accounts {
			id = int primary_key,
			x = int not_null,
			addr = Addr,
			bio = text not_null,
			notes = text not_null
		};
		create index idx_accounts_zip on accounts { addr.zip };
	`)

	bio1 := "bio1-" + strings.Repeat("m", 12000)
	notes1 := "notes1-" + strings.Repeat("n", 12000)
	bio2 := "bio2-" + strings.Repeat("p", 12000)

	h.execScript(`
		insert accounts [
			{ id = 1, x = 10, addr = { city = "NYC", zip = 10001 }, bio = $1, notes = $2 },
			{ id = 2, x = 20, addr = { city = "LA", zip = 90001 }, bio = $1, notes = $2 }
		];
	`, func(s *stmt.StmtContext) {
		s.Params = exec.Params{record.TextValue(bio1), record.TextValue(notes1)}
	})

	// Update composite field `addr.zip`, Halloween `x = x + 1`, and overwrite `bio` while leaving `notes` untouched.
	res, ret := h.execScript(`
		from accounts
		| filter id == 1
		| update { x = x + 1, addr.zip = 10002, bio = $1 }
		| returning { id, x, addr.zip, bio, notes };
	`, func(s *stmt.StmtContext) {
		s.Params = exec.Params{record.TextValue(bio2)}
	})
	if res[0].RowsAffected != 1 || len(ret[0]) != 1 {
		t.Fatalf("update res = %+v, ret = %d", res[0], len(ret[0]))
	}
	if ret[0][0][1].Int64() != 11 || ret[0][0][2].Int64() != 10002 ||
		ret[0][0][3].Text() != bio2 || ret[0][0][4].Text() != notes1 {
		t.Fatalf("updated returning mismatch: x=%d zip=%d", ret[0][0][1].Int64(), ret[0][0][2].Int64())
	}

	// Update ClusteredPK on row 2 -> 200.
	resPK, _ := h.execScript(`from accounts | filter id == 2 | update { id = 200 }`)
	if resPK[0].RowsAffected != 1 {
		t.Fatalf("PK update RowsAffected = %d, want 1", resPK[0].RowsAffected)
	}
	rows := h.query(`from accounts | sort id | select { id, x, addr.zip }`)
	if len(rows) != 2 || rows[0][0].Int64() != 1 || rows[1][0].Int64() != 200 {
		t.Fatalf("after PK update rows = %+v, want ids [1, 200]", rows)
	}
}

func TestAutoSavepointAtomicityInsideWriteTx(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table seq_t {
			id = int primary_key autoincrement,
			code = text not_null unique,
			payload = text not_null
		};
	`)

	bigPayload := strings.Repeat("z", 15000)

	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}

		// Statement 1: succeeds and allocates id=1.
		st1, err := prql.Compile(
			`insert seq_t [ { code = "ok1", payload = $1 } ]`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		sctx.Params = exec.Params{record.TextValue(bigPayload)}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, st1[0]); err != nil {
			return err
		}

		// Statement 2: allocates id=2, writes TOAST payload, then fails mid-batch on duplicate "ok1".
		// Auto-savepoint MUST roll back id=2, its TOAST pages, AND the sequence watermark back to 1!
		st2, err := prql.Compile(
			`insert seq_t [ { code = "ok2", payload = $1 }, { code = "ok1", payload = $1 } ]`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, st2[0]); err == nil {
			t.Fatal("expected mid-batch duplicate error, got nil")
		}

		// Statement 3: also fails due to tight WorkMem cap on `| returning`.
		tightMem := exec.NewMemoryAccount(64, nil)
		st3, err := prql.Compile(
			`insert seq_t [ { code = "ok3", payload = $1 } ] | returning { id, payload }`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		sctxTight := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: tightMem, Params: sctx.Params, Now: h.now}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctxTight, st3[0]); !errors.Is(err, exec.ErrMemoryLimitExceeded) {
			t.Fatalf("expected ErrMemoryLimitExceeded, got %v", err)
		}

		// Statement 4: valid insert in the SAME WriteTx MUST receive id = 2 (sequence watermark restored to 1!).
		st4, err := prql.Compile(
			`insert seq_t [ { code = "ok4", payload = "small" } ] | returning { id, code }`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		sctx.Params = nil
		op4, res4, err := stmt.ExecuteDML(t.Context(), sctx, st4[0])
		if err != nil {
			return err
		}
		if res4.RowsAffected != 1 || res4.LastInsertID != 2 {
			t.Fatalf("post-rollback insert res = %+v, want LastInsertID=2", res4)
		}
		ret4, err := drainOp(t.Context(), op4)
		if err != nil {
			return err
		}
		if ret4[0][0].Int64() != 2 || ret4[0][1].Text() != "ok4" {
			t.Fatalf("ret4 = %+v, want (2, ok4)", ret4)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WriteTx failed: %v", err)
	}

	rows := h.query(`from seq_t | sort id | select { id, code }`)
	if len(rows) != 2 || rows[0][0].Int64() != 1 || rows[1][0].Int64() != 2 {
		t.Fatalf("committed rows = %+v, want [(1, ok1), (2, ok4)]", rows)
	}
}

func TestDeleteAndDDLReclamationZeroPageLeak(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table bigt {
			id = int primary_key,
			tag = text,
			a = text,
			b = text
		};
		create index idx_bigt_tag on bigt { tag };
	`)

	bigA := strings.Repeat("A", 16000)
	bigB := strings.Repeat("B", 16000)
	for i := 1; i <= 10; i++ {
		h.execScript(fmt.Sprintf(
			`insert bigt [ { id = %d, tag = "t%d", a = $1, b = $2 } ]`,
			i, i,
		), func(s *stmt.StmtContext) {
			s.Params = exec.Params{record.TextValue(bigA), record.TextValue(bigB)}
		})
	}

	// Delete 5 rows with returning and verify freed pages appear in freelist.
	resDel, retDel := h.execScript(`from bigt | filter id <= 5 | sort id | delete | returning { id, tag }`)
	if resDel[0].RowsAffected != 5 || len(retDel[0]) != 5 {
		t.Fatalf("delete = (%+v, %d), want 5 rows", resDel[0], len(retDel[0]))
	}
	statsAfterDel := h.p.Stats()
	if statsAfterDel.FreePagesAvailable+statsAfterDel.FreePagesPending == 0 {
		t.Fatal("expected freed TOAST pages after DELETE, got 0")
	}

	// Drop column `a` (TOASTed) + its single-column index if any, verify remaining `b` stays intact.
	h.execScript(`alter table bigt drop a`)
	statsAfterDropCol := h.p.Stats()
	if statsAfterDropCol.FreePagesAvailable+statsAfterDropCol.FreePagesPending <=
		statsAfterDel.FreePagesAvailable+statsAfterDel.FreePagesPending {
		t.Fatal("expected additional freed TOAST pages after DROP COLUMN a")
	}
	remRows := h.query(`from bigt | sort id | select { id, b }`)
	if len(remRows) != 5 || remRows[0][1].Text() != bigB {
		t.Fatalf(
			"post drop-column rows = %d, b valid = %v",
			len(remRows),
			len(remRows) > 0 && remRows[0][1].Text() == bigB,
		)
	}

	// Drop index + drop table -> verify 100% page accounting via VerifyFreeList & TotalPages.
	h.execScript(`
		drop index idx_bigt_tag;
		drop table bigt;
	`)

	rtx, err := h.p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	freeList, err := h.p.VerifyFreeList(t.Context(), rtx)
	if err != nil {
		t.Fatalf("VerifyFreeList after drop table: %v", err)
	}
	statsFinal := h.p.Stats()
	if uint32(len(freeList)) != statsFinal.FreePagesAvailable+statsFinal.FreePagesPending {
		t.Fatalf("VerifyFreeList count %d != FreePages %d",
			len(freeList), statsFinal.FreePagesAvailable+statsFinal.FreePagesPending)
	}
	// Verify all pages allocated for bigt (5 rows * ~2 TOAST pages + table/index roots) are on freelist!
	// Only Page 0 (superblock) and sys_schema B+Tree pages remain live.
	totalPages := rtx.TotalPages()
	livePages := totalPages - uint32(len(freeList))
	if livePages > 8 {
		t.Fatalf("leaked pages after DROP TABLE: total=%d free=%d live=%d", totalPages, len(freeList), livePages)
	}
}

func TestPKLessTableDeleteAndUpdate(t *testing.T) {
	h := newHarness(t)
	h.execScript(`create table logs { msg = text, lvl = int }`)
	h.execScript(`insert logs [ { msg = "dup", lvl = 1 }, { msg = "dup", lvl = 2 }, { msg = "other", lvl = 3 } ]`)

	// Delete only the `lvl == 1` row among duplicate `msg = "dup"` rows.
	resDel, _ := h.execScript(`from logs | filter msg == "dup" && lvl == 1 | delete`)
	if resDel[0].RowsAffected != 1 {
		t.Fatalf("PK-less delete RowsAffected = %d, want 1", resDel[0].RowsAffected)
	}

	resUpd, _ := h.execScript(`from logs | filter msg == "dup" | update { lvl = 99 }`)
	if resUpd[0].RowsAffected != 1 {
		t.Fatalf("PK-less update RowsAffected = %d, want 1", resUpd[0].RowsAffected)
	}

	rows := h.query(`from logs | sort lvl | select { msg, lvl }`)
	if len(rows) != 2 || rows[0][1].Int64() != 3 || rows[1][1].Int64() != 99 {
		t.Fatalf("logs = %+v, want [(other, 3), (dup, 99)]", rows)
	}
}

func TestConcurrentReadTxSnapshotIsolationRace(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table kv { k = int primary_key, v = text not_null };
		insert kv [ { k = 1, v = $1 }, { k = 2, v = $1 } ];
	`, func(s *stmt.StmtContext) {
		s.Params = exec.Params{record.TextValue(strings.Repeat("x", 10000))}
	})

	// Open a long-lived snapshot ReadTx BEFORE mutations & DDL.
	ctx := t.Context()
	snapTx, err := h.p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead snap: %v", err)
	}
	snapCat, err := h.mgr.CatalogForReadTx(ctx, snapTx)
	if err != nil {
		_ = snapTx.Close()
		t.Fatalf("CatalogForReadTx: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 4)

	// Concurrent reader goroutines each opening their own ReadTx + CatalogForReadTx
	// while writer mutates and drops table.
	for range 2 {
		wg.Go(func() {
			for range 20 {
				rtx, err := h.p.BeginRead()
				if err != nil {
					errCh <- err
					return
				}
				cat, err := h.mgr.CatalogForReadTx(ctx, rtx)
				if err != nil {
					_ = rtx.Close()
					errCh <- err
					return
				}
				if _, ok := cat.Table("kv"); ok {
					rows := h.queryWithReader(ctx, rtx, cat, `from kv | sort k | select { k, v }`)
					if len(rows) != 2 && len(rows) != 1 {
						_ = rtx.Close()
						errCh <- fmt.Errorf("unexpected kv row count: %d", len(rows))
						return
					}
				}
				_ = rtx.Close()
			}
		})
	}

	wg.Go(func() {
		h.execScript(`
			from kv | filter k == 1 | update { v = "updated" };
			from kv | filter k == 2 | delete;
			drop table kv;
		`)
	})

	wg.Wait()

	// Pre-DDL/DML snapshot ReadTx MUST still see the original 2 rows and 10KB TOAST payloads!
	snapRows := h.queryWithReader(ctx, snapTx, snapCat, `from kv | sort k | select { k, v }`)
	_ = snapTx.Close()
	if len(snapRows) != 2 || snapRows[0][0].Int64() != 1 || len(snapRows[0][1].Text()) != 10000 {
		t.Fatalf("snapshot isolation violated: got %d rows", len(snapRows))
	}

	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

var _ = page.PageSize

type mockFTSHooks struct {
	inserts      int
	updates      int
	deletes      int
	flushes      int
	drops        int
	insertedKeys []int64
	updatedKeys  []int64
	deletedKeys  []int64
	flushFn      func() error
}

func (m *mockFTSHooks) OnInsert(_ context.Context, _ *catalog.TableDef, rk int64, _ []record.Value) error {
	m.inserts++
	m.insertedKeys = append(m.insertedKeys, rk)
	return nil
}

func (m *mockFTSHooks) OnUpdate(_ context.Context, _ *catalog.TableDef, rk int64, _, _ []record.Value) error {
	m.updates++
	m.updatedKeys = append(m.updatedKeys, rk)
	return nil
}

func (m *mockFTSHooks) OnDelete(_ context.Context, _ *catalog.TableDef, rk int64, _ []record.Value) error {
	m.deletes++
	m.deletedKeys = append(m.deletedKeys, rk)
	return nil
}

func (m *mockFTSHooks) Flush(_ context.Context, _ pager.PageReadWriter) error {
	m.flushes++
	if m.flushFn != nil {
		return m.flushFn()
	}
	return nil
}

func (m *mockFTSHooks) CreateTextIndex(
	ctx context.Context,
	rw pager.PageReadWriter,
	_ *catalog.TableDef,
	_ *prql.CreateIndexStmt,
) (page.ID, error) {
	w, err := rw.AllocPage(ctx, page.KindFTSManifest)
	if err != nil {
		return 0, err
	}
	id := w.ID()
	w.Release()
	return id, nil
}

func (m *mockFTSHooks) DropTextIndex(
	ctx context.Context,
	rw pager.PageReadWriter,
	tidx *catalog.TextIndexDef,
) error {
	m.drops++
	return rw.FreePage(ctx, tidx.RootPageID)
}

func TestIncludeOverflowDDLTypesEnumsViewsAndExprIndex(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create enum Role { admin = 1, member = 2 };
		create type Profile = { bio = text, score = float };
		create table members {
			id = int primary_key,
			role = Role not_null,
			prof = Profile,
			meta = json,
			uid = uuid,
			joined = date,
			alarm = time,
			raw = blob,
			note = text,
			tag = text
		};
		create index idx_members_cov on members { id } include { tag };
		create index idx_members_lower on members { (text.lower note) };
		create view active_members = (from members | filter role == Role.admin | select { id, tag });
	`)

	bigTag := "Tag-" + strings.Repeat("Q", 3000) // triggers INCLUDE overflow inside btree.Index
	u := "123e4567-e89b-12d3-a456-426614174000"
	res, ret := h.execScript(`
		insert members [
			{
				id = 1,
				role = "admin",
				prof = { bio = "hi", score = 5 },
				meta = "{\"k\":1}",
				uid = $1,
				joined = "2026-01-02",
				alarm = "08:30:00",
				raw = x"deadbeef",
				note = "Hello",
				tag = $2
			}
		] | returning { id, role, prof.score, uid, raw };
	`, func(s *stmt.StmtContext) {
		s.Params = exec.Params{record.TextValue(u), record.TextValue(bigTag)}
	})
	if res[0].RowsAffected != 1 || len(ret[0]) != 1 || ret[0][0][1].Enum() != 1 {
		t.Fatalf("insert typed row = (%+v, %+v)", res[0], ret[0])
	}

	// Verify composite on conflict update + setting TOAST column to null.
	h.execScript(`
		create table comp_pk {
			a = int not_null,
			b = text not_null,
			body = text,
			primary_key { a, b }
		};
		insert comp_pk [ { a = 1, b = "k", body = $1 } ];
		insert comp_pk [ { a = 1, b = "k", body = "new" } ] on conflict { a, b } do update { body = null };
	`, func(s *stmt.StmtContext) {
		s.Params = exec.Params{record.TextValue(strings.Repeat("t", 12000))}
	})
	compRows := h.query(`from comp_pk | select { a, b, body }`)
	if len(compRows) != 1 || !compRows[0][2].IsNull() {
		t.Fatalf("comp_pk after do update null = %+v", compRows)
	}

	// Update `members` tag (frees old INCLUDE overflow and writes new) + verify derive/update/returning.
	_, retDer := h.execScript(`
		from members
		| derive { next_id = id + 10 }
		| update { tag = "small" }
		| returning { id, tag, next_id };
	`)
	if len(retDer[0]) != 1 || retDer[0][0][1].Text() != "small" || retDer[0][0][2].Int64() != 11 {
		t.Fatalf("derive+update+returning = %+v", retDer[0])
	}

	// Drop view, table, type, enum cleanly and verify freelist.
	h.execScript(`
		drop view active_members;
		drop table members;
		drop table comp_pk;
		drop type Profile;
		drop enum Role;
		drop view if exists missing_view;
		drop table if exists missing_tbl;
		drop index if exists missing_idx;
		drop type if exists missing_type;
		drop enum if exists missing_enum;
	`)

	rtx, err := h.p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	if _, err := h.p.VerifyFreeList(t.Context(), rtx); err != nil {
		t.Fatalf("VerifyFreeList: %v", err)
	}
}

func TestJoinUpdateDeleteAndFTSHooksAndErrorPaths(t *testing.T) {
	h := newHarness(t)
	hooks := &mockFTSHooks{}

	h.execScript(`
		create table parents { id = int primary_key, keep = bool not_null };
		create table children { cid = int primary_key, pid = int not_null, title = text not_null };
		create text index fts_children on children { title };
		insert parents [ { id = 1, keep = false }, { id = 2, keep = true } ];
		insert children [ { cid = 10, pid = 1, title = "drop me" }, { cid = 20, pid = 2, title = "keep me" } ];
	`, func(s *stmt.StmtContext) {
		s.FTSHooks = hooks
	})
	if hooks.inserts != 4 || hooks.flushes < 2 {
		t.Fatalf("expected FTSHooks insert & flush calls, got %+v", hooks)
	}

	// Update + Delete via Join on PK table.
	h.execScript(`
		from children
		| join parents (children.pid == parents.id)
		| filter parents.keep == true
		| update { title = "kept!" };
		from children
		| join parents (children.pid == parents.id)
		| filter parents.keep == false
		| delete;
	`, func(s *stmt.StmtContext) {
		s.FTSHooks = hooks
	})
	if hooks.updates != 1 || hooks.deletes != 1 {
		t.Fatalf("expected FTSHooks update=1 delete=1, got %+v", hooks)
	}

	rows := h.query(`from children | select { cid, title }`)
	if len(rows) != 1 || rows[0][0].Int64() != 20 || rows[0][1].Text() != "kept!" {
		t.Fatalf("children after join update/delete = %+v", rows)
	}

	// Flush error in FTSHooks must roll back DML via auto-savepoint.
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		failingHooks := &mockFTSHooks{flushFn: func() error { return errors.New("fts flush failed") }}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, FTSHooks: failingHooks, Now: h.now}
		stmts, err := prql.Compile(`insert children [ { cid = 30, pid = 2, title = "rolled back" } ]`, wcat.Current())
		if err != nil {
			return err
		}
		_, _, err = stmt.ExecuteDML(t.Context(), sctx, stmts[0])
		if err == nil {
			t.Fatal("expected flush error")
		}

		// Verify CreateIndex on populated table and AlterTable ADD succeed cleanly.
		idxStmts, err := prql.Compile(`create index idx_pop on children { pid }`, wcat.Current())
		if err != nil {
			return err
		}
		if err := stmt.ExecuteDDL(t.Context(), sctx, idxStmts[0]); err != nil {
			t.Fatalf("populated create index err = %v", err)
		}

		addStmts, err := prql.Compile(`alter table children add extra = text`, wcat.Current())
		if err != nil {
			return err
		}
		if err := stmt.ExecuteDDL(t.Context(), sctx, addStmts[0]); err != nil {
			t.Fatalf("alter add err = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	rowsAfter := h.query(`from children | select { cid }`)
	if len(rowsAfter) != 1 {
		t.Fatalf("rolled back insert leaked: got %d rows", len(rowsAfter))
	}

	// Drop text index and table via FTSHooks.
	h.execScript(`
		drop index fts_children;
		drop table children;
		drop table parents;
	`, func(s *stmt.StmtContext) {
		s.FTSHooks = hooks
	})
	if hooks.drops != 1 {
		t.Fatalf("expected 1 FTS drop, got %d", hooks.drops)
	}

	// Validate returningOp metadata & error paths.
	if _, _, err := stmt.ExecuteDML(t.Context(), nil, nil); !errors.Is(err, stmt.ErrInvalidArgument) {
		t.Fatalf("nil ExecuteDML err = %v, want ErrInvalidArgument", err)
	}
	if err := stmt.ExecuteDDL(t.Context(), nil, nil); !errors.Is(err, stmt.ErrInvalidArgument) {
		t.Fatalf("nil ExecuteDDL err = %v, want ErrInvalidArgument", err)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := stmt.ExecuteDML(
		canceledCtx,
		&stmt.StmtContext{},
		&prql.InsertStmt{},
	); !errors.Is(
		err,
		context.Canceled,
	) {
		t.Fatalf("canceled ExecuteDML err = %v, want context.Canceled", err)
	}
}

func TestStmtCoverageAndBatchEdgeCases(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table raw_src {
			d = text not_null,
			tm = text not_null,
			ts = text not_null,
			u = text not_null,
			j = text not_null
		};
		create table typed_dst {
			id = int primary_key autoincrement,
			d = date not_null,
			tm = time not_null,
			ts = timestamp not_null,
			u = uuid not_null,
			j = json not_null
		};
		insert raw_src [
			{
				d = "2026-03-04",
				tm = "09:15:30",
				ts = "2026-03-04T09:15:30Z",
				u = "123e4567-e89b-12d3-a456-426614174000",
				j = "{\"ok\":true}"
			}
		];
		from raw_src | select { d, tm, ts, u, j } | insert typed_dst;
	`)
	dstRows := h.query(`from typed_dst | select { id, d, tm, ts, u, j }`)
	if len(dstRows) != 1 || dstRows[0][0].Int64() != 1 {
		t.Fatalf("typed_dst = %+v", dstRows)
	}

	// Positional pipeline insert where source column names differ from destination.
	h.execScript(`
		create table pos_dst { a = int not_null, b = text not_null };
		from raw_src | select { x = 7, y = d } | insert pos_dst;
	`)
	posRows := h.query(`from pos_dst | select { a, b }`)
	if len(posRows) != 1 || posRows[0][0].Int64() != 7 || posRows[0][1].Text() != "2026-03-04" {
		t.Fatalf("pos_dst = %+v", posRows)
	}

	// Join update + delete on non-clustered PK table (exercises PKBacking resolution).
	h.execScript(`
		create table nc_parent { code = text primary_key, active = bool not_null };
		create table nc_child { code = text primary_key, note = text };
		insert nc_parent [ { code = "A", active = true }, { code = "B", active = false } ];
		insert nc_child [ { code = "A", note = "old" }, { code = "B", note = "del" } ];
		from nc_child | join nc_parent (nc_child.code == nc_parent.code) | filter nc_parent.active == true | update { note = "new" };
		from nc_child | join nc_parent (nc_child.code == nc_parent.code) | filter nc_parent.active == false | delete;
	`)
	ncRows := h.query(`from nc_child | select { code, note }`)
	if len(ncRows) != 1 || ncRows[0][0].Text() != "A" || ncRows[0][1].Text() != "new" {
		t.Fatalf("nc_child = %+v", ncRows)
	}

	// Batch > 64 rows for DROP COLUMN + DROP TABLE multi-batch TOAST & row rewrite loops.
	h.execScript(`
		create table batch_t { id = int primary_key, dropme = text, keep = int not_null };
		create index if not exists idx_batch_keep on batch_t { keep };
		create index if not exists idx_batch_keep on batch_t { keep };
	`)
	bigVal := strings.Repeat("b", 2500)
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now, Params: exec.Params{record.TextValue(bigVal)}}
		var sb strings.Builder
		sb.WriteString("insert batch_t [ ")
		for i := 1; i <= 70; i++ {
			if i > 1 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, `{ id = %d, dropme = $1, keep = %d }`, i, i)
		}
		sb.WriteString(" ]")
		stmts, err := prql.Compile(sb.String(), wcat.Current())
		if err != nil {
			return err
		}
		_, _, err = stmt.ExecuteDML(t.Context(), sctx, stmts[0])
		return err
	})
	if err != nil {
		t.Fatalf("batch insert: %v", err)
	}
	h.execScript(`
		alter table batch_t drop dropme;
		drop table batch_t;
	`)

	// Returning operator methods + null column + error checks.
	err = h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		stmts, err := prql.Compile(`insert pos_dst [ { a = 9, b = "z" } ] | returning { a, n = null }`, wcat.Current())
		if err != nil {
			return err
		}
		op, _, err := stmt.ExecuteDML(t.Context(), sctx, stmts[0])
		if err != nil {
			return err
		}
		if len(op.Schema()) != 2 || op.Children() != nil || op.Explain().Name != "Returning" {
			t.Fatalf("returningOp metadata unexpected")
		}
		if err := op.Open(t.Context()); err != nil {
			return err
		}
		if _, err := op.Next(t.Context()); err != nil {
			return err
		}
		if err := op.Rebind(nil); err != nil {
			return err
		}
		if err := op.Rebind(exec.Params{record.IntValue(1)}); err == nil {
			t.Fatal("expected Rebind with params error")
		}
		_ = op.Stats()
		_ = op.Close()
		if err := op.Open(t.Context()); err == nil {
			t.Fatal("expected Open after Close error")
		}

		// NOT NULL error.
		badNull, err := prql.Compile(`insert pos_dst [ { a = 10, b = null } ]`, wcat.Current())
		if err != nil {
			return err
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, badNull[0]); !errors.Is(err, stmt.ErrNullConstraint) {
			t.Fatalf("null constraint err = %v", err)
		}

		// MaxValueBytes > MaxAllowedValueBytes error.
		badCtx := &stmt.StmtContext{RW: rw, WCat: wcat, MaxValueBytes: ^uint32(0)}
		if _, _, err := stmt.ExecuteDML(t.Context(), badCtx, badNull[0]); !errors.Is(err, stmt.ErrInvalidArgument) {
			t.Fatalf("bad MaxValueBytes err = %v", err)
		}

		// Tight WorkMem on Halloween spool.
		tightCtx := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: exec.NewMemoryAccount(32, nil)}
		spoolSt, err := prql.Compile(`from pos_dst | update { a = a + 1 }`, wcat.Current())
		if err != nil {
			return err
		}
		if _, _, err := stmt.ExecuteDML(
			t.Context(),
			tightCtx,
			spoolSt[0],
		); !errors.Is(
			err,
			exec.ErrMemoryLimitExceeded,
		) {
			t.Fatalf("tight WorkMem spool err = %v", err)
		}

		// Alter rename succeeds & empty ImportTableStmt returns csv error.
		renSt, err := prql.Compile(`alter table pos_dst rename to pos_dst2`, wcat.Current())
		if err != nil {
			return err
		}
		if err := stmt.ExecuteDDL(t.Context(), sctx, renSt[0]); err != nil {
			t.Fatalf("alter rename err = %v", err)
		}
		if err := stmt.ExecuteDDL(
			t.Context(),
			sctx,
			&prql.ImportTableStmt{Name: "imp"},
		); err == nil {
			t.Fatal("empty import table expected error")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("coverage edge cases failed: %v", err)
	}
}

func TestOuterJoinAndQualifiedPKDML(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
create table t1 { id = int primary_key, k = int, name = text, val = int };
create table t2 { id = int primary_key, k = int, name = text };
create table nc1 { code = text primary_key, k = int, val = int };
create table nc2 { code = text primary_key, k = int };
insert t1 [
  { id = 0, k = 10, name = "zero", val = 0 },
  { id = 1, k = 20, name = "one", val = 10 },
  { id = 2, k = 30, name = "two", val = 20 }
];
insert t2 [
  { id = 50, k = 20, name = "match_t2" },
  { id = 99, k = 999, name = "unmatched" }
];
insert nc1 [ { code = "c0", k = 10, val = 1 } ];
insert nc2 [ { code = "orphan", k = 999 } ];
`)

	// Outer side:right join yielding NULL t1.id must skip cleanly rather than converting NULL -> 0 and deleting id=0.
	res, _ := h.execScript(`from t1 | join side:right t2 (t1.k == t2.k) | filter t2.k == 999 | delete`)
	if len(res) != 1 || res[0].RowsAffected != 0 {
		t.Fatalf("side:right unmatched delete RowsAffected = %+v, want 0", res)
	}
	rowsZero := h.query(`from t1 | filter id == 0 | select { id, name, val }`)
	if len(rowsZero) != 1 || rowsZero[0][0].Int64() != 0 {
		t.Fatalf("row id=0 must still exist after unmatched right join delete, got %v", rowsZero)
	}

	// Outer side:full join yielding NULL t1.id must skip cleanly on update.
	res, _ = h.execScript(`from t1 | join side:full t2 (t1.k == t2.k) | filter t1.id == null | update { val = 777 }`)
	if len(res) != 1 || res[0].RowsAffected != 0 {
		t.Fatalf("side:full unmatched update RowsAffected = %+v, want 0", res)
	}
	rowsZero = h.query(`from t1 | filter id == 0 | select { val }`)
	if len(rowsZero) != 1 || rowsZero[0][0].Int64() != 0 {
		t.Fatalf("row id=0 val modified by unmatched full join update: %v", rowsZero)
	}

	// Outer side:right join on non-clustered PK table must also skip unmatched NULL PK rows cleanly.
	res, _ = h.execScript(`from nc1 | join side:right nc2 (nc1.k == nc2.k) | filter nc2.k == 999 | delete`)
	if len(res) != 1 || res[0].RowsAffected != 0 {
		t.Fatalf("non-clustered PK side:right unmatched delete = %+v, want 0", res)
	}

	// Qualified PK collision + returning joined columns without overwriting t2 columns.
	res, ret := h.execScript(`
from t1 | join t2 (t1.k == t2.k) | select { t2.id, t1_id = t1.id, t1_name = t1.name, t2_name = t2.name } | update { name = "hit1", val = 55 } | returning { t1_id, t2.id, t1_name, t2_name }
`)
	if len(res) != 1 || res[0].RowsAffected != 1 {
		t.Fatalf("qualified join update RowsAffected = %+v, want 1", res)
	}
	if len(ret) != 1 || len(ret[0]) != 1 {
		t.Fatalf("returning rows = %v, want 1 row", ret)
	}
	got := ret[0][0]
	if got[0].Int64() != 1 || got[1].Int64() != 50 || got[2].Text() != "hit1" || got[3].Text() != "match_t2" {
		t.Fatalf("unexpected join returning row: got %v", got)
	}

	// Direct join and aliased select returning must not overwrite t2 columns with t1.name.
	_, ret2 := h.execScript(`
from t1 | join t2 (t1.k == t2.k) | select { t1.id, t1.name, t2.name, alias_name = t2.name } | update { name = "hit2" } | returning { name, t2.name, alias_name };
`)
	if len(ret2) != 1 || len(ret2[0]) != 1 {
		t.Fatalf("direct join returning rows = %v", ret2)
	}
	if ret2[0][0][0].Text() != "hit2" || ret2[0][0][1].Text() != "match_t2" || ret2[0][0][2].Text() != "match_t2" {
		t.Fatalf("joined column overwritten in returning: %v", ret2[0][0])
	}
	_, ret3 := h.execScript(`
from t1 | join t2 (t1.k == t2.k) | select { t1.id, name = t2.name } | update { val = 99 } | returning { name };
`)
	if len(ret3) != 1 || len(ret3[0]) != 1 || ret3[0][0][0].Text() != "match_t2" {
		t.Fatalf("aliased joined column `name = t2.name` overwritten: %v", ret3)
	}
	// Also test direct join without intermediate select: t1's name must update while t2.name stays intact.
	_, ret4 := h.execScript(`
from t1 | join t2 (t1.k == t2.k) | update { name = "hit3" } | returning { name, t2.name };
`)
	if len(ret4) != 1 || len(ret4[0]) != 1 || ret4[0][0][0].Text() != "hit3" || ret4[0][0][1].Text() != "match_t2" {
		t.Fatalf("direct join returning without select failed: %v", ret4)
	}
}

func TestQualifiedSourceInsertAndSpoolMemory(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
create type Addr = { city = text, zip = text };
create table src { a = int, k = int, addr = Addr };
create table s2 { k = int, b = text };
create table dst { b = text, a = int, addr = Addr };
insert src [
  { a = 1, k = 10, addr = { city = "NYC", zip = "10001" } },
  { a = 2, k = 20, addr = { city = "SFO", zip = "94107" } }
];
insert s2 [
  { k = 10, b = "one" },
  { k = 20, b = "two" }
];
`)

	// Table-qualified pipeline columns from join mapped into differently-ordered dst columns by name.
	h.execScript(`
from src | join s2 (src.k == s2.k) | select { src.a, s2.b, src.addr } | filter src.a > 0 | insert dst;
`)
	dstRows := h.query(`from dst | sort a | select { b, a, addr.zip }`)
	if len(dstRows) != 2 ||
		dstRows[0][0].Text() != "one" || dstRows[0][1].Int64() != 1 || dstRows[0][2].Text() != "10001" ||
		dstRows[1][0].Text() != "two" || dstRows[1][1].Int64() != 2 || dstRows[1][2].Text() != "94107" {
		t.Fatalf("qualified source insert produced unexpected rows: %v", dstRows)
	}

	// Spool WorkMem reservation must remain held through update + returning, not released right after spooling.
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		mem := exec.NewMemoryAccount(1<<20, nil)
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: mem, Now: h.now}
		stmts, err := prql.Compile(
			`from dst | update { b = "updated_long_value" } | returning { a, b }`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		op, _, err := stmt.ExecuteDML(t.Context(), sctx, stmts[0])
		if err != nil {
			return err
		}
		retUsed := mem.Used()
		peak := mem.Peak()
		_ = op.Close()
		if peak <= retUsed {
			return fmt.Errorf("expected peak %d > returning-only used %d while spool is retained", peak, retUsed)
		}
		if mem.Used() != 0 {
			return fmt.Errorf("expected memory released after op.Close(), got %d", mem.Used())
		}
		// Now set WorkMem limit below peak (but above retUsed) so overlapping spool + returning hits limit.
		tightMem := exec.NewMemoryAccount(retUsed+1, nil)
		tightCtx := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: tightMem, Now: h.now}
		if _, _, err := stmt.ExecuteDML(t.Context(), tightCtx, stmts[0]); !errors.Is(
			err,
			exec.ErrMemoryLimitExceeded,
		) {
			return fmt.Errorf("expected ErrMemoryLimitExceeded at cap %d (peak=%d), got %w", retUsed+1, peak, err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("spool memory accounting test failed: %v", err)
	}
}

func TestReturningMultiBatchAndFTSPKMove(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
create table big_t { id = int primary_key, note = text };
create table fts_pk { id = int primary_key, body = text };
insert fts_pk [ { id = 1, body = "alpha" } ];
`)

	// Multi-batch (> 1024 rows) returning with dynamic NULL/unknown->text and int->float widening across flushed chunks.
	h.execScript(`insert big_t [ { id = 1, note = "init" } ];`)
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		const totalRows = 1030
		rowsExprs := make([][]prql.Expr, totalRows)
		for i := range totalRows {
			idVal := int64(i + 2)
			noteVal := ""
			if i >= 1025 {
				noteVal = "late"
			}
			rowsExprs[i] = []prql.Expr{
				&prql.Literal{Value: idVal, Type: prql.TypeInt},
				&prql.Literal{Value: noteVal, Type: prql.TypeText},
			}
		}
		lateCase := &prql.Case{
			Branches: []prql.CaseBranch{
				{
					Condition: &prql.Binary{
						Op:    token.TokenEq,
						Left:  &prql.ColumnRef{Index: 1, Name: "note", Segments: []string{"note"}, Type: prql.TypeText},
						Right: &prql.Literal{Value: "", Type: prql.TypeText},
					},
					Value: &prql.Literal{Value: nil, Type: prql.TypeNull},
				},
				{
					Condition: &prql.Literal{Value: true, Type: prql.TypeBool},
					Value:     &prql.Param{Index: 1, Type: prql.TypeUnknown},
				},
			},
		}
		numCase := &prql.Case{
			Branches: []prql.CaseBranch{
				{
					Condition: &prql.Binary{
						Op:    token.TokenLte,
						Left:  &prql.ColumnRef{Index: 0, Name: "id", Segments: []string{"id"}, Type: prql.TypeInt},
						Right: &prql.Literal{Value: int64(1026), Type: prql.TypeInt},
					},
					Value: &prql.ColumnRef{Index: 0, Name: "id", Segments: []string{"id"}, Type: prql.TypeInt},
				},
				{
					Condition: &prql.Literal{Value: true, Type: prql.TypeBool},
					Value:     &prql.Param{Index: 2, Type: prql.TypeUnknown},
				},
			},
		}
		structCase := &prql.Case{
			Branches: []prql.CaseBranch{
				{
					Condition: &prql.Binary{
						Op:    token.TokenLte,
						Left:  &prql.ColumnRef{Index: 0, Name: "id", Segments: []string{"id"}, Type: prql.TypeInt},
						Right: &prql.Literal{Value: int64(1026), Type: prql.TypeInt},
					},
					Value: &prql.Literal{Value: nil, Type: prql.TypeNull},
				},
				{
					Condition: &prql.Literal{Value: true, Type: prql.TypeBool},
					Value:     &prql.Param{Index: 3, Type: prql.TypeUnknown},
				},
			},
		}
		insStmt := &prql.InsertStmt{
			Table:   "big_t",
			Columns: []string{"id", "note"},
			Rows:    rowsExprs,
			Returning: []prql.Assignment{
				{
					Name:  "id",
					Value: &prql.ColumnRef{Index: 0, Name: "id", Segments: []string{"id"}, Type: prql.TypeInt},
				},
				{Name: "late_col", Value: lateCase},
				{Name: "num_col", Value: numCase},
				{Name: "struct_col", Value: structCase},
				{Name: "unk_col", Value: &prql.Literal{Value: nil, Type: prql.TypeNull}},
			},
		}
		sctx := &stmt.StmtContext{
			RW:   rw,
			WCat: wcat,
			Now:  h.now,
			Params: exec.Params{
				record.TextValue("late"),
				record.FloatValue(1.5),
				record.StructValue([]record.Value{record.TextValue("s"), record.NullValue()}),
			},
		}
		op, res, err := stmt.ExecuteDML(t.Context(), sctx, insStmt)
		if err != nil {
			return err
		}
		if res.RowsAffected != totalRows {
			return fmt.Errorf("RowsAffected = %d, want %d", res.RowsAffected, totalRows)
		}
		retRows, err := drainOp(t.Context(), op)
		if err != nil {
			return err
		}
		if len(retRows) != totalRows {
			return fmt.Errorf("retRows len = %d, want %d", len(retRows), totalRows)
		}
		if !retRows[0][1].IsNull() || retRows[totalRows-1][1].Text() != "late" {
			return fmt.Errorf("late_col mismatch: row0=%v rowLast=%v", retRows[0][1], retRows[totalRows-1][1])
		}
		if retRows[0][2].Type() != record.TypeFloat || retRows[0][2].Float64() != 2.0 ||
			retRows[totalRows-1][2].Type() != record.TypeFloat || retRows[totalRows-1][2].Float64() != 1.5 {
			return fmt.Errorf("num_col int->float mismatch: row0=%v rowLast=%v", retRows[0][2], retRows[totalRows-1][2])
		}
		if !retRows[0][3].IsNull() || retRows[totalRows-1][3].Type() != record.TypeStruct {
			return fmt.Errorf("struct_col mismatch: row0=%v rowLast=%v", retRows[0][3], retRows[totalRows-1][3])
		}
		if !retRows[0][4].IsNull() || !retRows[totalRows-1][4].IsNull() {
			return errors.New("unk_col expected null across batches")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("multi-batch returning failed: %v", err)
	}

	// Updating ClusteredPK must emit FTSHooks OnDelete(oldRK) + OnInsert(newRK), not OnUpdate.
	hooks := &mockFTSHooks{}
	h.execScript(`from fts_pk | filter id == 1 | update { id = 42, body = "beta" }`, func(s *stmt.StmtContext) {
		s.FTSHooks = hooks
	})
	if hooks.updates != 0 || len(hooks.deletedKeys) != 1 || hooks.deletedKeys[0] != 1 ||
		len(hooks.insertedKeys) != 1 || hooks.insertedKeys[0] != 42 {
		t.Fatalf("FTSHooks PK move mismatch: %+v", hooks)
	}
}

func TestStatementValidationAndReclamationEdgeCases(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
create table temporal_t { id = int primary_key, d = date, ts = timestamp };
create table nc_auto { id = int autoincrement, k = int, v = int, primary_key { id, k } };
create table pk_upsert { id = int primary_key, code = text unique, v = int };
create table win_t { id = int primary_key, grp = int, v = int };
create table big_toast_drop { id = int primary_key, payload = text };
create table alter_short { id = int primary_key, a = text };
insert nc_auto [ { id = 10, k = 1, v = 1 } ];
insert nc_auto [ { k = 2, v = 2 } ];
insert pk_upsert [ { id = 1, code = "c1", v = 5 } ];
insert win_t [ { id = 1, grp = 1, v = 10 }, { id = 2, grp = 1, v = 20 }, { id = 3, grp = 1, v = 30 } ];
insert alter_short [ { id = 1, a = "old_row" } ];
`)

	// Non-clustered AutoIncrement ObserveExplicitVal must advance sequence past 10 -> 11.
	ncRows := h.query(`from nc_auto | sort k | select { k, id }`)
	if len(ncRows) != 2 || ncRows[1][1].Int64() <= 10 {
		t.Fatalf("non-clustered autoincrement did not advance past explicit 10: %v", ncRows)
	}

	// Window pipeline with Update must preserve trailing __ghala_row_key.
	h.execScript(
		`from win_t | group { grp } (sort { id } | derive { rn = row_number }) | filter rn == 2 | update { v = 999 }`,
	)
	winRows := h.query(`from win_t | sort id | select { id, v }`)
	if winRows[1][1].Int64() != 999 {
		t.Fatalf("window update did not update row 2: %v", winRows)
	}

	// on conflict do update updating ClusteredPK updates LastInsertID to newRowKey.
	upsertRes, _ := h.execScript(`
insert pk_upsert [ { id = 99, code = "c1", v = 15 } ] on conflict code do update { id = 77, v = excluded.v }
`)
	if len(upsertRes) != 1 || upsertRes[0].LastInsertID != 77 {
		t.Fatalf("do update PK change LastInsertID = %+v, want 77", upsertRes)
	}

	// Valid timestamp + invalid RFC3339 date timezone offset (> 86340s).
	h.execScript(`insert temporal_t [ { id = 1, d = "2026-06-15T12:00:00+02:00", ts = "2026-06-15 12:00:00" } ]`)
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		badDateStmt := &prql.InsertStmt{
			Table:   "temporal_t",
			Columns: []string{"id", "d", "ts"},
			Rows: [][]prql.Expr{
				{
					&prql.Literal{Value: int64(2), Type: prql.TypeInt},
					&prql.Literal{Value: "2026-06-15T12:00:00+24:00", Type: prql.TypeText},
					&prql.Literal{Value: "2026-06-15 12:00:00", Type: prql.TypeText},
				},
			},
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, badDateStmt); !errors.Is(
			err,
			record.ErrValueOutOfRange,
		) {
			return fmt.Errorf("expected ErrValueOutOfRange for +24:00 date offset, got %w", err)
		}
		validBoundaryDate := &prql.InsertStmt{
			Table:   "temporal_t",
			Columns: []string{"id", "d", "ts"},
			Rows: [][]prql.Expr{
				{
					&prql.Literal{Value: int64(2), Type: prql.TypeInt},
					&prql.Literal{Value: "2026-06-15T12:00:00+23:59", Type: prql.TypeText},
					&prql.Literal{Value: "2026-06-15T12:00:00", Type: prql.TypeText},
				},
			},
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, validBoundaryDate); err != nil {
			return fmt.Errorf("valid boundary date/ts failed: %w", err)
		}
		// Short pre-ADD COLUMN rows: add nullable column drop_me, then drop it cleanly.
		if _, err := wcat.AddColumn(
			t.Context(),
			"alter_short",
			&prql.ColumnDef{Name: "drop_me", Type: prql.TypeText},
			record.NullValue(),
		); err != nil {
			return err
		}
		dropCol, err := prql.Compile(`alter table alter_short drop column drop_me`, wcat.Current())
		if err != nil {
			return err
		}
		return stmt.ExecuteDDL(t.Context(), sctx, dropCol[0])
	})
	if err != nil {
		t.Fatalf("temporal / short row drop column failed: %v", err)
	}

	// > 256 TOASTed rows in DROP TABLE must loop across batches and reclaim all overflow pages.
	bigPayload := strings.Repeat("x", 3000)
	var insBig strings.Builder
	insBig.WriteString("insert big_toast_drop [\n")
	for i := 1; i <= 260; i++ {
		if i > 1 {
			insBig.WriteString(",\n")
		}
		fmt.Fprintf(&insBig, "  { id = %d, payload = %q }", i, bigPayload)
	}
	insBig.WriteString("\n]")
	h.execScript(insBig.String())
	h.execScript(`drop table big_toast_drop`)
	rtx, err := h.p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	if _, err := h.p.VerifyFreeList(t.Context(), rtx); err != nil {
		t.Fatalf("VerifyFreeList after >256 TOAST drop table: %v", err)
	}
}

func TestCoverageBranchesAndTemporalTypes(t *testing.T) {
	h := newHarness(t)
	hooks := &mockFTSHooks{}
	h.execScript(`
create enum Color { red = 1, blue = 2 };
create type Box = { note = text, sz = int };
create table items_cov {
	id = int primary_key autoincrement,
	c = Color,
	tm = time,
	ts = timestamp,
	u = uuid,
	b = blob,
	box = Box,
	big = text
};
create index idx_cov_tm on items_cov { tm } include { u };
create text index fts_cov on items_cov { big };
create text index if not exists fts_cov on items_cov { big };
create index if not exists idx_cov_tm on items_cov { tm };
create view v_cov = (from items_cov | select { id, c });
drop view if exists v_missing;
drop table if exists t_missing;
drop index if exists idx_missing;
drop enum if exists e_missing;
drop type if exists ty_missing;
`, func(s *stmt.StmtContext) {
		s.FTSHooks = hooks
	})

	bigText := strings.Repeat("Z", 2600)
	h.execScript(fmt.Sprintf(`
insert items_cov [
  { c = Color.red, tm = "12:34", ts = "2026-06-15T12:34:56Z", u = "01234567-89ab-cdef-0123-456789abcdef", b = x"deadbeef", box = { note = %q, sz = 7 }, big = %q }
] | returning { id, c, tm, u, box.sz };
from items_cov | filter id == 1 | update { box.sz = 8, big = f"{big}_u" } | returning { id, sum = id + box.sz, neg = -box.sz, is_n = (big == null), c_is = (case [ c == Color.red => 1, true => 2 ]), raw = x"aa", tup = { id, tm }, fmt_s = f"{tm}" };
from items_cov | select { id, big, box } | delete | returning { id, big };
`, bigText, bigText), func(s *stmt.StmtContext) {
		s.FTSHooks = hooks
	})

	// Drop column with TOASTed values & index on dropped column, plus DDL/DML error paths.
	h.execScript(`
create table drop_toast_col { id = int primary_key, drop_tag = text, drop_big = text, keep_val = int };
create index idx_drop_tag on drop_toast_col { drop_tag };
insert drop_toast_col [ { id = 1, drop_tag = "t1", drop_big = ` + fmt.Sprintf("%q", bigText) + `, keep_val = 42 } ];
alter table drop_toast_col drop column drop_tag;
alter table drop_toast_col drop column drop_big;
`)
	kept := h.query(`from drop_toast_col | select { id, keep_val }`)
	if len(kept) != 1 || kept[0][1].Int64() != 42 {
		t.Fatalf("unexpected row after drop toast column: %v", kept)
	}

	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		// Invalid time/timestamp/uuid/enum domain coercions.
		for _, bad := range []*prql.InsertStmt{
			{
				Table:   "items_cov",
				Columns: []string{"tm"},
				Rows:    [][]prql.Expr{{&prql.Literal{Value: "99:99", Type: prql.TypeText}}},
			},
			{
				Table:   "items_cov",
				Columns: []string{"ts"},
				Rows:    [][]prql.Expr{{&prql.Literal{Value: "not-a-ts", Type: prql.TypeText}}},
			},
			{
				Table:   "items_cov",
				Columns: []string{"u"},
				Rows:    [][]prql.Expr{{&prql.Literal{Value: "bad-uuid", Type: prql.TypeText}}},
			},
			{
				Table:   "items_cov",
				Columns: []string{"c"},
				Rows: [][]prql.Expr{
					{&prql.EnumRef{EnumID: 1, TypeName: "Color", Value: 99, Type: prql.TypeEnum}},
				},
			},
		} {
			if _, _, err := stmt.ExecuteDML(t.Context(), sctx, bad); err == nil {
				return fmt.Errorf("expected coercion error for %+v", bad.Columns)
			}
		}
		// Conflict without target on do update & unknown conflict target errors.
		noTargetUpsert := &prql.InsertStmt{
			Table:   "drop_toast_col",
			Columns: []string{"id", "keep_val"},
			Rows: [][]prql.Expr{
				{
					&prql.Literal{Value: int64(1), Type: prql.TypeInt},
					&prql.Literal{Value: int64(2), Type: prql.TypeInt},
				},
			},
			Conflict: &prql.ConflictClause{DoNothing: false},
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, noTargetUpsert); err == nil {
			return errors.New("expected error for do update without conflict target")
		}
		badTarget := &prql.InsertStmt{
			Table:   "drop_toast_col",
			Columns: []string{"id", "keep_val"},
			Rows: [][]prql.Expr{
				{
					&prql.Literal{Value: int64(1), Type: prql.TypeInt},
					&prql.Literal{Value: int64(2), Type: prql.TypeInt},
				},
			},
			Conflict: &prql.ConflictClause{Targets: [][]string{{"nonexistent_col"}}, DoNothing: true},
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, badTarget); err == nil {
			return errors.New("expected error for unknown conflict target")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("coverage branches failed: %v", err)
	}

	// Expression unique index on conflict do nothing, composite unique conflict target,
	// aliased join PK lookup, and returning expressions (Binary/Unary/IsNull/FString/BlobLit/Tuple).
	h.execScript(`
create table expr_idx_t { id = int primary_key, a = int, b = int, tag = text };
create unique index idx_expr_sum on expr_idx_t { (a + b) };
create unique index idx_ab on expr_idx_t { a, b };
insert expr_idx_t [ { id = 1, a = 10, b = 20, tag = "first" } ];
insert expr_idx_t [ { id = 2, a = 15, b = 15, tag = "dup_expr" } ] on conflict do nothing;
drop index idx_expr_sum;
insert expr_idx_t [ { id = 3, a = 10, b = 20, tag = "dup_ab" } ] on conflict { a, b } do nothing;
from expr_idx_t | join r = expr_idx_t (expr_idx_t.id == r.id) | update { tag = f"{tag}_u" } | returning { id, sum = a + b, neg = -a, is_n = (tag == null), raw = x"aa", tup = { a, b } };
from (from expr_idx_t | filter id > 0) | join r = expr_idx_t (this.id == r.id) | select { id, r_tag = r.tag } | delete | returning { id, r_tag };
drop index idx_ab;
drop table expr_idx_t;
drop view v_cov;
drop index fts_cov;
drop index idx_cov_tm;
drop table items_cov;
drop enum Color;
drop type Box;

create type Inner = { x = int, msg = text };
create type Outer = { name = text, inner = Inner };
create table nested_comp { id = int primary_key, out = Outer };
create index idx_nested_name on nested_comp { (text.lower out.name) };
insert nested_comp [ { id = 1, out = { name = "TOP" } } ];
from nested_comp | update { out.inner.x = (out.inner.x ?? 42), out.inner.msg = f"{out.name}_hi" } | returning { id, out.inner.x, out.inner.msg };
insert nested_comp [ { id = 1, out = { name = "V2", inner = { x = 99, msg = "new" } } } ] on conflict id do update { out.inner.x = excluded.out.inner.x + 1 } | returning { id, out.inner.x };
from nested_comp | delete;
drop table nested_comp;
drop type Outer;
drop type Inner;
`, func(s *stmt.StmtContext) {
		s.FTSHooks = hooks
	})

	// Positional pipeline insert fallback + validation error paths in ExecuteDML/ExecuteDDL.
	h.execScript(`
create table p_src { x = int, y = text };
create table p_dst { a = int, b = text };
insert p_src [ { x = 1, y = "hi" } ];
from p_src | insert p_dst;
`)
	pRows := h.query(`from p_dst | select { a, b }`)
	if len(pRows) != 1 || pRows[0][0].Int64() != 1 || pRows[0][1].Text() != "hi" {
		t.Fatalf("positional pipeline insert mismatch: %v", pRows)
	}
	// Non-clustered composite PK do update & PK column update.
	h.execScript(`
create table comp_up { k1 = text, k2 = int, v = int, primary_key { k1, k2 } };
insert comp_up [ { k1 = "a", k2 = 1, v = 10 } ];
insert comp_up [ { k1 = "a", k2 = 1, v = 99 } ] on conflict { k1, k2 } do update { v = excluded.v };
from comp_up | filter k1 == "a" | update { k2 = 2, v = 100 };
drop table comp_up;
`)
	err = h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), nil, nil); err == nil {
			return errors.New("expected nil sctx error")
		}
		if err := stmt.ExecuteDDL(t.Context(), &stmt.StmtContext{RW: rw, WCat: wcat}, nil); err == nil {
			return errors.New("expected nil DDL stmt error")
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), &stmt.StmtContext{RW: rw}, &prql.DeleteStmt{}); err == nil {
			return errors.New("expected nil WCat error")
		}
		if err := stmt.ExecuteDDL(
			t.Context(),
			&stmt.StmtContext{RW: rw, WCat: wcat},
			&prql.DropStmt{Kind: "bogus", Name: "x"},
		); err == nil {
			return errors.New("expected invalid drop kind error")
		}
		cCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, err := stmt.ExecuteDML(
			cCtx,
			&stmt.StmtContext{RW: rw, WCat: wcat},
			&prql.DeleteStmt{},
		); !errors.Is(err, context.Canceled) {
			return fmt.Errorf("expected context.Canceled, got %w", err)
		}
		setOpDel, err := prql.Compile(
			`from p_dst | append (from p_src | select { a = x, b = y }) | delete`,
			wcat.Current(),
		)
		if err == nil {
			if _, _, err := stmt.ExecuteDML(
				t.Context(),
				&stmt.StmtContext{RW: rw, WCat: wcat},
				setOpDel[0],
			); err == nil {
				return errors.New("expected error for SetOp delete without PK")
			}
		}
		pkSetOp, err := prql.Compile(
			`from drop_toast_col | select { id, keep_val } | append (from p_dst | select { id = a, keep_val = a }) | delete`,
			wcat.Current(),
		)
		if err == nil {
			if _, _, err := stmt.ExecuteDML(
				t.Context(),
				&stmt.StmtContext{RW: rw, WCat: wcat},
				pkSetOp[0],
			); err == nil {
				return errors.New("expected error for SetOp delete on PK table")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("validation error checks failed: %v", err)
	}
}

func TestOriginTraceAndReturningStructNullEdgeCases(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
create table ot1 { id = int primary_key, k = int, name = text, val = int };
create table ot2 { id = int primary_key, k = int, name = text };
create table nc_upd { id = int autoincrement, k = int, v = int, primary_key { id, k } };
insert ot1 [
  { id = 1, k = 10, name = "a1", val = 5 },
  { id = 20, k = 999, name = "innocent", val = 50 }
];
insert ot2 [ { id = 2, k = 10, name = "b1" } ];
insert nc_upd [ { id = 1, k = 1, v = 1 } ];
`)

	// Aliased non-PK target column named `id` when true PK is omitted must fail cleanly
	// rather than falling back and deleting row id=10.
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		delSt, err := prql.Compile(
			`from ot1 | join ot2 (ot1.k == ot2.k) | select { id = ot1.k, ot2.id } | delete`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		if _, _, err := stmt.ExecuteDML(t.Context(), sctx, delSt[0]); !errors.Is(err, stmt.ErrInvalidArgument) {
			if err == nil {
				return errors.New("expected ErrInvalidArgument when true PK omitted, got nil")
			}
			return fmt.Errorf("expected ErrInvalidArgument when true PK omitted, got %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("aliased non-PK collision check failed: %v", err)
	}

	// Derive introducing `id = 999` after selecting `t1_id = ot1.id, ot2.id` must append `id`
	// rather than matching `ot2.id` by suffix, preserving target origin on `t1_id`.
	res, _ := h.execScript(`
from ot1 | join ot2 (ot1.k == ot2.k) | select { t1_id = ot1.id, ot2.id } | derive { id = 999 } | delete;
`)
	if len(res) != 1 || res[0].RowsAffected != 1 {
		t.Fatalf("derive after qualified join delete RowsAffected = %+v, want 1", res)
	}
	rem := h.query(`from ot1 | sort id | select { id }`)
	if len(rem) != 1 || rem[0][0].Int64() != 20 {
		t.Fatalf("expected only ot1 row id=20 remaining, got %v", rem)
	}

	// Derive introducing `name = "custom"` when `ot2.name` is present must keep `ot2.name` distinct.
	h.execScript(`insert ot1 [ { id = 1, k = 10, name = "a1", val = 5 } ];`)
	_, retJoin := h.execScript(`
from ot1 | join ot2 (ot1.k == ot2.k) | select { ot1.id, ot2.name } | derive { name = "custom" } | update { val = 77 } | returning { ot2.name, name };
`)
	if len(retJoin) != 1 || len(retJoin[0]) != 1 ||
		retJoin[0][0][0].Text() != "b1" || retJoin[0][0][1].Text() != "custom" {
		t.Fatalf("returning after join+derive mismatch: %v", retJoin)
	}

	// Returning tuple/struct containing nested NULL field must construct cleanly across chunks.
	_, retTup := h.execScript(`
insert ot1 [ { id = 30, k = 30, name = "thirty", val = 3 } ] | returning { tup = { id, inner = { n = null } } };
from ot1 | filter id == 30 | update { k = 31 } | returning { tup = { id, val = (case [ k == 31 => null, true => "x" ]) } };
`)
	if len(retTup) != 2 || len(retTup[0]) != 1 || retTup[0][0][0].Type() != record.TypeStruct ||
		retTup[1][0][0].Type() != record.TypeStruct {
		t.Fatalf("returning tuple with nested null failed: %v", retTup)
	}

	// Updating non-clustered AutoIncrement column to higher explicit value must advance sequence.
	h.execScript(`
from nc_upd | filter k == 1 | update { id = 50 };
insert nc_upd [ { k = 2, v = 2 } ];
`)
	ncRows := h.query(`from nc_upd | sort k | select { k, id }`)
	if len(ncRows) != 2 || ncRows[1][1].Int64() <= 50 {
		t.Fatalf("updated non-clustered autoincrement did not advance sequence past 50: %v", ncRows)
	}
}

func TestViewDMLRejectedCleanly(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
create table vd_base { id = int primary_key, name = text };
insert vd_base [ { id = 1, name = "alice" } ];
create view vd_view = (from vd_base | select { id, name });
`)

	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		dmlCases := []string{
			`insert vd_view [ { id = 2, name = "bob" } ]`,
			`from vd_view | filter id == 1 | update { name = "x" }`,
			`from vd_view | filter id == 1 | delete`,
		}
		for _, src := range dmlCases {
			stmts, err := prql.Compile(src, wcat.Current())
			if err != nil {
				return fmt.Errorf("compile %q: %w", src, err)
			}
			if _, _, err := stmt.ExecuteDML(t.Context(), sctx, stmts[0]); !errors.Is(err, stmt.ErrInvalidArgument) {
				return fmt.Errorf("%q: err = %w, want ErrInvalidArgument", src, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("view DML rejection check failed: %v", err)
	}
}
