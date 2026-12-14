package exec_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func buildRangeINLJExecDB(t *testing.T, cacheSizeBytes int64, numItems, numProbes int) *testDB {
	t.Helper()
	ctx := t.Context()
	p := openTestPager(t, cacheSizeBytes)

	var itemsRoot, ccIdxRoot, catCCIdxRoot, scoreIdxRoot, noteIdxRoot page.ID
	var probesRoot page.ID

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		it, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		itemsRoot = it.Root

		for _, dst := range []*page.ID{&ccIdxRoot, &catCCIdxRoot, &scoreIdxRoot, &noteIdxRoot} {
			idx, err := btree.CreateIndex(ctx, rw, false)
			if err != nil {
				return err
			}
			*dst = idx.Root
		}

		pt, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		probesRoot = pt.Root
		return nil
	}); err != nil {
		t.Fatalf("create btrees: %v", err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "items",
		RootPageID:  itemsRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "cat", Type: ir.TypeText, Nullable: true},
			{Name: "cc", Type: ir.TypeInt, Nullable: true},
			{Name: "score", Type: ir.TypeFloat, Nullable: true},
			{Name: "note", Type: ir.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []catalog.IndexDef{
		{Name: "idx_items_cc", TableName: "items", RootPageID: ccIdxRoot, Keys: []catalog.IndexKeyDef{{ColumnName: "cc"}}},
		{
			Name:       "idx_items_cat_cc",
			TableName:  "items",
			RootPageID: catCCIdxRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "cat"}, {ColumnName: "cc"}},
		},
		{Name: "idx_items_score", TableName: "items", RootPageID: scoreIdxRoot, Keys: []catalog.IndexKeyDef{{ColumnName: "score"}}},
		{Name: "idx_items_note", TableName: "items", RootPageID: noteIdxRoot, Keys: []catalog.IndexKeyDef{{ColumnName: "note"}}},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatal(err)
		}
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "probes",
		RootPageID:  probesRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "lo", Type: ir.TypeInt, Nullable: true},
			{Name: "hi", Type: ir.TypeInt, Nullable: true},
			{Name: "flo", Type: ir.TypeFloat, Nullable: true},
			{Name: "cat", Type: ir.TypeText, Nullable: true},
			{Name: "txt", Type: ir.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}

	iDef, _ := cat.Table("items")
	pDef, _ := cat.Table("probes")
	itemLongPrefix := strings.Repeat("m", 1896)
	probeLongTxt := strings.Repeat("m", 1900) + "B"

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		it := btree.Table{Root: iDef.RootPageID}
		ccIdx := btree.Index{Root: ccIdxRoot}
		catCCIdx := btree.Index{Root: catCCIdxRoot}
		scoreIdx := btree.Index{Root: scoreIdxRoot}
		noteIdx := btree.Index{Root: noteIdxRoot}

		ccSpecs := []record.KeyColumnSpec{{Type: record.TypeInt}}
		catCCSpecs := []record.KeyColumnSpec{{Type: record.TypeText}, {Type: record.TypeInt}}
		scoreSpecs := []record.KeyColumnSpec{{Type: record.TypeFloat}}
		noteSpecs := []record.KeyColumnSpec{{Type: record.TypeText}}

		for i := 1; i <= numItems; i++ {
			catVal := record.TextValue(fmt.Sprintf("c%d", i%3))
			ccVal := record.IntValue(int64(i * 10))
			scoreVal := record.FloatValue(float64(i * 10))
			noteVal := record.TextValue(fmt.Sprintf("n%04d", i))
			if i%7 == 0 {
				ccVal = record.NullValue()
				catVal = record.NullValue()
				scoreVal = record.NullValue()
			}
			switch i {
			case numItems - 2:
				// Exact float boundary test values around 1<<53.
				scoreVal = record.FloatValue(float64(int64(1 << 53)))
				noteVal = record.TextValue(itemLongPrefix + "A")
			case numItems - 1:
				scoreVal = record.FloatValue(float64(int64(1<<53) + 2))
				noteVal = record.TextValue(itemLongPrefix + "z")
			}

			row, err := record.EncodeRow(nil, iDef.RecordSchema(), []record.Value{
				record.IntValue(int64(i)), catVal, ccVal, scoreVal, noteVal,
			})
			if err != nil {
				return err
			}
			if err := it.Insert(ctx, rw, int64(i), row); err != nil {
				return err
			}
			if !ccVal.IsNull() {
				k, err := record.EncodeKey(nil, ccSpecs, []record.Value{ccVal})
				if err != nil {
					return err
				}
				if err := ccIdx.Insert(ctx, rw, k, false, int64(i), nil); err != nil {
					return err
				}
			}
			if !catVal.IsNull() && !ccVal.IsNull() {
				k, err := record.EncodeKey(nil, catCCSpecs, []record.Value{catVal, ccVal})
				if err != nil {
					return err
				}
				if err := catCCIdx.Insert(ctx, rw, k, false, int64(i), nil); err != nil {
					return err
				}
			}
			if !scoreVal.IsNull() {
				k, err := record.EncodeKey(nil, scoreSpecs, []record.Value{scoreVal})
				if err != nil {
					return err
				}
				if err := scoreIdx.Insert(ctx, rw, k, false, int64(i), nil); err != nil {
					return err
				}
			}
			kNote, err := record.EncodeKey(nil, noteSpecs, []record.Value{noteVal})
			if err != nil {
				return err
			}
			if err := noteIdx.Insert(ctx, rw, kNote, false, int64(i), nil); err != nil {
				return err
			}
		}

		pt := btree.Table{Root: pDef.RootPageID}
		for i := 1; i <= numProbes; i++ {
			lo := record.IntValue(int64((i % 10) * 50))
			hi := record.IntValue(int64((i%10)*50 + 80))
			flo := record.FloatValue(float64((i % 10) * 50))
			catVal := record.TextValue(fmt.Sprintf("c%d", i%3))
			txtVal := record.TextValue(probeLongTxt)
			switch i {
			case 1:
				lo = record.NullValue() // NULL left bound
			case 2:
				hi = record.NullValue() // NULL upper in 2-sided range
			case 3:
				lo = record.IntValue(200)
				hi = record.IntValue(100) // inverted lo > hi
			case 4:
				lo = record.IntValue(100)
				hi = record.IntValue(100) // lo == hi
			case 5:
				lo = record.IntValue(int64(1<<53) + 1)
			}
			row, err := record.EncodeRow(nil, pDef.RecordSchema(), []record.Value{
				record.IntValue(int64(i)), lo, hi, flo, catVal, txtVal,
			})
			if err != nil {
				return err
			}
			if err := pt.Insert(ctx, rw, int64(i), row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return &testDB{pager: p, cat: cat}
}

func TestExecINLJ_RangeJoinModesAndEdgeCases(t *testing.T) {
	// Small 16-frame pool stresses pin safety across Inner, Left, Semi, Anti!
	db := buildRangeINLJExecDB(t, int64(pager.MinCacheFrames)*page.PageSize, 100, 12)
	statsProvider := func(tbl *catalog.TableDef) (plan.TableStats, bool) {
		switch tbl.Name {
		case "items":
			return plan.TableStats{RowCount: 100, LeafPages: 10, Depth: 2}, true
		case "probes":
			return plan.TableStats{RowCount: 12, LeafPages: 2, Depth: 1}, true
		default:
			return plan.TableStats{}, false
		}
	}

	// Verify 2-sided clustered PK range, 1-sided secondary index range, composite equi+range,
	// float Nextafter precision boundary, and >1900B truncCheck across join modes.
	// Oracle queries wrap the right-side column in `+ 0` or `f"{col}"` so INLJ cannot match and NLJ runs instead.
	queries := []struct {
		name   string
		query  string
		oracle string
	}{
		{
			"inner_idx_lt",
			`from probes | take 6 | join items (probes.lo < items.cc) | select { probes.id, items.id }`,
			`from probes | take 6 | join items (probes.lo < items.cc + 0) | select { probes.id, items.id }`,
		},
		{
			"left_idx_ge",
			`from probes | take 6 | join side:left items (probes.lo >= items.cc) | select { probes.id, items.id }`,
			`from probes | take 6 | join side:left items (probes.lo >= items.cc + 0) | select { probes.id, items.id }`,
		},
		{
			"semi_idx_two_sided",
			`from probes | take 6 | join side:semi items (probes.lo < items.cc && items.cc <= probes.hi) | select { probes.id }`,
			`from probes | take 6 | join side:semi items (probes.lo < items.cc + 0 && items.cc + 0 <= probes.hi) | select { probes.id }`,
		},
		{
			"anti_idx_two_sided",
			`from probes | take 6 | join side:anti items (probes.lo < items.cc && items.cc <= probes.hi) | select { probes.id }`,
			`from probes | take 6 | join side:anti items (probes.lo < items.cc + 0 && items.cc + 0 <= probes.hi) | select { probes.id }`,
		},
		{
			"inner_pk_range",
			`from probes | take 6 | join items (probes.lo < items.id && items.id <= probes.hi) | select { probes.id, items.id }`,
			`from probes | take 6 | join items (probes.lo < items.id + 0 && items.id + 0 <= probes.hi) | select { probes.id, items.id }`,
		},
		{
			"anti_pk_early_break",
			`from probes | take 6 | join side:anti items (probes.lo < items.id) | select { probes.id }`,
			`from probes | take 6 | join side:anti items (probes.lo < items.id + 0) | select { probes.id }`,
		},
		{
			"composite_equi_range",
			`from probes | take 6 | join items (probes.cat == items.cat && probes.lo <= items.cc) | select { probes.id, items.id }`,
			`from probes | take 6 | join items (probes.cat == f"{items.cat}" && probes.lo <= items.cc + 0) | select { probes.id, items.id }`,
		},
		{
			"float_int64_boundary",
			`from probes | take 6 | join items (probes.lo < items.score) | select { probes.id, items.id }`,
			`from probes | take 6 | join items (probes.lo < items.score + 0.0) | select { probes.id, items.id }`,
		},
		{
			"text_trunc_check",
			`from probes | take 6 | join items (probes.txt < items.note) | select { probes.id, items.id }`,
			`from probes | take 6 | join items (probes.txt < f"{items.note}") | select { probes.id, items.id }`,
		},
		{
			"right_filter_param",
			`let f = (from items | filter id <= $1)
from probes | take 6 | join f (probes.lo < f.cc) | select { probes.id, f.id }`,
			`let f = (from items | filter id <= $1)
from probes | take 6 | join f (probes.lo < f.cc + 0) | select { probes.id, f.id }`,
		},
		{
			"first_probe_empty_then_nonempty",
			`from probes | filter id >= 3 | take 4 | join items (probes.lo < items.cc && items.cc <= probes.hi) | select { probes.id, items.id }`,
			`from probes | filter id >= 3 | take 4 | join items (probes.lo < items.cc + 0 && items.cc + 0 <= probes.hi) | select { probes.id, items.id }`,
		},
		{
			"duplicate_same_side_ineq",
			`from probes | take 6 | join items (probes.lo < items.cc && probes.hi < items.cc) | select { probes.id, items.id }`,
			`from probes | take 6 | join items (probes.lo < items.cc + 0 && probes.hi < items.cc + 0) | select { probes.id, items.id }`,
		},
	}

	params := eval.Params{record.IntValue(95)}
	rebindParams := eval.Params{record.IntValue(50)}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			rtx, err := db.pager.BeginRead()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rtx.Close() }()

			pipe, err := prql.CompileQuery(tc.query, db.cat)
			if err != nil {
				t.Fatalf("CompileQuery INLJ: %v", err)
			}
			physINLJ, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{
				Catalog: db.cat, Folder: execPlanFolder{}, Stats: statsProvider,
			})
			if err != nil {
				t.Fatalf("OptimizeQuery INLJ: %v", err)
			}
			if !strings.Contains(physINLJ.Explain(), "IndexNestedLoopJoin") {
				t.Fatalf("expected IndexNestedLoopJoin for %s, got:\n%s", tc.name, physINLJ.Explain())
			}

			cpINLJ, err := exec.Build(physINLJ)
			if err != nil {
				t.Fatalf("Build INLJ: %v", err)
			}
			opINLJ, err := cpINLJ.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: db.cat, Params: params,
			})
			if err != nil {
				t.Fatalf("NewExecution INLJ: %v", err)
			}
			got := formatRowsSorted(collectAllRows(t, opINLJ))
			if pages := sumOpPagesRead(opINLJ); pages == 0 {
				t.Fatalf("expected non-zero PagesRead on INLJ")
			}

			// Rebind + second Open must produce identical rows and fresh PagesRead!
			if err := opINLJ.Rebind(params); err != nil {
				t.Fatalf("Rebind: %v", err)
			}
			gotRebind := formatRowsSorted(collectAllRows(t, opINLJ))
			if !slices.Equal(gotRebind, got) {
				t.Fatalf("Rebind mismatch:\ngot1=%v\ngot2=%v", got, gotRebind)
			}
			if pages := sumOpPagesRead(opINLJ); pages == 0 {
				t.Fatalf("expected non-zero PagesRead after Rebind on INLJ")
			}

			// Oracle: Non-INLJ execution on the exact same predicate semantics.
			pipeOracle, err := prql.CompileQuery(tc.oracle, db.cat)
			if err != nil {
				t.Fatalf("CompileQuery oracle: %v", err)
			}
			physOracle, err := plan.OptimizeQuery(pipeOracle, plan.OptimizeOptions{
				Catalog: db.cat, Folder: execPlanFolder{}, Stats: statsProvider,
			})
			if err != nil {
				t.Fatalf("OptimizeQuery oracle: %v", err)
			}
			if strings.Contains(physOracle.Explain(), "IndexNestedLoopJoin") {
				t.Fatalf("expected non-INLJ oracle, got:\n%s", physOracle.Explain())
			}
			cpOracle, err := exec.Build(physOracle)
			if err != nil {
				t.Fatalf("Build oracle: %v", err)
			}
			opOracle, err := cpOracle.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: db.cat, Params: params,
			})
			if err != nil {
				t.Fatalf("NewExecution oracle: %v", err)
			}
			want := formatRowsSorted(collectAllRows(t, opOracle))

			if !slices.Equal(got, want) {
				t.Fatalf("INLJ vs NLJ mismatch for %s:\ngot (%d)=%v\nwant(%d)=%v",
					tc.name, len(got), got, len(want), want)
			}

			// Also verify Rebind with changed parameter values matches oracle!
			if err := opINLJ.Rebind(rebindParams); err != nil {
				t.Fatalf("Rebind(50): %v", err)
			}
			gotRebindChanged := formatRowsSorted(collectAllRows(t, opINLJ))
			if err := opOracle.Rebind(rebindParams); err != nil {
				t.Fatalf("oracle Rebind(50): %v", err)
			}
			wantRebindChanged := formatRowsSorted(collectAllRows(t, opOracle))
			_ = opINLJ.Close()
			_ = opOracle.Close()
			if !slices.Equal(gotRebindChanged, wantRebindChanged) {
				t.Fatalf("Rebind(50) mismatch for %s:\ngot=%v\nwant=%v", tc.name, gotRebindChanged, wantRebindChanged)
			}
		})
	}
}

func TestExecINLJ_ResetProbeAllocs(t *testing.T) {
	const numItems = 2000
	const numProbes = 60
	db := buildRangeINLJExecDB(t, 4*1024*1024, numItems, numProbes)
	statsProvider := func(tbl *catalog.TableDef) (plan.TableStats, bool) {
		if tbl.Name == "items" {
			return plan.TableStats{RowCount: numItems, LeafPages: 40, Depth: 2}, true
		}
		return plan.TableStats{RowCount: numProbes, LeafPages: 2, Depth: 1}, true
	}

	rtx, err := db.pager.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()

	// Equi INLJ across 60 probes over:
	// 1. IndexScan (idx_items_cc)
	// 2. TableScan (ClusteredPK)
	// 3. Filter(IndexScan)
	cases := []struct {
		name      string
		query     string
		maxAllocs float64
	}{
		{
			name:      "index_scan_right",
			query:     `from probes | join items (probes.lo == items.cc) | select { probes.id, items.id }`,
			maxAllocs: 1200,
		},
		{
			name:      "table_scan_right",
			query:     `from probes | join items (probes.id == items.id) | select { probes.id, items.cc }`,
			maxAllocs: 600,
		},
		{
			name: "filter_over_index_scan_right",
			query: `let f = (from items | filter id <= 1500)
from probes | join side:left f (probes.lo == f.cc) | select { probes.id, f.id }`,
			maxAllocs: 1500,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pipe, err := prql.CompileQuery(tc.query, db.cat)
			if err != nil {
				t.Fatalf("CompileQuery: %v", err)
			}
			phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{
				Catalog: db.cat, Folder: execPlanFolder{}, Stats: statsProvider,
			})
			if err != nil {
				t.Fatalf("OptimizeQuery: %v", err)
			}
			if !strings.Contains(phys.Explain(), "IndexNestedLoopJoin") {
				t.Fatalf("expected IndexNestedLoopJoin, got:\n%s", phys.Explain())
			}
			cp, err := exec.Build(phys)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			ectx := &exec.ExecContext{PageReader: rtx, Catalog: db.cat}

			allocs := testing.AllocsPerRun(5, func() {
				op, err := cp.NewExecution(ectx)
				if err != nil {
					t.Fatal(err)
				}
				_ = collectAllRows(t, op)
			})
			t.Logf("%s: %.1f allocs/run", tc.name, allocs)
			if allocs > tc.maxAllocs {
				t.Fatalf("%s allocated %.1f objects/run across %d probes, want <= %.0f",
					tc.name, allocs, numProbes, tc.maxAllocs)
			}
		})
	}
}
