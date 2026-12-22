package exec_test

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/fts"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestFTSSearchTOASTEnforcesWorkMem(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, int64(pager.MinCacheFrames)*page.PageSize)

	bigBody := "jazz " + strings.Repeat("melody ", 7000) // ~49 KiB -> TOASTed
	var cat *catalog.Catalog
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		bt, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		wordsID, err := ftsindex.Create(ctx, rw, ftsindex.Config{
			Tokenizer:  fts.TokenizerWords,
			FieldCount: 1,
		})
		if err != nil {
			return err
		}
		b := catalog.NewBuilder(1, page.ID(1))
		if err := b.AddTable(catalog.TableDef{
			Name:        "docs",
			RootPageID:  bt.Root,
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", ColumnID: 1, Type: ir.TypeInt, PrimaryKey: true},
				{Name: "body", ColumnID: 2, Type: ir.TypeText, Nullable: false},
			},
			TextIndexes: []catalog.TextIndexDef{
				{
					Name:       "docs_fts",
					TableName:  "docs",
					RootPageID: wordsID,
					Columns:    []string{"body"},
					Tokenizer:  "words",
				},
			},
		}); err != nil {
			return err
		}
		cat, err = b.Build()
		if err != nil {
			return err
		}
		tbl, _ := cat.Table("docs")
		rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, tbl.RecordSchema(), []record.Value{
			record.IntValue(1),
			record.TextValue(bigBody),
		}, 0, nil)
		if err != nil {
			return err
		}
		if err := bt.Insert(ctx, rw, 1, rb); err != nil {
			return err
		}
		return ftsindex.FlushSegment(ctx, rw, wordsID, []ftsindex.Document{
			{RowKey: 1, Fields: []string{bigBody}},
		}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	pipe, err := prql.CompileQuery(`from docs | search "jazz" | select { id, body }`, cat)
	if err != nil {
		t.Fatalf("CompileQuery: %v", err)
	}
	phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("OptimizeQuery: %v", err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	// Large enough for Open (hit list + 1024-row output chunk), too small for the ~49 KiB TOAST body.
	mem := eval.NewMemoryAccount(40<<10, nil)
	op, err := cp.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: cat, Mem: mem})
	if err != nil {
		t.Fatalf("NewExecution: %v", err)
	}
	if err := op.Open(ctx); err != nil {
		_ = op.Close()
		t.Fatalf("Open: %v", err)
	}
	_, err = op.Next(ctx)
	_ = op.Close()
	if !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("FTSSearch Next with tight WorkMem err = %v, want ErrMemoryLimitExceeded", err)
	}
	if mem.Used() != 0 {
		t.Fatalf("WorkMem leaked %d bytes", mem.Used())
	}
}

func TestIndexTruncCheckTOASTBudgetAndColumnSkipping(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, int64(pager.MinCacheFrames)*page.PageSize)

	basePrefix := strings.Repeat("a", record.MaxIndexKeyBytes-4) // 1896 bytes
	idxKey := basePrefix + "p"                                   // 1897 bytes (fits index key limit)
	hitBody := idxKey + strings.Repeat("z", 12_000)              // ~13.9 KiB -> TOASTed in table
	longBound := idxKey + strings.Repeat("x", 100)               // >1900B -> triggers truncCheck
	bigUnref := strings.Repeat("u", 60_000)

	var cat *catalog.Catalog
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		bt, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		btExpr, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		idxBodyBT, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		idxExprBT, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}

		lowerBodyExpr := &ir.Call{
			Func: "text.lower",
			Args: []ir.CallArg{{
				Value: &ir.ColumnRef{Name: "body", Segments: []string{"body"}, Index: 1, Type: ir.TypeText},
			}},
			Type: ir.TypeText,
		}
		b := catalog.NewBuilder(1, page.ID(1))
		if err := b.AddTable(catalog.TableDef{
			Name:        "items",
			RootPageID:  bt.Root,
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", ColumnID: 1, Type: ir.TypeInt, PrimaryKey: true},
				{Name: "body", ColumnID: 2, Type: ir.TypeText},
				{Name: "tag", ColumnID: 3, Type: ir.TypeInt},
			},
			Indexes: []catalog.IndexDef{
				{
					Name:       "idx_body",
					TableName:  "items",
					RootPageID: idxBodyBT.Root,
					Keys:       []catalog.IndexKeyDef{{ColumnName: "body", Segments: []string{"body"}}},
				},
			},
		}); err != nil {
			return err
		}
		if err := b.AddTable(catalog.TableDef{
			Name:        "items_expr",
			RootPageID:  btExpr.Root,
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", ColumnID: 1, Type: ir.TypeInt, PrimaryKey: true},
				{Name: "body", ColumnID: 2, Type: ir.TypeText},
				{Name: "extra", ColumnID: 3, Type: ir.TypeText},
				{Name: "tag", ColumnID: 4, Type: ir.TypeInt},
			},
			Indexes: []catalog.IndexDef{
				{
					Name:       "idx_lower_body",
					TableName:  "items_expr",
					RootPageID: idxExprBT.Root,
					Keys: []catalog.IndexKeyDef{{
						Expr:     lowerBodyExpr,
						ExprText: "text.lower body",
					}},
				},
			},
		}); err != nil {
			return err
		}
		cat, err = b.Build()
		if err != nil {
			return err
		}
		tbl, _ := cat.Table("items")
		rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, tbl.RecordSchema(), []record.Value{
			record.IntValue(1),
			record.TextValue(hitBody),
			record.IntValue(42),
		}, 0, nil)
		if err != nil {
			return err
		}
		if err := bt.Insert(ctx, rw, 1, rb); err != nil {
			return err
		}
		tblExpr, _ := cat.Table("items_expr")
		rbExpr, _, err := record.EncodeRowWithTOASTTo(ctx, rw, tblExpr.RecordSchema(), []record.Value{
			record.IntValue(1),
			record.TextValue(hitBody),
			record.TextValue(bigUnref),
			record.IntValue(7),
		}, 0, nil)
		if err != nil {
			return err
		}
		if err := btExpr.Insert(ctx, rw, 1, rbExpr); err != nil {
			return err
		}
		spec := []record.KeyColumnSpec{{Type: record.TypeText}}
		kb, err := record.EncodeKey(nil, spec, []record.Value{record.TextValue(idxKey)})
		if err != nil {
			return err
		}
		if err := idxBodyBT.Insert(ctx, rw, kb, false, 1, nil); err != nil {
			return err
		}
		ke, err := record.EncodeKey(nil, spec, []record.Value{record.TextValue(strings.ToLower(idxKey))})
		if err != nil {
			return err
		}
		return idxExprBT.Insert(ctx, rw, ke, false, 1, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	// 1. Single-column truncated check on TOASTed `body` enforces WorkMem budget.
	t.Run("single_col_tight_workmem", func(t *testing.T) {
		query := `from items | filter body >= "` + longBound + `" | select { id, tag }`
		pipe, err := prql.CompileQuery(query, cat)
		if err != nil {
			t.Fatalf("CompileQuery: %v", err)
		}
		phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{Catalog: cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		mem := eval.NewMemoryAccount(10<<10, nil)
		op, err := cp.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: cat, Mem: mem})
		if err != nil {
			t.Fatalf("NewExecution: %v", err)
		}
		if err := op.Open(ctx); err != nil {
			_ = op.Close()
			t.Fatalf("Open: %v", err)
		}
		openUsed := mem.Used()
		ch, err := op.Next(ctx)
		peak := mem.Peak()
		_ = op.Close()
		if !errors.Is(err, eval.ErrMemoryLimitExceeded) {
			t.Fatalf(
				"single-col truncCheck err = %v (ch=%v, openUsed=%d, peak=%d), want ErrMemoryLimitExceeded\nplan:\n%s",
				err, ch, openUsed, peak, cp.Explain(),
			)
		}
		if mem.Used() != 0 {
			t.Fatalf("WorkMem leaked %d bytes", mem.Used())
		}
	})

	// 2. Expression index truncCheck (`text.lower body`) skips unreferenced 60_000B `extra` TOAST column,
	//    succeeding with a 48 KiB WorkMem budget (fits Open + ~14 KiB `body` + lowered copy, cannot fit 60_000B `extra`).
	t.Run("expr_skips_unreferenced_toast", func(t *testing.T) {
		lowerBound := strings.ToLower(longBound)
		query := `from items_expr | filter (text.lower body) >= "` + lowerBound + `" | select { id, tag }`
		pipe, err := prql.CompileQuery(query, cat)
		if err != nil {
			t.Fatalf("CompileQuery: %v", err)
		}
		phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{Catalog: cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		mem := eval.NewMemoryAccount(48<<10, nil)
		op, err := cp.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: cat, Mem: mem})
		if err != nil {
			t.Fatalf("NewExecution: %v", err)
		}
		if err := op.Open(ctx); err != nil {
			_ = op.Close()
			t.Fatalf("Open: %v", err)
		}
		ch, err := op.Next(ctx)
		_ = op.Close()
		if err != nil {
			t.Fatalf("expr truncCheck unexpectedly failed: %v", err)
		}
		if ch == nil || ch.Len != 1 {
			t.Fatalf("expr truncCheck chunk = %v, want 1 row\nplan:\n%s", ch, cp.Explain())
		}
		if mem.Used() != 0 {
			t.Fatalf("WorkMem leaked %d bytes", mem.Used())
		}
	})
}
