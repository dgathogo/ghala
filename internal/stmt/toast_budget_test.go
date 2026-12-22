package stmt

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func TestDetoastValueBudgetedAndStmtPaths(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "stmt_toast_budget.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: 8 * 1024 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := catalog.Load(ctx, rtx)
	_ = rtx.Close()
	if err != nil {
		t.Fatal(err)
	}

	bigText := strings.Repeat("x", 8000)
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		for _, ddl := range []string{
			`create type box = { label = text, data = text }`,
			`create table docs { id = int primary_key, body = text check (body != ""), payload = box }`,
		} {
			stmts, err := prql.Compile(ddl, wcat.Current())
			if err != nil {
				return err
			}
			if err := ExecuteDDL(ctx, &StmtContext{
				RW: rw, WCat: wcat, Mem: eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil),
			}, stmts[0]); err != nil {
				return err
			}
		}

		// Insert a row with TOASTed body and TOASTed composite payload.
		insStmts, err := prql.Compile(
			`insert docs [ { id = 1, body = "`+bigText+`", payload = { label = "a", data = "`+bigText+`" } } ]`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		if _, _, err := ExecuteDML(ctx, &StmtContext{
			RW: rw, WCat: wcat, Mem: eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil),
		}, insStmts[0]); err != nil {
			return err
		}

		tbl, _ := wcat.Current().Table("docs")
		schema := tbl.RecordSchema()
		bt := btree.Table{Root: tbl.RootPageID, MaxValueBytes: 0}
		rowBytes, found, err := bt.GetInto(ctx, rw, 1, nil)
		if err != nil || !found {
			t.Fatalf("bt.GetInto(1) = (%v, %v)", found, err)
		}
		rawVals, err := record.DecodeRow(rowBytes, schema, nil)
		if err != nil {
			return err
		}
		if !rawVals[1].IsToast() || !rawVals[2].IsToast() {
			t.Fatalf("expected body and payload to be TOASTed: body=%v payload=%v",
				rawVals[1].IsToast(), rawVals[2].IsToast())
		}

		// 1. detoastValueBudgeted enforces effMax -> ErrValueTooLarge.
		memOK := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		if _, _, err := detoastValueBudgeted(ctx, rw, memOK, schema.Column(1), rawVals[1], 1024); !errors.Is(
			err, record.ErrValueTooLarge,
		) {
			t.Fatalf("detoastValueBudgeted oversized err = %v, want ErrValueTooLarge", err)
		}
		if memOK.Used() != 0 {
			t.Fatalf("memOK leaked %d bytes", memOK.Used())
		}

		// 2. detoastSliceIfReferenced enforces tight WorkMem and leaves Used() == 0.
		tight := eval.NewMemoryAccount(512, nil)
		refBody := []ir.Expr{&ir.ColumnRef{Name: "body", Index: 1}}
		if _, _, err := detoastSliceIfReferenced(ctx, rw, tight, schema, rawVals, refBody, 0); !errors.Is(
			err, eval.ErrMemoryLimitExceeded,
		) {
			t.Fatalf("detoastSliceIfReferenced tight err = %v, want ErrMemoryLimitExceeded", err)
		}
		if tight.Used() != 0 {
			t.Fatalf("tight leaked %d bytes after detoastSliceIfReferenced", tight.Used())
		}

		// 3. detoastSingleCol enforces tight WorkMem and leaves Used() == 0.
		if _, _, err := detoastSingleCol(ctx, rw, tight, schema, 1, rawVals[1], 0); !errors.Is(
			err, eval.ErrMemoryLimitExceeded,
		) {
			t.Fatalf("detoastSingleCol tight err = %v, want ErrMemoryLimitExceeded", err)
		}
		if tight.Used() != 0 {
			t.Fatalf("tight leaked %d bytes after detoastSingleCol", tight.Used())
		}

		// 4. validateTableChecks enforces tight WorkMem and leaves Used() == 0.
		tablePRQL, err := wcat.Current().Schema("docs")
		if err != nil {
			return err
		}
		st := &execState{
			ctx:           ctx,
			sctx:          &StmtContext{RW: rw, WCat: wcat, Mem: tight},
			mem:           tight,
			maxValueBytes: record.DefaultMaxValueBytes,
		}
		if err := validateTableChecks(st, wcat.Current(), tbl, tablePRQL, rawVals); !errors.Is(
			err, eval.ErrMemoryLimitExceeded,
		) {
			t.Fatalf("validateTableChecks tight err = %v, want ErrMemoryLimitExceeded", err)
		}
		if tight.Used() != 0 {
			t.Fatalf("tight leaked %d bytes after validateTableChecks", tight.Used())
		}

		// 5. applyResolvedAssignmentToRow enforces tight WorkMem on composite TOAST update.
		rowCopy := append([]record.Value(nil), rawVals...)
		litExpr := &ir.Literal{Value: "b", Type: ir.TypeText}
		if rel, err := applyResolvedAssignmentToRow(
			st, wcat.Current(), tbl, rowCopy, 2, []string{"label"}, litExpr, nil, nil, &eval.EvalContext{Mem: tight},
		); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
			if rel != nil {
				rel()
			}
			t.Fatalf("applyResolvedAssignmentToRow tight err = %v, want ErrMemoryLimitExceeded", err)
		}
		if tight.Used() != 0 {
			t.Fatalf("tight leaked %d bytes after applyResolvedAssignmentToRow", tight.Used())
		}

		// 6. ON CONFLICT ... DO UPDATE referencing TOASTed body fails cleanly under tight WorkMem.
		updStmts, err := prql.Compile(
			`insert docs [ { id = 1, body = "short", payload = { label = "a", data = "s" } } ] `+
				`on conflict id do update { body = docs.body }`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}
		if _, _, err := ExecuteDML(ctx, &StmtContext{RW: rw, WCat: wcat, Mem: tight}, updStmts[0]); !errors.Is(
			err, eval.ErrMemoryLimitExceeded,
		) {
			t.Fatalf("ON CONFLICT DO UPDATE tight err = %v, want ErrMemoryLimitExceeded", err)
		}
		if tight.Used() != 0 {
			t.Fatalf("tight leaked %d bytes after ON CONFLICT DO UPDATE", tight.Used())
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
