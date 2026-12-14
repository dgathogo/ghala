package exec_test

import (
	"context"
	"fmt"
	"math"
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

func buildCoveringExecDB(t *testing.T, cacheSizeBytes int64, numRows int) (*testDB, page.ID) {
	t.Helper()
	ctx := t.Context()
	p := openTestPager(t, cacheSizeBytes)

	var tblRoot, keyIdxRoot, covIdxRoot, valIdxRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = tb.Root
		for _, dst := range []*page.ID{&keyIdxRoot, &covIdxRoot, &valIdxRoot} {
			idx, err := btree.CreateIndex(ctx, rw, false)
			if err != nil {
				return err
			}
			*dst = idx.Root
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "docs",
		RootPageID:  tblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "tag", Type: ir.TypeText, Nullable: true},
			{Name: "score", Type: ir.TypeInt, Nullable: true},
			{Name: "val", Type: ir.TypeFloat, Nullable: true},
			{Name: "body", Type: ir.TypeText, Nullable: false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:       "idx_docs_tag",
			TableName:  "docs",
			RootPageID: keyIdxRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "tag"}},
		},
		{
			Name:       "idx_docs_score_cov",
			TableName:  "docs",
			RootPageID: covIdxRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
			Include:    []string{"tag"},
		},
		{
			Name:       "idx_docs_val",
			TableName:  "docs",
			RootPageID: valIdxRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "val"}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	dDef, _ := cat.Table("docs")

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb := btree.Table{Root: tblRoot}
		tagIdx := btree.Index{Root: keyIdxRoot}
		scoreCov := btree.Index{Root: covIdxRoot}
		valIdx := btree.Index{Root: valIdxRoot}
		tagSpecs := []record.KeyColumnSpec{{Type: record.TypeText}}
		scSpecs := []record.KeyColumnSpec{{Type: record.TypeInt}}
		valSpecs := []record.KeyColumnSpec{{Type: record.TypeFloat}}
		incSch, err := record.NewSchema([]record.ColumnSpec{{Type: record.TypeText, Nullable: true}})
		if err != nil {
			return err
		}

		for i := 1; i <= numRows; i++ {
			tagVal := record.TextValue(fmt.Sprintf("t%02d", i%10))
			scVal := record.IntValue(int64(i))
			fVal := record.FloatValue(float64(i) + 0.5)
			bodyVal := record.TextValue(fmt.Sprintf("body-%04d", i))
			if i%50 == 0 {
				tagVal = record.NullValue()
				scVal = record.NullValue()
				fVal = record.NullValue()
			}
			if i == numRows-1 {
				fVal = record.FloatValue(float64(int64(1 << 53)))
				tagVal = record.TextValue(strings.Repeat("k", 1896) + "z")
			}
			row, err := record.EncodeRow(nil, dDef.RecordSchema(), []record.Value{
				record.IntValue(int64(i)), tagVal, scVal, fVal, bodyVal,
			})
			if err != nil {
				return err
			}
			if err := tb.Insert(ctx, rw, int64(i), row); err != nil {
				return err
			}
			tk, err := record.EncodeKey(nil, tagSpecs, []record.Value{tagVal})
			if err != nil {
				return err
			}
			if err := tagIdx.Insert(ctx, rw, tk, false, int64(i), nil); err != nil {
				return err
			}
			sk, err := record.EncodeKey(nil, scSpecs, []record.Value{scVal})
			if err != nil {
				return err
			}
			incBytes, err := record.EncodeRow(nil, incSch, []record.Value{tagVal})
			if err != nil {
				return err
			}
			if err := scoreCov.Insert(ctx, rw, sk, false, int64(i), incBytes); err != nil {
				return err
			}
			vk, err := record.EncodeKey(nil, valSpecs, []record.Value{fVal})
			if err != nil {
				return err
			}
			if err := valIdx.Insert(ctx, rw, vk, false, int64(i), nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return &testDB{pager: p, cat: cat}, tblRoot
}

func TestExec_CoveringAndParamElisionParity(t *testing.T) {
	// Small 16-frame pool + 2500 rows guarantees multi-batch IndexOnlyScan (>1024 rows) and IndexScan (>64 rows)!
	const numRows = 2500
	db, tblRoot := buildCoveringExecDB(t, int64(pager.MinCacheFrames)*page.PageSize, numRows)

	rtx, err := db.pager.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()

	// 1. Unbounded covering IndexOnlyScan reads ZERO pages from primary table B+Tree.
	for _, q := range []string{
		`from docs | aggregate { n = count }`,
		`from docs | take 1500 | aggregate { n = count }`,
		`from docs | group { tag } (aggregate { n = count })`,
		`from docs | select { id, score }`,
	} {
		pipe, err := prql.CompileQuery(q, db.cat)
		if err != nil {
			t.Fatalf("CompileQuery(%q): %v", q, err)
		}
		phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		if !strings.Contains(phys.Explain(), "IndexOnlyScan") {
			t.Fatalf("expected IndexOnlyScan for %q, got:\n%s", q, phys.Explain())
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatal(err)
		}
		forbidTable := &tableReadForbidder{inner: rtx, forbiddenRoot: tblRoot}
		op, err := cp.NewExecution(&exec.ExecContext{PageReader: forbidTable, Catalog: db.cat})
		if err != nil {
			t.Fatal(err)
		}
		rows := collectAllRows(t, op)
		if len(rows) == 0 {
			t.Fatalf("%q returned 0 rows", q)
		}
		if q == `from docs | aggregate { n = count }` && rows[0][0].Int64() != numRows {
			t.Fatalf("count(*) = %d, want %d", rows[0][0].Int64(), numRows)
		}
		if q == `from docs | take 1500 | aggregate { n = count }` && rows[0][0].Int64() != 1500 {
			t.Fatalf("take 1500 count(*) = %d, want 1500", rows[0][0].Int64())
		}
		if q == `from docs | select { id, score }` && len(rows) != numRows {
			t.Fatalf("select {id, score} rows = %d, want %d", len(rows), numRows)
		}
		if rtx.PinnedCount() != 0 {
			t.Fatalf("pin leak after %q: %d", q, rtx.PinnedCount())
		}
	}

	// 2. Elided parameterized scans (forward, reverse, limit, unordered, rebind, NULL, lo>hi, -Inf/+Inf, NaN, >1900B text).
	longBound := strings.Repeat("k", 1900) + "a"
	type paramCase struct {
		name   string
		query  string
		oracle string
		elided bool
		params []eval.Params
	}
	cases := []paramCase{
		{
			name:   "score_range_cov_elided",
			query:  `from docs | filter score >= $1 && score <= $2 | select { id, tag }`,
			oracle: `from docs | filter score + 0 >= $1 && score + 0 <= $2 | select { id, tag }`,
			elided: true,
			params: []eval.Params{
				{record.IntValue(10), record.IntValue(420)},
				{record.FloatValue(10.5), record.FloatValue(99.5)},
				{record.IntValue(500), record.IntValue(100)}, // inverted lo > hi
				{record.NullValue(), record.IntValue(100)},   // NULL bound
				{record.FloatValue(math.Inf(-1)), record.FloatValue(math.Inf(1))},
				{record.FloatValue(math.NaN()), record.IntValue(10)},
			},
		},
		{
			name:   "score_range_ordered_elided",
			query:  `from docs | filter score >= $1 && score <= $2 | sort { -score } | select { id, score }`,
			oracle: `from docs | filter score + 0 >= $1 && score + 0 <= $2 | sort { -score } | select { id, score }`,
			elided: true,
			params: []eval.Params{
				{record.IntValue(100), record.IntValue(350)},
				{record.IntValue(1), record.IntValue(numRows)},
			},
		},
		{
			name:   "non_covering_unordered_multibatch",
			query:  `from docs | filter score >= $1 && score <= $2 | select { id, body }`,
			oracle: `from docs | filter score + 0 >= $1 && score + 0 <= $2 | select { id, body }`,
			elided: true,
			params: []eval.Params{
				{record.IntValue(5), record.IntValue(310)},
			},
		},
		{
			name:   "tag_long_trunc_elided",
			query:  `from docs | filter tag >= $1 | select { id }`,
			oracle: `from docs | filter f"{tag}" >= $1 | select { id }`,
			elided: true,
			params: []eval.Params{
				{record.TextValue(longBound)},
				{record.TextValue("t05")},
				{record.NullValue()},
			},
		},
		{
			name:   "dup_eq_params_not_elided",
			query:  `from docs | filter tag == $1 && tag == $2 | select { id }`,
			oracle: `from docs | filter f"{tag}" == $1 && f"{tag}" == $2 | select { id }`,
			elided: false,
			params: []eval.Params{
				{record.TextValue("t01"), record.TextValue("t02")},
				{record.TextValue("t01"), record.TextValue("t01")},
				{record.TextValue("t01"), record.NullValue()},
			},
		},
		{
			name:   "mixed_pk_param_and_static_not_elided",
			query:  `from docs | filter id == $1 && id >= 5 | select { id }`,
			oracle: `from docs | filter id + 0 == $1 && id + 0 >= 5 | select { id }`,
			elided: false,
			params: []eval.Params{
				{record.IntValue(10)},
				{record.IntValue(2)},
				{record.NullValue()},
			},
		},
		{
			name:   "mixed_param_lower_static_upper_elided",
			query:  `from docs | filter score >= $1 && score <= 100 | select { id }`,
			oracle: `from docs | filter score + 0 >= $1 && score + 0 <= 100 | select { id }`,
			elided: true,
			params: []eval.Params{
				{record.IntValue(25)},
				{record.IntValue(120)},
				{record.NullValue()},
			},
		},
		{
			name:   "mixed_static_upper_param_lower_elided",
			query:  `from docs | filter score <= 100 && score >= $1 | select { id }`,
			oracle: `from docs | filter score + 0 <= 100 && score + 0 >= $1 | select { id }`,
			elided: true,
			params: []eval.Params{
				{record.IntValue(25)},
				{record.IntValue(120)},
				{record.NullValue()},
			},
		},
		{
			name:   "float_int53_boundary_not_elided",
			query:  `from docs | filter val > $1 | select { id }`,
			oracle: `from docs | filter val + 0.0 > $1 | select { id }`,
			elided: false,
			params: []eval.Params{
				{record.IntValue(int64(1<<53) - 1)},
				{record.IntValue(int64(1<<53) + 1)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pQ, err := prql.CompileQuery(tc.query, db.cat)
			if err != nil {
				t.Fatal(err)
			}
			physQ, err := plan.OptimizeQuery(pQ, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
			if err != nil {
				t.Fatal(err)
			}
			hasFilter := strings.Contains(physQ.Explain(), "Filter(")
			if tc.elided && hasFilter {
				t.Fatalf("expected Filter elided for %s, got:\n%s", tc.name, physQ.Explain())
			}
			if !tc.elided && !hasFilter {
				t.Fatalf("expected Filter retained for %s, got:\n%s", tc.name, physQ.Explain())
			}
			cpQ, err := exec.Build(physQ)
			if err != nil {
				t.Fatal(err)
			}

			pO, err := prql.CompileQuery(tc.oracle, db.cat)
			if err != nil {
				t.Fatal(err)
			}
			physO, err := plan.OptimizeQuery(pO, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
			if err != nil {
				t.Fatal(err)
			}
			cpO, err := exec.Build(physO)
			if err != nil {
				t.Fatal(err)
			}

			opQ, err := cpQ.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Params: tc.params[0]})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = opQ.Close() }()
			opO, err := cpO.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Params: tc.params[0]})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = opO.Close() }()

			for i, prm := range tc.params {
				if i > 0 {
					if err := opQ.Rebind(prm); err != nil {
						t.Fatalf("Rebind q param[%d]: %v", i, err)
					}
					if err := opO.Rebind(prm); err != nil {
						t.Fatalf("Rebind oracle param[%d]: %v", i, err)
					}
				}
				gotRows := collectAllRows(t, opQ)
				wantRows := collectAllRows(t, opO)
				// Ordered query must match order exactly; unordered queries sort for set comparison.
				if strings.Contains(tc.query, "sort {") {
					if len(gotRows) != len(wantRows) {
						t.Fatalf("%s param[%d] len=%d, want %d", tc.name, i, len(gotRows), len(wantRows))
					}
					for r := range gotRows {
						if gotRows[r][0].Int64() != wantRows[r][0].Int64() {
							t.Fatalf(
								"%s param[%d] order mismatch at %d: %v vs %v",
								tc.name, i, r, gotRows[r], wantRows[r],
							)
						}
					}
				} else {
					gotFmt := formatRowsSorted(gotRows)
					wantFmt := formatRowsSorted(wantRows)
					if !slices.Equal(gotFmt, wantFmt) {
						t.Fatalf("%s param[%d] mismatch:\ngot (%d)=%v\nwant(%d)=%v",
							tc.name, i, len(gotFmt), gotFmt, len(wantFmt), wantFmt)
					}
				}
			}
		})
	}
}

type tableReadForbidder struct {
	inner         pager.PageReader
	forbiddenRoot page.ID
}

func (f *tableReadForbidder) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	if id == f.forbiddenRoot {
		return pager.PageView{}, fmt.Errorf("unexpected read of primary table root %d", id)
	}
	return f.inner.ReadPage(ctx, id)
}

func (f *tableReadForbidder) UsableSize() int                 { return f.inner.UsableSize() }
func (f *tableReadForbidder) TotalPages() uint32              { return f.inner.TotalPages() }
func (f *tableReadForbidder) Superblock() page.SuperblockMeta { return f.inner.Superblock() }
