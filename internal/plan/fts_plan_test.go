package plan_test

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
)

func buildFTSTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "articles",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "title", Type: prql.TypeText, Nullable: false},
			{Name: "body", Type: prql.TypeText, Nullable: true},
			{Name: "views", Type: prql.TypeInt, Nullable: false},
			{Name: "published", Type: prql.TypeBool, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable articles: %v", err)
	}
	if err := b.AddTextIndex(catalog.TextIndexDef{
		Name:       "idx_art_words",
		TableName:  "articles",
		RootPageID: page.ID(10),
		Columns:    []string{"title", "body"},
		Tokenizer:  "words",
	}); err != nil {
		t.Fatalf("AddTextIndex words: %v", err)
	}
	if err := b.AddTextIndex(catalog.TextIndexDef{
		Name:       "idx_art_tri",
		TableName:  "articles",
		RootPageID: page.ID(11),
		Columns:    []string{"title", "body"},
		Tokenizer:  "trigram",
	}); err != nil {
		t.Fatalf("AddTextIndex trigram: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "authors",
		RootPageID:  page.ID(20),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable authors: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return cat
}

func TestFTSPlanLoweringTopKPushdownAndTrigramPreFilter(t *testing.T) {
	cat := buildFTSTestCatalog(t)
	opts := plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}}

	// 1. Direct search | sort {-score} | take 5 -> TopK=5 pushed into PhysicalFTSSearch, Sort eliminated.
	p1 := compilePipeline(
		t,
		cat,
		`from articles | search "jazz" on:{title, body} weights:{ title = 3.0, body = 1.0 } score:score mode:strict | sort {-score} | take 5 | select { id, title, score }`,
	)
	phys1, err := plan.OptimizeQuery(p1, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery p1: %v", err)
	}
	exp1 := phys1.Explain()
	if !strings.Contains(exp1, "FTSSearch(") || !strings.Contains(exp1, "top_k=5") {
		t.Fatalf("expected FTSSearch with top_k=5, got:\n%s", exp1)
	}
	if strings.Contains(exp1, "Sort(") || strings.Contains(exp1, "TopN(") {
		t.Fatalf("expected Sort/TopN eliminated on {-score}, got:\n%s", exp1)
	}

	// 2. Intervening filter MUST prevent TopK pushdown so post-filter take does not under-return.
	p2 := compilePipeline(
		t,
		cat,
		`from articles | search "jazz" score:score | filter published == true | sort {-score} | take 5 | select { id, score }`,
	)
	phys2, err := plan.OptimizeQuery(p2, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery p2: %v", err)
	}
	exp2 := phys2.Explain()
	if !strings.Contains(exp2, "FTSSearch(") || strings.Contains(exp2, "top_k=5") {
		t.Fatalf("expected FTSSearch without top_k=5 pushdown across filter, got:\n%s", exp2)
	}
	if !strings.Contains(exp2, "TopN(") && !strings.Contains(exp2, "Sort(") {
		t.Fatalf("expected TopN/Sort preserved above Filter, got:\n%s", exp2)
	}

	// 3. Intervening join MUST prevent TopK pushdown.
	p3 := compilePipeline(
		t,
		cat,
		`from articles | search "jazz" score:score | join authors (==id) | sort {-score} | take 5 | select { articles.id, authors.name }`,
	)
	phys3, err := plan.OptimizeQuery(p3, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery p3: %v", err)
	}
	exp3 := phys3.Explain()
	if !strings.Contains(exp3, "FTSSearch(") || strings.Contains(exp3, "top_k=5") {
		t.Fatalf("expected FTSSearch without top_k=5 pushdown across join, got:\n%s", exp3)
	}

	// 4. Lossless trigram pre-filter on `~` and `~=`: MUST keep residual Filter!
	p4 := compilePipeline(t, cat, `from articles | filter body ~ "gorout" | select { id }`)
	phys4, err := plan.OptimizeQuery(p4, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery p4: %v", err)
	}
	exp4 := phys4.Explain()
	if !strings.Contains(exp4, "TrigramScan(") || !strings.Contains(exp4, "Filter(") {
		t.Fatalf("expected TrigramScan + residual Filter for ~, got:\n%s", exp4)
	}

	p5 := compilePipeline(t, cat, `from articles | filter body ~= "^goro[a-z]+" | select { id }`)
	phys5, err := plan.OptimizeQuery(p5, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery p5: %v", err)
	}
	exp5 := phys5.Explain()
	if !strings.Contains(exp5, "TrigramScan(") || !strings.Contains(exp5, "Filter(") {
		t.Fatalf("expected TrigramScan + residual Filter for ~=, got:\n%s", exp5)
	}

	// Short < 3 rune literal falls back to TableScan cleanly.
	p6 := compilePipeline(t, cat, `from articles | filter body ~ "go" | select { id }`)
	phys6, err := plan.OptimizeQuery(p6, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery p6: %v", err)
	}
	if exp6 := phys6.Explain(); strings.Contains(exp6, "TrigramScan(") {
		t.Fatalf("short <3 pattern should not use TrigramScan, got:\n%s", exp6)
	}

	// Disjunctive `title ~ "jazz" || body ~ "rock"` uses IndexUnion with TrigramScan branches + residual Filter.
	p7 := compilePipeline(t, cat, `from articles | filter (title ~ "jazz" || body ~ "rock") | select { id }`)
	phys7, err := plan.OptimizeQuery(p7, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery p7: %v", err)
	}
	exp7 := phys7.Explain()
	if !strings.Contains(exp7, "IndexUnion(") ||
		!strings.Contains(exp7, "TrigramScan(") ||
		!strings.Contains(exp7, "Filter(") {
		t.Fatalf("expected IndexUnion + TrigramScan + Filter, got:\n%s", exp7)
	}

	// 8. Overwriting a non-last column with `score:<col>` must keep Columns and ProjectedCols aligned!
	pOverwrite := compilePipeline(
		t,
		cat,
		`from articles | search "jazz" score:title | select { id, title, body }`,
	)
	physOverwrite, err := plan.OptimizeQuery(pOverwrite, opts)
	if err != nil {
		t.Fatalf("OptimizeQuery pOverwrite: %v", err)
	}
	ftsNode, ok := physOverwrite.Root.(*plan.PhysicalFTSSearch)
	if !ok {
		if proj, isProj := physOverwrite.Root.(*plan.PhysicalProject); isProj {
			ftsNode, ok = proj.Input.(*plan.PhysicalFTSSearch)
		}
	}
	if !ok || ftsNode == nil {
		t.Fatalf("expected PhysicalFTSSearch root, got:\n%s", physOverwrite.Explain())
	}
	wantProj := []uint16{0, plan.FTSScoreColumn, 2}
	if len(ftsNode.ProjectedCols) != len(wantProj) {
		t.Fatalf("ProjectedCols = %v, want %v", ftsNode.ProjectedCols, wantProj)
	}
	for i := range wantProj {
		if ftsNode.ProjectedCols[i] != wantProj[i] {
			t.Fatalf("ProjectedCols = %v, want %v (cols=%+v)", ftsNode.ProjectedCols, wantProj, ftsNode.Columns)
		}
	}
	if ftsNode.ScoreColIdx != 1 {
		t.Fatalf("ScoreColIdx = %d, want 1", ftsNode.ScoreColIdx)
	}

	// Missing index name or non-indexed column -> error.
	pBadIdx := compilePipeline(t, cat, `from articles | search "jazz" index:no_such_idx`)
	if _, err := plan.OptimizeQuery(pBadIdx, opts); !errors.Is(err, plan.ErrNotFound) {
		t.Fatalf("missing index err = %v, want ErrNotFound", err)
	}
	pBadAgg := compilePipeline(t, cat, `from authors | search "alice"`)
	if _, err := plan.OptimizeQuery(pBadAgg, opts); err == nil {
		t.Fatal("expected error for search on table without text index")
	}
}
