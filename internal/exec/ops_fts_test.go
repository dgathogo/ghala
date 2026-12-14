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

func buildExecFTSDB(t *testing.T) *testDB {
	t.Helper()
	ctx := t.Context()
	// Minimum 16-frame Clock pool stresses deadlock freedom between FTS reads and Table lookups!
	p := openTestPager(t, int64(pager.MinCacheFrames)*page.PageSize)

	var (
		bt      btree.Table
		tblRoot page.ID
		wordsID page.ID
		triID   page.ID
		cat     *catalog.Catalog
	)
	type docRow struct {
		id        int64
		title     string
		body      string
		published bool
	}
	rows := []docRow{
		// Top 6 by relevance ("jazz jazz jazz") are unpublished; 7..10 are published!
		{1, "jazz jazz jazz", "jazz jazz jazz bebop", false},
		{2, "jazz jazz", "jazz jazz", false},
		{3, "jazz lounge", "jazz", false},
		{4, "midnight jazz", "jazz", false},
		{5, "jazz club", "blue", false},
		{6, "jazz radio", "station", false},
		{7, "jazz published one", "soul", true},
		{8, "jazz published two", "funk", true},
		{9, "jazz published three", "swing", true},
		{10, "jazz published four", "blues", true},
		// Body-only match + uppercase Jazz for case-sensitive `~` verification!
		{11, "rock station", "pure jazz in body", true},
		{12, "Jazz Capital", "channels and Goroutines rock", true},
		{13, "go storage", "channels and goroutines", true},
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		bt, err = btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = bt.Root
		wordsID, err = ftsindex.Create(ctx, rw, ftsindex.Config{
			Tokenizer:  fts.TokenizerWords,
			FieldCount: 2,
		})
		if err != nil {
			return err
		}
		triID, err = ftsindex.Create(ctx, rw, ftsindex.Config{
			Tokenizer:  fts.TokenizerTrigram,
			FieldCount: 2,
		})
		if err != nil {
			return err
		}

		b := catalog.NewBuilder(1, page.ID(1))
		if err := b.AddTable(catalog.TableDef{
			Name:        "docs",
			RootPageID:  tblRoot,
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "title", Type: ir.TypeText, Nullable: false},
				{Name: "body", Type: ir.TypeText, Nullable: false},
				{Name: "published", Type: ir.TypeBool, Nullable: false},
			},
		}); err != nil {
			return err
		}
		if err := b.AddTextIndex(catalog.TextIndexDef{
			Name:       "idx_docs_words",
			TableName:  "docs",
			RootPageID: wordsID,
			Columns:    []string{"title", "body"},
			Tokenizer:  "words",
		}); err != nil {
			return err
		}
		if err := b.AddTextIndex(catalog.TextIndexDef{
			Name:       "idx_docs_tri",
			TableName:  "docs",
			RootPageID: triID,
			Columns:    []string{"title", "body"},
			Tokenizer:  "trigram",
		}); err != nil {
			return err
		}
		cat, err = b.Build()
		if err != nil {
			return err
		}

		tblDef, _ := cat.Table("docs")
		recSchema := tblDef.RecordSchema()
		ftsDocs := make([]ftsindex.Document, len(rows))
		for i, r := range rows {
			vals := []record.Value{
				record.IntValue(r.id),
				record.TextValue(r.title),
				record.TextValue(r.body),
				record.BoolValue(r.published),
			}
			raw, err := record.EncodeRow(nil, recSchema, vals)
			if err != nil {
				return err
			}
			if err := bt.Insert(ctx, rw, r.id, raw); err != nil {
				return err
			}
			ftsDocs[i] = ftsindex.Document{
				RowKey: r.id,
				Fields: []string{r.title, r.body},
			}
		}
		if err := ftsindex.FlushSegment(ctx, rw, wordsID, ftsDocs, nil); err != nil {
			return err
		}
		return ftsindex.FlushSegment(ctx, rw, triID, ftsDocs, nil)
	}); err != nil {
		t.Fatalf("buildExecFTSDB: %v", err)
	}

	return &testDB{pager: p, cat: cat}
}

func runExecFTSQuery(
	t *testing.T,
	tdb *testDB,
	prqlSrc string,
	mem *eval.MemoryAccount,
	params eval.Params,
) (*exec.CompiledPlan, [][]record.Value) {
	t.Helper()
	pipe, err := prql.CompileQuery(prqlSrc, tdb.cat)
	if err != nil {
		t.Fatalf("CompileQuery(%q): %v", prqlSrc, err)
	}
	phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{
		Catalog: tdb.cat,
		Folder:  execPlanFolder{},
	})
	if err != nil {
		t.Fatalf("OptimizeQuery(%q): %v", prqlSrc, err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("exec.Build(%q): %v", prqlSrc, err)
	}

	ctx := t.Context()
	rtx, err := tdb.pager.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	op, err := cp.NewExecution(&exec.ExecContext{
		PageReader: rtx,
		Catalog:    tdb.cat,
		Mem:        mem,
		Params:     params,
	})
	if err != nil {
		t.Fatalf("NewExecution(%q): %v", prqlSrc, err)
	}
	defer func() { _ = op.Close() }()

	if err := op.Open(ctx); err != nil {
		t.Fatalf("Open(%q): %v", prqlSrc, err)
	}
	var out [][]record.Value
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			t.Fatalf("Next(%q): %v", prqlSrc, err)
		}
		if ch == nil {
			break
		}
		for r := range ch.LogicalLen() {
			physRow := ch.RowIndex(r)
			row := make([]record.Value, len(ch.Cols))
			for c := range ch.Cols {
				row[c] = ch.Cols[c].GetValue(physRow)
			}
			out = append(out, row)
		}
	}
	if err := op.Close(); err != nil {
		t.Fatalf("Close(%q): %v", prqlSrc, err)
	}
	return cp, out
}

func TestExecFTSSearchOnWeightsFilterSafeTopKAndRebind(t *testing.T) {
	tdb := buildExecFTSDB(t)

	// 1. Filter-safe TopK: top 6 scores are unpublished; filter published==true | take 3 MUST still return 3 rows (7,8,9)!
	_, rows1 := runExecFTSQuery(t, tdb,
		`from docs | search "jazz" score:score | filter published == true | sort {-score} | take 3 | select { id }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil), nil)
	if len(rows1) != 3 {
		t.Fatalf("post-filter take 3 returned %d rows, want 3 (got %v)", len(rows1), rows1)
	}
	for _, r := range rows1 {
		id := r[0].Int64()
		if id <= 6 || id == 13 {
			t.Fatalf("unexpected row id %d in filtered top 3", id)
		}
	}

	// 2. Column restriction `on:title` must exclude row 11 (body-only "jazz").
	_, rows2 := runExecFTSQuery(t, tdb,
		`from docs | search "jazz" on:title score:score | select { id }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil), nil)
	for _, r := range rows2 {
		if r[0].Int64() == 11 {
			t.Fatal("on:title returned body-only match row 11")
		}
	}

	// 2b. Overwriting a non-last column (`score:title`, before `body`) must align Columns and ProjectedCols end-to-end!
	_, rowsOverwrite := runExecFTSQuery(t, tdb,
		`from docs | search "jazz" score:title | sort {-title} | take 2 | select { id, title, body }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil), nil)
	if len(rowsOverwrite) != 2 {
		t.Fatalf("score:title overwrite rows = %d, want 2", len(rowsOverwrite))
	}
	if rowsOverwrite[0][1].Type() != record.TypeFloat || rowsOverwrite[0][2].Type() != record.TypeText {
		t.Fatalf("score:title overwrite types = (%s, %s), want (float, text)",
			rowsOverwrite[0][1].Type(), rowsOverwrite[0][2].Type())
	}

	// 3. Rebind parameterized query + strict mode + non-empty results.
	pipeParam, err := prql.CompileQuery(`from docs | search $1 score:score mode:strict | select { id, score }`, tdb.cat)
	if err != nil {
		t.Fatalf("CompileQuery param search: %v", err)
	}
	phys, err := plan.OptimizeQuery(pipeParam, plan.OptimizeOptions{
		Catalog: tdb.cat,
		Folder:  execPlanFolder{},
	})
	if err != nil {
		t.Fatalf("Optimize param search: %v", err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("Build param search: %v", err)
	}
	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	rtx, err := tdb.pager.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	op, err := cp.NewExecution(&exec.ExecContext{
		PageReader: rtx,
		Catalog:    tdb.cat,
		Mem:        mem,
		Params:     []record.Value{record.TextValue("bebop")},
	})
	if err != nil {
		t.Fatalf("NewExecution param: %v", err)
	}
	if err := op.Open(t.Context()); err != nil {
		t.Fatalf("Open bebop: %v", err)
	}
	ch, err := op.Next(t.Context())
	if err != nil || ch == nil || ch.LogicalLen() != 1 {
		t.Fatalf("bebop first chunk = (%v, %v), want 1 row", ch, err)
	}
	if err := op.Rebind([]record.Value{record.TextValue("funk")}); err != nil {
		t.Fatalf("Rebind funk: %v", err)
	}
	if err := op.Open(t.Context()); err != nil {
		t.Fatalf("Open funk: %v", err)
	}
	ch2, err := op.Next(t.Context())
	if err != nil || ch2 == nil || ch2.LogicalLen() != 1 {
		t.Fatalf("funk chunk = (%v, %v), want 1 row", ch2, err)
	}
	// Rebind NULL query returns 0 rows without error.
	if err := op.Rebind([]record.Value{record.NullValue()}); err != nil {
		t.Fatalf("Rebind null: %v", err)
	}
	if err := op.Open(t.Context()); err != nil {
		t.Fatalf("Open null: %v", err)
	}
	if chNull, err := op.Next(t.Context()); err != nil || chNull != nil {
		t.Fatalf("null search chunk = (%v, %v), want (nil, nil)", chNull, err)
	}
	_ = op.Close()
	if mem.Used() != 0 {
		t.Fatalf("WorkMem leaked %d bytes", mem.Used())
	}

	// Dynamic parameterized trigram `body ~ $1` across long ("gorout") and short fallback ("go")!
	_, triParamLong := runExecFTSQuery(t, tdb,
		`from docs | filter body ~ $1 | select { id }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil),
		[]record.Value{record.TextValue("gorout")})
	if len(triParamLong) != 1 || triParamLong[0][0].Int64() != 13 {
		t.Fatalf("param trigram long = %v, want [13]", triParamLong)
	}
	_, triParamShort := runExecFTSQuery(t, tdb,
		`from docs | filter body ~ $1 | select { id }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil),
		[]record.Value{record.TextValue("Gor")})
	if len(triParamShort) != 1 || triParamShort[0][0].Int64() != 12 {
		t.Fatalf("param trigram case-sensitive = %v, want [12]", triParamShort)
	}
	_, triParam2 := runExecFTSQuery(t, tdb,
		`from docs | filter body ~ $1 | select { id }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil),
		[]record.Value{record.TextValue("go")})
	if len(triParam2) != 1 || triParam2[0][0].Int64() != 13 {
		t.Fatalf("param trigram short fallback = %v, want [13]", triParam2)
	}

	// 4. Trigram `~` (case-sensitive!) and `~=` + parameterized `~ $1` short/NULL fallback + OR IndexUnion!
	cpTri, rowsTri := runExecFTSQuery(t, tdb,
		`from docs | filter body ~ "gorout" | select { id }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil), nil)
	if !strings.Contains(cpTri.Explain(), "TrigramScan") {
		t.Fatalf("expected TrigramScan in explain:\n%s", cpTri.Explain())
	}
	if len(rowsTri) != 1 || rowsTri[0][0].Int64() != 13 {
		t.Fatalf("body ~ \"gorout\" got %v, want [13] (row 12 has Goroutines capital G!)", rowsTri)
	}

	_, rowsOr := runExecFTSQuery(t, tdb,
		`from docs | filter (title ~ "jazz" || body ~ "gorout") | sort {id} | select { id }`,
		eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil), nil)
	if len(rowsOr) < 10 {
		t.Fatalf("OR trigram expected >= 10 rows, got %d", len(rowsOr))
	}

	// Tight WorkMem error during FTSSearch.
	pipeFull, _ := prql.CompileQuery(`from docs | search "jazz" | select { id }`, tdb.cat)
	physFull, _ := plan.OptimizeQuery(pipeFull, plan.OptimizeOptions{Catalog: tdb.cat})
	cpFull, _ := exec.Build(physFull)
	tight := eval.NewMemoryAccount(16, nil)
	opTight, _ := cpFull.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: tdb.cat, Mem: tight})
	if err := opTight.Open(t.Context()); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("tight WorkMem FTSSearch err = %v, want ErrMemoryLimitExceeded", err)
	}
	_ = opTight.Close()
	if tight.Used() != 0 {
		t.Fatalf("tight WorkMem leaked %d bytes", tight.Used())
	}
}
