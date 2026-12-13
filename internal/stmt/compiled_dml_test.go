package stmt

import (
	"errors"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func TestCompiledDMLInsertConflictUpdateDeleteAndConcurrentReuse(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "compiled_dml.db", pager.Options{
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

	var checkCache CheckCache
	execDDL := func(src string) {
		t.Helper()
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			ps, err := prql.ParseStatements(src)
			if err != nil {
				return err
			}
			st, err := prql.NewCompiler().Lower(ps[0], wcat.Current())
			if err != nil {
				return err
			}
			return ExecuteDDL(ctx, &StmtContext{RW: rw, WCat: wcat, Now: time.Unix(0, 0).UTC()}, st)
		}); err != nil {
			t.Fatalf("DDL %q: %v", src, err)
		}
	}

	execDDL(`create table items { id = int primary_key, qty = int default 1, note = text }`)

	compileOne := func(cat *catalog.Catalog, src string) *CompiledDML {
		t.Helper()
		ps, err := prql.ParseStatements(src)
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		st, err := prql.NewCompiler().Lower(ps[0], cat)
		if err != nil {
			t.Fatalf("lower %q: %v", src, err)
		}
		cd, err := CompileDML(cat, st)
		if err != nil {
			t.Fatalf("CompileDML %q: %v", src, err)
		}
		return cd
	}

	var compiledIns *CompiledDML
	r0, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	cat0, err := mgr.CatalogForReadTx(ctx, r0)
	_ = r0.Close()
	if err != nil {
		t.Fatalf("CatalogForReadTx: %v", err)
	}
	compiledIns = compileOne(cat0,
		`insert items [{id = $1, qty = $2, note = "ok"}] `+
			`on conflict id do update { qty = excluded.qty + items.qty } filter items.qty < 10 `+
			`| returning { id, qty }`,
	)

	// Run insert, conflict update, and filtered-out conflict update via CompiledDML.
	runCompiled := func(cd *CompiledDML, params exec.Params) (ExecResult, [][]record.Value) {
		t.Helper()
		var res ExecResult
		var outRows [][]record.Value
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			sctx := &StmtContext{
				RW:     rw,
				WCat:   wcat,
				Params: params,
				Now:    time.Unix(0, 0).UTC(),
				Checks: &checkCache,
			}
			op, r, err := ExecuteCompiledDML(ctx, sctx, cd)
			if err != nil {
				return err
			}
			res = r
			if op != nil {
				if err := op.Open(ctx); err != nil {
					_ = op.Close()
					return err
				}
				for {
					ch, err := op.Next(ctx)
					if err != nil {
						_ = op.Close()
						return err
					}
					if ch == nil {
						break
					}
					rowBuf := make([]record.Value, len(op.Schema()))
					for i := range ch.LogicalLen() {
						if err := ch.GetRow(i, rowBuf); err != nil {
							_ = op.Close()
							return err
						}
						cloned := make([]record.Value, len(rowBuf))
						for j := range rowBuf {
							cloned[j] = rowBuf[j].Clone()
						}
						outRows = append(outRows, cloned)
					}
				}
				_ = op.Close()
			}
			return nil
		}); err != nil {
			t.Fatalf("ExecuteCompiledDML: %v", err)
		}
		return res, outRows
	}

	res, rows := runCompiled(compiledIns, exec.Params{record.IntValue(1), record.IntValue(5)})
	if res.RowsAffected != 1 || len(rows) != 1 || rows[0][1].Int64() != 5 {
		t.Fatalf("initial insert = res=%+v rows=%+v", res, rows)
	}
	res, rows = runCompiled(compiledIns, exec.Params{record.IntValue(1), record.IntValue(6)})
	if res.RowsAffected != 1 || len(rows) != 1 || rows[0][1].Int64() != 11 {
		t.Fatalf("conflict update = res=%+v rows=%+v", res, rows)
	}
	// items.qty == 11 >= 10 -> filter rejects update cleanly.
	res, rows = runCompiled(compiledIns, exec.Params{record.IntValue(1), record.IntValue(3)})
	if res.RowsAffected != 0 || len(rows) != 0 {
		t.Fatalf("filtered conflict = res=%+v rows=%+v", res, rows)
	}

	compiledUpd := compileOne(cat0, `from items | filter id == $1 | update { qty = qty + $2 }`)
	res, _ = runCompiled(compiledUpd, exec.Params{record.IntValue(1), record.IntValue(4)})
	if res.RowsAffected != 1 {
		t.Fatalf("compiled update RowsAffected = %d, want 1", res.RowsAffected)
	}

	compiledDel := compileOne(cat0, `from items | filter id == $1 | delete`)
	res, _ = runCompiled(compiledDel, exec.Params{record.IntValue(1)})
	if res.RowsAffected != 1 {
		t.Fatalf("compiled delete RowsAffected = %d, want 1", res.RowsAffected)
	}

	// Concurrent execution sharing the immutable *CompiledDML stays race-free.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 10 {
				id := int64(100 + g*10 + i)
				r, _ := runCompiled(compiledIns, exec.Params{record.IntValue(id), record.IntValue(2)})
				if r.RowsAffected != 1 {
					t.Errorf("concurrent insert id=%d affected=%d", id, r.RowsAffected)
					return
				}
			}
		})
	}
	wg.Wait()

	// SchemaEpoch change or uncommitted DDL must return ErrStalePlan cleanly rather than
	// executing a stale lowered AST against a changed schema.
	execDDL(`alter table items add extra = int default 42`)
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		_, _, execErr := ExecuteCompiledDML(ctx, &StmtContext{
			RW:     rw,
			WCat:   wcat,
			Params: exec.Params{record.IntValue(999), record.IntValue(1)},
			Now:    time.Unix(0, 0).UTC(),
		}, compiledIns)
		if !errors.Is(execErr, ErrStalePlan) {
			t.Fatalf("stale ExecuteCompiledDML err = %v, want ErrStalePlan", execErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("stale check Update: %v", err)
	}
}
