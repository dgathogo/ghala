package exec_test

import (
	"fmt"
	"strings"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func buildCountStarTestDB(t *testing.T, cacheBytes int64, numRows int, withIndex bool) (*testDB, page.ID) {
	t.Helper()
	ctx := t.Context()
	p := openTestPager(t, cacheBytes)

	var tblRoot, catIdxRoot, scoreIdxRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = tb.Root
		if withIndex {
			cIdx, err := btree.CreateIndex(ctx, rw, false)
			if err != nil {
				return err
			}
			catIdxRoot = cIdx.Root
			sIdx, err := btree.CreateIndex(ctx, rw, false)
			if err != nil {
				return err
			}
			scoreIdxRoot = sIdx.Root
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "items",
		RootPageID:  tblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "a_tag", Type: ir.TypeText, Nullable: true},
			{Name: "score", Type: ir.TypeInt, Nullable: true},
			{Name: "bio", Type: ir.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if withIndex {
		if err := b.AddIndex(catalog.IndexDef{
			Name:       "idx_items_a_tag",
			TableName:  "items",
			RootPageID: catIdxRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "a_tag"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := b.AddIndex(catalog.IndexDef{
			Name:       "idx_items_z_score",
			TableName:  "items",
			RootPageID: scoreIdxRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	def, _ := cat.Table("items")

	if numRows > 0 {
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			tb := btree.Table{Root: tblRoot}
			cIdx := btree.Index{Root: catIdxRoot}
			sIdx := btree.Index{Root: scoreIdxRoot}
			tSpecs := []record.KeyColumnSpec{{Type: record.TypeText}}
			sSpecs := []record.KeyColumnSpec{{Type: record.TypeInt}}
			toastStr := strings.Repeat("b", 12000)

			for i := 1; i <= numRows; i++ {
				tagVal := record.TextValue(fmt.Sprintf("tag-%03d", i%20))
				scoreVal := record.IntValue(int64(i * 10))
				if i%5 == 0 {
					scoreVal = record.NullValue()
				}
				rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, def.RecordSchema(), []record.Value{
					record.IntValue(int64(i)),
					tagVal,
					scoreVal,
					record.TextValue(toastStr),
				}, record.DefaultInlineTargetBytes, nil)
				if err != nil {
					return err
				}
				if err := tb.Insert(ctx, rw, int64(i), rb); err != nil {
					return err
				}
				if withIndex {
					tk, err := record.EncodeKey(nil, tSpecs, []record.Value{tagVal})
					if err != nil {
						return err
					}
					if err := cIdx.Insert(ctx, rw, tk, false, int64(i), nil); err != nil {
						return err
					}
					sk, err := record.EncodeKey(nil, sSpecs, []record.Value{scoreVal})
					if err != nil {
						return err
					}
					if err := sIdx.Insert(ctx, rw, sk, scoreVal.IsNull(), int64(i), nil); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return &testDB{pager: p, cat: cat}, tblRoot
}

func TestExec_CountStarFastPath(t *testing.T) {
	// 1. Empty table -> 0 (both indexed and unindexed).
	for _, withIdx := range []bool{false, true} {
		dbEmpty, _ := buildCountStarTestDB(t, 0, 0, withIdx)
		rows, _, _ := runQuery(t, dbEmpty, `from items | aggregate { n = count }`, nil)
		if len(rows) != 1 || rows[0][0].Int64() != 0 {
			t.Fatalf("empty count(*) (idx=%v) = %v, want 0", withIdx, rows)
		}
	}

	// 2. Indexed table with TOASTed bio (16-frame pool): picks fixed-width idx_items_z_score, reads 0 primary table pages, low allocs!
	const n = 500
	dbIdx, tblRoot := buildCountStarTestDB(t, int64(pager.MinCacheFrames)*page.PageSize, n, true)
	rtx, err := dbIdx.pager.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()

	cp, phys := compileAndBuild(t, dbIdx.cat, `from items | aggregate { n = count }`)
	is, ok := phys.Root.(*plan.PhysicalSimpleAggregate).Input.(*plan.PhysicalIndexScan)
	if !ok || is.Index == nil || is.Index.Name != "idx_items_z_score" {
		t.Fatalf("expected narrow fixed-width idx_items_z_score over idx_items_a_tag, got:\n%s", phys.Explain())
	}

	forbidTbl := &tableReadForbidder{inner: rtx, forbiddenRoot: tblRoot}
	allocs := testing.AllocsPerRun(5, func() {
		op, err := cp.NewExecution(&exec.ExecContext{PageReader: forbidTbl, Catalog: dbIdx.cat})
		if err != nil {
			t.Fatal(err)
		}
		rows := collectAllRows(t, op)
		if len(rows) != 1 || rows[0][0].Int64() != n {
			t.Fatalf("count(*) = %v, want %d", rows, n)
		}
		if st := op.Stats(); st.PagesRead == 0 {
			t.Fatalf("expected non-zero PagesRead on SimpleAggregate fast path")
		}
	})
	t.Logf("indexed count(*) allocs=%.1f", allocs)
	if allocs > 20 {
		t.Fatalf("count(*) allocated %.1f objects, want <= 20", allocs)
	}
	if rtx.PinnedCount() != 0 {
		t.Fatalf("pin leak: %d", rtx.PinnedCount())
	}

	// Empty PostExprs / empty OutputCols direct PhysicalSimpleAggregate must not panic!
	tbDef, _ := dbIdx.cat.Table("items")
	physEmptyPost := &plan.PhysicalPlan{
		Root: &plan.PhysicalSimpleAggregate{
			Input: &plan.PhysicalTableScan{
				Table:   tbDef,
				Columns: nil,
			},
			Aggs: []plan.AggregateCall{{Func: "std.count"}},
		},
	}
	cpEmptyPost, err := exec.Build(physEmptyPost)
	if err != nil {
		t.Fatal(err)
	}
	opEmptyPost, err := cpEmptyPost.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: dbIdx.cat})
	if err != nil {
		t.Fatal(err)
	}
	rowsEmptyPost := collectAllRows(t, opEmptyPost)
	if len(rowsEmptyPost) != 1 || len(rowsEmptyPost[0]) != 0 {
		t.Fatalf("empty OutputCols count(*) = %v, want 1 empty row", rowsEmptyPost)
	}

	// 3. Unindexed table skips TOAST pages via Table.CountCells.
	dbNoIdx, _ := buildCountStarTestDB(t, int64(pager.MinCacheFrames)*page.PageSize, 200, false)
	rowsNoIdx, opNoIdx, _ := runQuery(t, dbNoIdx, `from items | aggregate { n = count this }`, nil)
	if len(rowsNoIdx) != 1 || rowsNoIdx[0][0].Int64() != 200 {
		t.Fatalf("unindexed count this = %v, want 200", rowsNoIdx)
	}
	if opNoIdx.Stats().PagesRead == 0 || opNoIdx.Stats().PagesRead > 30 {
		t.Fatalf("unindexed Table.CountCells PagesRead = %d, want 1..30 (must skip TOAST)", opNoIdx.Stats().PagesRead)
	}

	// 4. Non-identity PostExprs + Rebind with changed parameter.
	cpPost, _ := compileAndBuild(t, dbIdx.cat, `from items | aggregate { a = count, b = count * 2 + $1 }`)
	opPost, err := cpPost.NewExecution(&exec.ExecContext{
		PageReader: rtx, Catalog: dbIdx.cat, Params: eval.Params{record.IntValue(7)},
	})
	if err != nil {
		t.Fatal(err)
	}
	r1 := collectAllRows(t, opPost)
	if len(r1) != 1 || r1[0][0].Int64() != n || r1[0][1].Int64() != n*2+7 {
		t.Fatalf("post expr r1 = %v", r1)
	}
	if err := opPost.Rebind(eval.Params{record.IntValue(100)}); err != nil {
		t.Fatal(err)
	}
	r2 := collectAllRows(t, opPost)
	if len(r2) != 1 || r2[0][0].Int64() != n || r2[0][1].Int64() != n*2+100 {
		t.Fatalf("post expr rebind r2 = %v", r2)
	}
	_ = opPost.Close()

	// 5. Guards: count(nullable_col), filtered, limited, mixed aggs, grouped MUST return exact answers (NOT leaf count!).
	guardCases := []struct {
		query string
		want  int64
	}{
		{`from items | aggregate { n = count score }`, n - n/5},
		{`from items | filter id <= 37 | aggregate { n = count }`, 37},
		{`from items | take 12 | aggregate { n = count }`, 12},
		{`from items | aggregate { n = count, s = count score }`, n},
	}
	for _, tc := range guardCases {
		rowsG, _, _ := runQuery(t, dbIdx, tc.query, nil)
		if len(rowsG) != 1 || rowsG[0][0].Int64() != tc.want {
			t.Fatalf("%q = %v, want %d", tc.query, rowsG, tc.want)
		}
	}
	rowsGrp, _, _ := runQuery(t, dbIdx, `from items | group { a_tag } (aggregate { n = count })`, nil)
	if len(rowsGrp) != 20 {
		t.Fatalf("grouped count(*) returned %d groups, want 20", len(rowsGrp))
	}

	// 6. Live uncommitted WriteTx inserts + savepoint rollback via count(*) fast path.
	ctx := t.Context()
	if err := dbNoIdx.pager.Update(ctx, func(rw pager.PageReadWriter) error {
		cpW, _ := compileAndBuild(t, dbNoIdx.cat, `from items | aggregate { n = count }`)
		opW, err := cpW.NewExecution(&exec.ExecContext{PageReader: rw, Catalog: dbNoIdx.cat})
		if err != nil {
			return err
		}
		before := collectAllRows(t, opW)[0][0].Int64()

		tb := btree.Table{Root: dbNoIdxTblRoot(t, dbNoIdx.cat)}
		if err := rw.Savepoint(ctx, "sp_cnt"); err != nil {
			return err
		}
		if err := tb.Put(ctx, rw, 9999, []byte{0x01}); err != nil {
			return err
		}
		if err := opW.Rebind(nil); err != nil {
			return err
		}
		during := collectAllRows(t, opW)[0][0].Int64()
		if during != before+1 {
			return fmt.Errorf("during WriteTx count(*) = %d, want %d", during, before+1)
		}
		if err := rw.RollbackTo(ctx, "sp_cnt"); err != nil {
			return err
		}
		if err := opW.Rebind(nil); err != nil {
			return err
		}
		after := collectAllRows(t, opW)[0][0].Int64()
		if after != before {
			return fmt.Errorf("post-rollback WriteTx count(*) = %d, want %d", after, before)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func dbNoIdxTblRoot(t *testing.T, cat *catalog.Catalog) page.ID {
	t.Helper()
	td, ok := cat.Table("items")
	if !ok {
		t.Fatal("missing items table")
	}
	return td.RootPageID
}
