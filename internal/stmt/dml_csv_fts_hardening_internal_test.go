package stmt

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestUpdate_UniqueAndPKMoveCollisionsRollback(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	big1 := strings.Repeat("a", 3000)
	big2 := strings.Repeat("b", 3000)

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		sctx := &StmtContext{RW: rw, WCat: wcat, Now: now}
		setup := `
			create table u { id = int primary_key, email = text unique, body = text };
			insert u [
				{ id = 1, email = "a@x", body = "` + big1 + `" },
				{ id = 2, email = "b@x", body = "` + big2 + `" }
			];
		`
		if err := runWhiteboxScript(ctx, sctx, setup); err != nil {
			return err
		}

		// 1. Secondary UNIQUE index collision.
		if err := runWhiteboxScript(
			ctx, sctx, `from u | filter id == 2 | update { email = "a@x" };`,
		); !errors.Is(err, ErrUniqueViolation) {
			t.Fatalf("unique collision err = %v, want ErrUniqueViolation", err)
		}

		// 2. Clustered PK move collision.
		if err := runWhiteboxScript(
			ctx, sctx, `from u | filter id == 2 | update { id = 1 };`,
		); !errors.Is(err, ErrUniqueViolation) {
			t.Fatalf("PK move collision err = %v, want ErrUniqueViolation", err)
		}

		// 3. Multi-row UPDATE failing on row 2 rolls back row 1 (including TOAST).
		if err := runWhiteboxScript(
			ctx, sctx, `from u | sort { id } | update { email = "same@x", body = "short" };`,
		); !errors.Is(err, ErrUniqueViolation) {
			t.Fatalf("multi-row collision err = %v, want ErrUniqueViolation", err)
		}

		// Verify both rows and TOAST payloads are completely intact.
		stmts, err := prql.Compile(`from u | delete | returning { id, email, body }`, wcat.Current())
		if err != nil {
			return err
		}
		op, _, err := ExecuteDML(ctx, sctx, stmts[0])
		if err != nil {
			return err
		}
		defer func() { _ = op.Close() }()
		if err := op.Open(ctx); err != nil {
			return err
		}
		ch, err := op.Next(ctx)
		if err != nil {
			return err
		}
		if ch == nil || ch.LogicalLen() != 2 {
			t.Fatalf("expected 2 intact rows after rollbacks, got %v", ch)
		}
		row := make([]record.Value, 3)
		if err := ch.GetRow(0, row); err != nil {
			return err
		}
		if row[0].Int64() != 1 || row[1].Text() != "a@x" || row[2].Text() != big1 {
			t.Fatalf("row 0 corrupted: id=%d email=%q len(body)=%d", row[0].Int64(), row[1].Text(), len(row[2].Text()))
		}
		if err := ch.GetRow(1, row); err != nil {
			return err
		}
		if row[0].Int64() != 2 || row[1].Text() != "b@x" || row[2].Text() != big2 {
			t.Fatalf("row 1 corrupted: id=%d email=%q len(body)=%d", row[0].Int64(), row[1].Text(), len(row[2].Text()))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBuildSourceMappings_CompositeWidthAndCaseDedup(t *testing.T) {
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
			create type Addr = { city = text, zip = int };
			create table dst { id = int primary_key, addr = Addr };
		`
		if err := runWhiteboxScript(ctx, sctx, setup); err != nil {
			return err
		}
		tbl, _ := wcat.Current().Table("dst")

		// 3 projected composite paths onto 2 table columns must match by name.
		m, err := buildSourceMappings(
			tbl,
			[]string{"id", "city", "zip"},
			[][]string{{"id"}, {"addr", "city"}, {"addr", "zip"}},
		)
		if err != nil {
			t.Fatalf("buildSourceMappings composite expand failed: %v", err)
		}
		if len(m) != 3 || m[0].colIdx != 0 || m[1].colIdx != 1 || m[2].colIdx != 1 {
			t.Fatalf("unexpected mappings: %+v", m)
		}

		// Case-differing duplicate paths must fail dedup and reject width > len(tbl.Columns).
		if _, err := buildSourceMappings(
			tbl,
			[]string{"id", "City", "city"},
			[][]string{{"id"}, {"addr", "City"}, {"addr", "city"}},
		); !errors.Is(err, record.ErrSchemaMismatch) {
			t.Fatalf("case-dup err = %v, want ErrSchemaMismatch", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestInsertOnConflict_NonBoolFilterReturnsTypeMismatch(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		sctx := &StmtContext{RW: rw, WCat: wcat, Now: now}
		if err := runWhiteboxScript(ctx, sctx, `
			create table kv { k = int primary_key, v = text };
			insert kv [ { k = 1, v = "init" } ];
		`); err != nil {
			return err
		}
		stmts, err := prql.Compile(
			`insert kv [ { k = 1, v = "new" } ] on conflict { k } do update { v = excluded.v } filter $1`,
			wcat.Current(),
		)
		if err != nil {
			return err
		}

		sctx.Params = eval.Params{record.TextValue("yes")}
		if _, _, err := ExecuteDML(ctx, sctx, stmts[0]); !errors.Is(err, record.ErrTypeMismatch) {
			t.Fatalf("non-bool filter err = %v, want ErrTypeMismatch", err)
		}

		sctx.Params = eval.Params{record.NullValue()}
		if _, _, err := ExecuteDML(ctx, sctx, stmts[0]); err != nil {
			t.Fatalf("null filter err = %v, want nil (skip update)", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCSV_StrictBoolsAndBounds(t *testing.T) {
	// Order-independent inference: "1" and "true" in either order produce csvKindText.
	for _, data := range []string{"flag\ntrue\n1\n", "flag\n1\ntrue\n", "flag\nT\nF\n", "flag\nt\n0\n"} {
		cols, err := csvInferColumns(t.Context(), strings.NewReader(data), csvOptions{})
		if err != nil {
			t.Fatalf("csvInferColumns(%q): %v", data, err)
		}
		if cols[0].Kind != csvKindText {
			t.Fatalf("data=%q inferred %v, want csvKindText", data, cols[0].Kind)
		}
	}

	// Case-insensitive true/false infers csvKindBool.
	cols, err := csvInferColumns(t.Context(), strings.NewReader("flag\ntrue\nFALSE\n"), csvOptions{})
	if err != nil || cols[0].Kind != csvKindBool {
		t.Fatalf("true/FALSE inferred (%+v, %v), want csvKindBool", cols, err)
	}

	// MaxColumns enforced before allocation.
	if _, err := csvInferColumns(
		t.Context(),
		strings.NewReader("a,b,c\n1,2,3\n"),
		csvOptions{MaxColumns: 2},
	); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("MaxColumns err = %v, want ErrInvalidArgument", err)
	}

	// MaxValueBytes enforced in Pass 1 and Pass 2.
	if _, err := csvInferColumns(
		t.Context(),
		strings.NewReader("a\ntoolong\n"),
		csvOptions{MaxValueBytes: 4},
	); !errors.Is(err, record.ErrValueTooLarge) {
		t.Fatalf("Pass 1 MaxValueBytes err = %v, want ErrValueTooLarge", err)
	}
	if err := csvStreamRows(
		t.Context(),
		strings.NewReader("a\ntoolong\n"),
		[]csvColumn{{Name: "a", Kind: csvKindText}},
		csvOptions{MaxValueBytes: 4},
		func([]record.Value) error { return nil },
	); !errors.Is(err, record.ErrValueTooLarge) {
		t.Fatalf("Pass 2 MaxValueBytes err = %v, want ErrValueTooLarge", err)
	}
	// Non-ASCII long-s "fal\u017fe" must stay text rather than folding to "false".
	if cols, err := csvInferColumns(
		t.Context(),
		strings.NewReader("flag\nfal\u017fe\n"),
		csvOptions{},
	); err != nil || cols[0].Kind != csvKindText {
		t.Fatalf("long-s inferred (%+v, %v), want csvKindText", cols, err)
	}
	err = csvInferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("a\nabcd\n")), nil
		},
		csvOptions{MaxValueBytes: 4},
		nil,
		func([]record.Value) error { return nil },
	)
	if err != nil {
		t.Fatalf("within MaxValueBytes failed: %v", err)
	}
}

func TestValidateAddColumnChecks_PerCheckFastPath(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		sctx := &StmtContext{RW: rw, WCat: wcat, Now: now}
		// Existing table has an unrelated CHECK referencing a TOASTed column.
		bigNote := strings.Repeat("n", 4000)
		if err := runWhiteboxScript(ctx, sctx, `
			create table items {
				id = int primary_key,
				note = text check (note != "")
			};
			insert items [ { id = 1, note = "`+bigNote+`" } ];
		`); err != nil {
			return err
		}

		// Adding a new column with a self-contained CHECK should take the O(1) fast path
		// without detoasting note or scanning the table.
		tightMem := eval.NewMemoryAccount(64, nil)
		sctx.Mem = tightMem
		if _, err := wcat.AddColumn(ctx, "items", &ir.ColumnDef{
			Name:      "qty",
			Type:      ir.TypeInt,
			CheckText: "qty >= 0",
		}, record.IntValue(5)); err != nil {
			return err
		}
		// Verify validateAddColumnChecks takes the O(1) fast path (0 page reads).
		updated, _ := wcat.Current().Table("items")
		crw := &countingRW{PageReadWriter: rw}
		checkState := &execState{
			ctx:  ctx,
			sctx: &StmtContext{RW: crw, WCat: wcat, Now: now},
			mem:  tightMem,
			now:  now,
		}
		tblBT := btree.Table{Root: updated.RootPageID, MaxValueBytes: record.DefaultMaxValueBytes}
		if err := validateAddColumnChecks(checkState, updated, tblBT, record.IntValue(5)); err != nil {
			return err
		}
		if crw.reads != 0 {
			t.Fatalf("validateAddColumnChecks read %d pages, want 0 (O(1) fast path)", crw.reads)
		}
		if err := validateAddColumnChecks(
			checkState, updated, tblBT, record.IntValue(-1),
		); !errors.Is(err, ErrCheckViolation) {
			t.Fatalf("invalid default err = %v, want ErrCheckViolation", err)
		}
		// Verify compiledCheck recorded per-check deps rather than using the table-wide union.
		compiled, err := getTableChecksCached(wcat.Current(), updated, nil)
		if err != nil {
			return err
		}
		var qtyCheck *compiledCheck
		for i := range compiled.checks {
			if compiled.checks[i].name == "chk_items_qty" {
				qtyCheck = &compiled.checks[i]
				break
			}
		}
		if qtyCheck == nil {
			t.Fatal("missing compiled check chk_items_qty")
		}
		if qtyCheck.needAll || (len(qtyCheck.neededCols) > 1 && qtyCheck.neededCols[1]) {
			t.Fatalf("chk_items_qty unexpectedly depends on unrelated column: %+v", qtyCheck.neededCols)
		}
		if !compiled.neededCols[1] {
			t.Fatalf("table-wide union missing unrelated column note: %+v", compiled.neededCols)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFTS_NoOpUpdateSkipsDetoastAndBackfillReservesBeforeDetoast(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	bigBody := strings.Repeat("jazz ", 1500) // ~7500B TOASTed

	err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		sctx := &StmtContext{RW: rw, WCat: wcat, Now: now}
		if err := runWhiteboxScript(ctx, sctx, `
			create table articles {
				id = int primary_key,
				body = text,
				views = int default 0
			};
			create text index idx_art_body on articles { body } tokenizer:words;
			insert articles [ { id = 1, body = "`+bigBody+`", views = 1 } ];
		`); err != nil {
			return err
		}

		// Update non-FTS column with WorkMem smaller than body's TotalByteLen: succeeds only if detoast is skipped.
		tightMem := eval.NewMemoryAccount(4096, nil)
		sctx.Mem = tightMem
		if err := runWhiteboxScript(ctx, sctx, `from articles | filter id == 1 | update { views = 2 };`); err != nil {
			t.Fatalf("non-FTS update under tight WorkMem failed (unexpected detoast?): %v", err)
		}
		if tightMem.Used() != 0 {
			t.Fatalf("tightMem.Used() = %d, want 0", tightMem.Used())
		}

		// Backfill under WorkMem smaller than TotalByteLen fails with ErrMemoryLimitExceeded and releases memory.
		if err := runWhiteboxScript(
			ctx, sctx, `create text index idx_art_tri on articles { body } tokenizer:trigram;`,
		); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
			t.Fatalf("backfill under tight WorkMem err = %v, want ErrMemoryLimitExceeded", err)
		}
		if tightMem.Used() != 0 {
			t.Fatalf("tightMem.Used() after failed backfill = %d, want 0", tightMem.Used())
		}

		// Clustered PK move with a short new body under tight WorkMem succeeds only if oldRawVals detoast is skipped.
		if err := runWhiteboxScript(
			ctx, sctx, `from articles | filter id == 1 | update { id = 2, body = "short" };`,
		); err != nil {
			t.Fatalf("PK move under tight WorkMem failed (unexpected oldRawVals detoast?): %v", err)
		}
		if tightMem.Used() != 0 {
			t.Fatalf("tightMem.Used() after PK move = %d, want 0", tightMem.Used())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCascadeDeleteState_WorkMemAccountingAndSkipNonCascade(t *testing.T) {
	mem := eval.NewMemoryAccount(160, nil)
	s := newCascadeDeleteState(mem)
	defer s.release()

	if err := s.markVisited("orders", 1); err != nil {
		t.Fatalf("first markVisited failed: %v", err)
	}
	used1 := mem.Used()
	if used1 <= 0 {
		t.Fatalf("mem.Used() = %d, want > 0", used1)
	}
	// Duplicate entry does not double-reserve.
	if err := s.markVisited("ORDERS", 1); err != nil {
		t.Fatalf("dup markVisited failed: %v", err)
	}
	if mem.Used() != used1 {
		t.Fatalf("mem.Used() after dup = %d, want %d", mem.Used(), used1)
	}
	// Third distinct entry exceeds 160B cap.
	if err := s.markVisited("orders", 2); err != nil {
		t.Fatalf("second markVisited failed: %v", err)
	}
	if err := s.markVisited("orders", 3); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("third markVisited err = %v, want ErrMemoryLimitExceeded", err)
	}
	s.release()
	if mem.Used() != 0 {
		t.Fatalf("mem.Used() after release = %d, want 0", mem.Used())
	}

	if tableHasIncomingCascade([]catalog.IncomingFK{{FK: catalog.ForeignKeyDef{OnDelete: "restrict"}}}) {
		t.Fatal("restrict FK should not be treated as cascade")
	}
	if !tableHasIncomingCascade([]catalog.IncomingFK{{FK: catalog.ForeignKeyDef{OnDelete: "CASCADE"}}}) {
		t.Fatal("CASCADE FK should be treated as cascade")
	}
}
