package stmt

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

type faultSavepointRW struct {
	pager.PageReadWriter
	savepointErr   error
	rollbackErr    error
	releaseErr     error
	rollbackCalls  int
	releaseCalls   int
	savepointCalls int
}

func (f *faultSavepointRW) Savepoint(ctx context.Context, name string) error {
	f.savepointCalls++
	if f.savepointErr != nil {
		return f.savepointErr
	}
	return f.PageReadWriter.Savepoint(ctx, name)
}

func (f *faultSavepointRW) RollbackTo(ctx context.Context, name string) error {
	f.rollbackCalls++
	if f.rollbackErr != nil {
		return f.rollbackErr
	}
	return f.PageReadWriter.RollbackTo(ctx, name)
}

func (f *faultSavepointRW) ReleaseSavepoint(name string) error {
	f.releaseCalls++
	if f.releaseErr != nil {
		return f.releaseErr
	}
	return f.PageReadWriter.ReleaseSavepoint(name)
}

func openWhiteboxPager(t *testing.T) (*pager.Pager, *catalog.Manager) {
	t.Helper()
	ctx := t.Context()
	p, err := pager.Open(ctx, "stmt_hardening.db", pager.Options{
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
	return p, mgr
}

func TestWithStmtSavepoint_FaultInjection(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("rw_savepoint_error", func(t *testing.T) {
		sentinel := errors.New("rw savepoint boom")
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			frw := &faultSavepointRW{PageReadWriter: rw, savepointErr: sentinel}
			called := false
			got := withStmtSavepoint(ctx, &StmtContext{RW: frw, WCat: wcat, Now: now}, func(_ *execState) error {
				called = true
				return nil
			})
			if !errors.Is(got, sentinel) {
				t.Fatalf("err = %v, want %v", got, sentinel)
			}
			if called {
				t.Fatal("fn should not run when RW.Savepoint fails")
			}
			if frw.rollbackCalls != 0 || frw.releaseCalls != 0 {
				t.Fatalf("unexpected rollback/release calls: %d/%d", frw.rollbackCalls, frw.releaseCalls)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("wcat_savepoint_error_rolls_back_and_releases_rw_on_success", func(t *testing.T) {
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			frw := &faultSavepointRW{PageReadWriter: rw}
			// Zero-value WriteCatalog has nil staged state so WCat.Savepoint fails cleanly.
			badCat := &catalog.WriteCatalog{}
			got := withStmtSavepoint(ctx, &StmtContext{RW: frw, WCat: badCat, Now: now}, func(_ *execState) error {
				t.Fatal("fn must not run when WCat.Savepoint fails")
				return nil
			})
			if got == nil {
				t.Fatal("expected error when WCat.Savepoint fails")
			}
			if frw.rollbackCalls != 1 || frw.releaseCalls != 1 {
				t.Fatalf("rollback/release calls = %d/%d, want 1/1", frw.rollbackCalls, frw.releaseCalls)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("wcat_savepoint_error_skips_rw_release_when_rw_rollback_fails", func(t *testing.T) {
		rbSentinel := errors.New("rw rollback boom")
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			frw := &faultSavepointRW{PageReadWriter: rw, rollbackErr: rbSentinel}
			badCat := &catalog.WriteCatalog{}
			got := withStmtSavepoint(ctx, &StmtContext{RW: frw, WCat: badCat, Now: now}, func(_ *execState) error {
				return nil
			})
			if !errors.Is(got, rbSentinel) {
				t.Fatalf("err = %v, want %v", got, rbSentinel)
			}
			if frw.rollbackCalls != 1 || frw.releaseCalls != 0 {
				t.Fatalf("rollback/release calls = %d/%d, want 1/0", frw.rollbackCalls, frw.releaseCalls)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("fn_error_skips_rw_release_when_rw_rollback_fails", func(t *testing.T) {
		fnSentinel := errors.New("fn boom")
		rbSentinel := errors.New("rw rollback boom")
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			frw := &faultSavepointRW{PageReadWriter: rw, rollbackErr: rbSentinel}
			got := withStmtSavepoint(ctx, &StmtContext{RW: frw, WCat: wcat, Now: now}, func(_ *execState) error {
				return fnSentinel
			})
			if !errors.Is(got, fnSentinel) || !errors.Is(got, rbSentinel) {
				t.Fatalf("err = %v, want joined %v and %v", got, fnSentinel, rbSentinel)
			}
			if frw.rollbackCalls != 1 || frw.releaseCalls != 0 {
				t.Fatalf("rollback/release calls = %d/%d, want 1/0", frw.rollbackCalls, frw.releaseCalls)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rw_release_error_triggers_rollback_and_joins", func(t *testing.T) {
		relSentinel := errors.New("rw release boom")
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			frw := &faultSavepointRW{PageReadWriter: rw, releaseErr: relSentinel}
			got := withStmtSavepoint(ctx, &StmtContext{RW: frw, WCat: wcat, Now: now}, func(_ *execState) error {
				return nil
			})
			if !errors.Is(got, relSentinel) {
				t.Fatalf("err = %v, want %v", got, relSentinel)
			}
			if frw.rollbackCalls != 1 || frw.releaseCalls != 2 {
				t.Fatalf("rollback/release calls = %d/%d, want 1/2", frw.rollbackCalls, frw.releaseCalls)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rw_release_error_with_rw_rollback_error_does_not_re_release", func(t *testing.T) {
		relSentinel := errors.New("rw release boom")
		rbSentinel := errors.New("rw rollback boom")
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			frw := &faultSavepointRW{PageReadWriter: rw, releaseErr: relSentinel, rollbackErr: rbSentinel}
			got := withStmtSavepoint(ctx, &StmtContext{RW: frw, WCat: wcat, Now: now}, func(_ *execState) error {
				return nil
			})
			if !errors.Is(got, relSentinel) || !errors.Is(got, rbSentinel) {
				t.Fatalf("err = %v, want joined %v and %v", got, relSentinel, rbSentinel)
			}
			if frw.rollbackCalls != 1 || frw.releaseCalls != 1 {
				t.Fatalf("rollback/release calls = %d/%d, want 1/1", frw.rollbackCalls, frw.releaseCalls)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("skip_stmt_savepoint_skips_rw_and_wcat_savepoints", func(t *testing.T) {
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			spErr := errors.New("savepoint must not be called")
			frw := &faultSavepointRW{PageReadWriter: rw, savepointErr: spErr}
			// Zero-value WriteCatalog would fail if WCat.Savepoint were invoked.
			badCat := &catalog.WriteCatalog{}
			ran := false
			got := withStmtSavepoint(ctx, &StmtContext{
				RW:                frw,
				WCat:              badCat,
				Now:               now,
				SkipStmtSavepoint: true,
			}, func(_ *execState) error {
				ran = true
				return nil
			})
			if got != nil || !ran {
				t.Fatalf("got=%v ran=%v, want nil and true", got, ran)
			}
			if frw.rollbackCalls != 0 || frw.releaseCalls != 0 {
				t.Fatalf("unexpected rollback/release calls = %d/%d", frw.rollbackCalls, frw.releaseCalls)
			}
			wantErr := errors.New("statement failure")
			gotErr := withStmtSavepoint(ctx, &StmtContext{
				RW:                frw,
				WCat:              badCat,
				Now:               now,
				SkipStmtSavepoint: true,
			}, func(_ *execState) error {
				return wantErr
			})
			if !errors.Is(gotErr, wantErr) || frw.rollbackCalls != 0 || frw.releaseCalls != 0 {
				t.Fatalf("gotErr=%v rollback/release=%d/%d", gotErr, frw.rollbackCalls, frw.releaseCalls)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func runWhiteboxScript(ctx context.Context, sctx *StmtContext, src string) error {
	parsed, err := prql.ParseStatements(src)
	if err != nil {
		return err
	}
	compiler := prql.NewCompiler()
	for _, ps := range parsed {
		irStmt, err := compiler.Lower(ps, sctx.WCat.Current())
		if err != nil {
			return err
		}
		switch s := irStmt.(type) {
		case *ir.InsertStmt, *ir.UpdateStmt, *ir.DeleteStmt:
			op, _, err := ExecuteDML(ctx, sctx, s)
			if err != nil {
				return err
			}
			if op != nil {
				_ = op.Close()
			}
		default:
			if err := ExecuteDDL(ctx, sctx, s); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestDropColumn_LargeLazyDefaultUsesTOAST(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	bigDefault := strings.Repeat("d", 50000)
	extraDefault := strings.Repeat("e", 20000)
	inlinePad := strings.Repeat("p", 1800)
	toastedDrop := strings.Repeat("x", 4000)

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		sctx := &StmtContext{RW: rw, WCat: wcat, Now: now}
		// Combined row after dropping TOASTed drop_me exceeds 65,535 B inline if plain EncodeRow were used.
		src := `
			create table t { id = int primary_key, drop_me = text, pad = text };
			insert t [ { id = 1, drop_me = "` + toastedDrop + `", pad = "` + inlinePad + `" } ];
		`
		if err := runWhiteboxScript(ctx, sctx, src); err != nil {
			return err
		}
		if _, err := wcat.AddColumn(
			ctx, "t", &ir.ColumnDef{Name: "big", Type: ir.TypeText}, record.TextValue(bigDefault),
		); err != nil {
			return err
		}
		if _, err := wcat.AddColumn(
			ctx, "t", &ir.ColumnDef{Name: "extra", Type: ir.TypeText}, record.TextValue(extraDefault),
		); err != nil {
			return err
		}
		if err := runWhiteboxScript(ctx, sctx, `alter table t drop column drop_me;`); err != nil {
			return err
		}
		tbl, ok := wcat.Current().Table("t")
		if !ok {
			t.Fatal("table t missing")
		}
		if len(tbl.Columns) != 4 {
			t.Fatalf("column count = %d, want 4", len(tbl.Columns))
		}
		// Verify rewritten row round-trips with intact values.
		sel, err := prql.Compile(
			`from t | delete | returning { id, pad, big, extra }`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		op, _, err := ExecuteDML(ctx, sctx, sel[0])
		if err != nil {
			return err
		}
		defer func() {
			if op != nil {
				_ = op.Close()
			}
		}()
		if err := op.Open(ctx); err != nil {
			return err
		}
		ch, err := op.Next(ctx)
		if err != nil {
			return err
		}
		if ch == nil || ch.LogicalLen() != 1 {
			t.Fatalf("expected 1 returning row, got %v", ch)
		}
		row := make([]record.Value, 4)
		if err := ch.GetRow(0, row); err != nil {
			return err
		}
		if row[0].Int64() != 1 || row[1].Text() != inlinePad ||
			row[2].Text() != bigDefault || row[3].Text() != extraDefault {
			t.Fatalf("round-trip mismatch after drop column: id=%d len(pad)=%d len(big)=%d len(extra)=%d",
				row[0].Int64(), len(row[1].Text()), len(row[2].Text()), len(row[3].Text()))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("drop column with large lazy defaults failed: %v", err)
	}
}

func TestDMLSpool_AggregateRejectedAndSearchScore(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		sctx := &StmtContext{RW: rw, WCat: wcat, Now: now}
		setup := `
			create table nums { id = int primary_key, x = int };
			insert nums [ { id = 1, x = 2 }, { id = 2, x = 1 } ];
			create table docs { id = int primary_key, body = text, score_col = float };
			create text index idx_docs_body on docs { body } tokenizer:words;
			insert docs [
				{ id = 1, body = "alpha beta gamma", score_col = 99.0 },
				{ id = 2, body = "delta epsilon", score_col = 88.0 }
			];
		`
		if err := runWhiteboxScript(ctx, sctx, setup); err != nil {
			return err
		}

		// 1. Aggregate pipeline must NOT fall back to matching output column "id" by name.
		aggStmts, err := prql.Compile(`from nums | aggregate { id = max x } | delete`, wcat.Current())
		if err != nil {
			return err
		}
		_, _, delErr := ExecuteDML(ctx, sctx, aggStmts[0])
		if !errors.Is(delErr, ErrInvalidArgument) || !strings.Contains(delErr.Error(), "not in pipeline output") {
			t.Fatalf("err = %v, want ErrInvalidArgument (not in pipeline output)", delErr)
		}

		// 2a. Search score column shadowing an existing column must be preserved in RETURNING.
		searchStmts, err := prql.Compile(
			`from docs | search "alpha" score:score_col | delete | returning { id, score_col }`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		op, res, err := ExecuteDML(ctx, sctx, searchStmts[0])
		if err != nil {
			return fmtErr("search delete failed", err)
		}
		defer func() {
			if op != nil {
				_ = op.Close()
			}
		}()
		if res.RowsAffected != 1 {
			t.Fatalf("RowsAffected = %d, want 1", res.RowsAffected)
		}
		if err := op.Open(ctx); err != nil {
			return err
		}
		ch, err := op.Next(ctx)
		if err != nil {
			return err
		}
		if ch == nil || ch.LogicalLen() != 1 {
			t.Fatalf("expected 1 returning row, got %v", ch)
		}
		row := make([]record.Value, 2)
		if err := ch.GetRow(0, row); err != nil {
			return err
		}
		if row[0].Int64() != 1 {
			t.Fatalf("returned id = %d, want 1", row[0].Int64())
		}
		if row[1].Type() != record.TypeFloat || row[1].Float64() == 99.0 {
			t.Fatalf("returned score_col = %v, want BM25 score instead of table value 99.0", row[1])
		}

		// 2b. New search score column (append path) must also work in RETURNING.
		newScoreStmts, err := prql.Compile(
			`from docs | search "delta" score:rank | delete | returning { id, rank }`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		op2, res2, err := ExecuteDML(ctx, sctx, newScoreStmts[0])
		if err != nil {
			return fmtErr("search new-score delete failed", err)
		}
		defer func() {
			if op2 != nil {
				_ = op2.Close()
			}
		}()
		if res2.RowsAffected != 1 {
			t.Fatalf("new-score RowsAffected = %d, want 1", res2.RowsAffected)
		}
		if err := op2.Open(ctx); err != nil {
			return err
		}
		ch2, err := op2.Next(ctx)
		if err != nil {
			return err
		}
		if ch2 == nil || ch2.LogicalLen() != 1 {
			t.Fatalf("expected 1 new-score returning row, got %v", ch2)
		}
		if err := ch2.GetRow(0, row); err != nil {
			return err
		}
		if row[0].Int64() != 2 || row[1].Type() != record.TypeFloat {
			t.Fatalf("new-score returned (%v, %v), want (2, float)", row[0], row[1])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func fmtErr(msg string, err error) error {
	return errors.Join(errors.New(msg), err)
}

func TestReturningBuilder_DynamicStructComplementaryNullsWideningAndWorkMem(t *testing.T) {
	t.Run("complementary_nulls_and_recursive_widening_multibatch", func(t *testing.T) {
		mem := eval.NewMemoryAccount(16*1024*1024, nil)
		st := &execState{
			ctx:  t.Context(),
			sctx: &StmtContext{},
			mem:  mem,
			now:  time.Now(),
		}
		ct, ds := sanitizeReturningType(eval.ColumnType{Type: record.TypeStruct})
		rb := &returningBuilder{
			st:        st,
			assigns:   []ir.Assignment{{Name: "s", Value: &ir.Param{Index: 1}}},
			evals:     make([]*eval.ExprEvaluator, 1),
			outSchema: []eval.ColumnType{ct},
			dyn:       []returningDynState{ds},
		}
		defer rb.close()

		ev, err := eval.NewExprEvaluator(&ir.Param{Index: 1}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rb.evals[0] = ev

		add := func(v record.Value) {
			t.Helper()
			st.sctx.Params = eval.Params{v}
			if err := rb.addRow(nil); err != nil {
				t.Fatalf("addRow(%v): %v", v, err)
			}
		}

		// Batch 1: first row resolves field 0 = int, field 1 = null (still dynamic).
		add(record.StructValue([]record.Value{record.IntValue(10), record.NullValue()}))
		for range eval.DefaultBatchSize {
			add(record.StructValue([]record.Value{record.IntValue(20), record.NullValue()}))
		}
		// Batch 2: complementary null resolves field 1 = text without clobbering field 0 = int.
		add(record.StructValue([]record.Value{record.NullValue(), record.TextValue("x")}))
		// Later row widens nested field 0 from int to float across flushed and buffered rows.
		add(record.StructValue([]record.Value{record.FloatValue(2.5), record.TextValue("y")}))

		op, err := rb.build()
		if err != nil {
			t.Fatalf("rb.build: %v", err)
		}
		defer func() { _ = op.Close() }()

		sch := op.Schema()
		if sch[0].Type != record.TypeStruct || len(sch[0].StructFields) != 2 {
			t.Fatalf("schema = %+v, want 2-field struct", sch)
		}
		if sch[0].StructFields[0].Type != record.TypeFloat || sch[0].StructFields[1].Type != record.TypeText {
			t.Fatalf("struct fields = %+v, want (float, text)", sch[0].StructFields)
		}

		// Read back every row across both batches and verify widened floats and preserved NULLs.
		if err := op.Open(t.Context()); err != nil {
			t.Fatalf("op.Open: %v", err)
		}
		var got []record.Value
		rowBuf := make([]record.Value, 1)
		for {
			ch, err := op.Next(t.Context())
			if err != nil {
				t.Fatalf("op.Next: %v", err)
			}
			if ch == nil {
				break
			}
			for r := range ch.LogicalLen() {
				if err := ch.GetRow(r, rowBuf); err != nil {
					t.Fatalf("GetRow(%d): %v", r, err)
				}
				got = append(got, rowBuf[0])
			}
		}
		wantTotal := eval.DefaultBatchSize + 3
		if len(got) != wantTotal {
			t.Fatalf("row count = %d, want %d", len(got), wantTotal)
		}
		if fs := got[0].StructFields(); fs[0].Type() != record.TypeFloat || fs[0].Float64() != 10.0 || !fs[1].IsNull() {
			t.Fatalf("row[0] = %+v, want {10.0, NULL}", fs)
		}
		if fs := got[1].StructFields(); fs[0].Type() != record.TypeFloat || fs[0].Float64() != 20.0 || !fs[1].IsNull() {
			t.Fatalf("row[1] = %+v, want {20.0, NULL}", fs)
		}
		if fs := got[wantTotal-2].StructFields(); !fs[0].IsNull() || fs[1].Text() != "x" {
			t.Fatalf("row[%d] = %+v, want {NULL, x}", wantTotal-2, fs)
		}
		if fs := got[wantTotal-1].StructFields(); fs[0].Type() != record.TypeFloat ||
			fs[0].Float64() != 2.5 || fs[1].Text() != "y" {
			t.Fatalf("row[%d] = %+v, want {2.5, y}", wantTotal-1, fs)
		}
		if err := op.Close(); err != nil {
			t.Fatalf("op.Close: %v", err)
		}
		if mem.Used() != 0 {
			t.Fatalf("mem.Used() after op.Close = %d, want 0", mem.Used())
		}
	})

	t.Run("workmem_reserved_before_flush_and_released_on_close", func(t *testing.T) {
		mem := eval.NewMemoryAccount(4096, nil)
		st := &execState{
			ctx:  t.Context(),
			sctx: &StmtContext{},
			mem:  mem,
			now:  time.Now(),
		}
		ev, err := eval.NewExprEvaluator(&ir.Param{Index: 1}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rb := &returningBuilder{
			st:        st,
			assigns:   []ir.Assignment{{Name: "p", Value: &ir.Param{Index: 1}}},
			evals:     []*eval.ExprEvaluator{ev},
			outSchema: []eval.ColumnType{{Type: record.TypeText, Nullable: true}},
			dyn:       []returningDynState{{}},
		}
		st.sctx.Params = eval.Params{record.TextValue(strings.Repeat("a", 1500))}
		if err := rb.addRow(nil); err != nil {
			t.Fatalf("row 0 addRow failed: %v", err)
		}
		if mem.Used() <= 0 {
			t.Fatalf("mem.Used() = %d after buffering row, want > 0", mem.Used())
		}
		if err := rb.addRow(nil); err != nil {
			t.Fatalf("row 1 addRow failed: %v", err)
		}
		// Third 1500B row exceeds the 4096B WorkMem cap before flushBatch runs.
		if err := rb.addRow(nil); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
			t.Fatalf("err = %v, want ErrMemoryLimitExceeded", err)
		}
		rb.close()
		if mem.Used() != 0 {
			t.Fatalf("mem.Used() = %d, want 0", mem.Used())
		}
	})

	t.Run("rebuild_flushed_chunks_respects_ctx_cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		mem := eval.NewMemoryAccount(16*1024*1024, nil)
		st := &execState{
			ctx:  ctx,
			sctx: &StmtContext{},
			mem:  mem,
			now:  time.Now(),
		}
		ev, err := eval.NewExprEvaluator(&ir.Param{Index: 1}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rb := &returningBuilder{
			st:        st,
			assigns:   []ir.Assignment{{Name: "n", Value: &ir.Param{Index: 1}}},
			evals:     []*eval.ExprEvaluator{ev},
			outSchema: []eval.ColumnType{{Type: record.TypeInt, Nullable: true}},
			dyn:       []returningDynState{{}},
		}

		st.sctx.Params = eval.Params{record.IntValue(1)}
		for range eval.DefaultBatchSize {
			if err := rb.addRow(nil); err != nil {
				rb.close()
				t.Fatal(err)
			}
		}
		cancel()
		st.sctx.Params = eval.Params{record.FloatValue(1.5)}
		if err := rb.addRow(nil); !errors.Is(err, context.Canceled) {
			rb.close()
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		rb.close()
		if mem.Used() != 0 {
			t.Fatalf("mem.Used() after cancel+close = %d, want 0", mem.Used())
		}
	})
}
