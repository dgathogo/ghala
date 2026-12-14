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
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func findLeafScanStats(op exec.Operator) (exec.OperatorStats, bool) {
	switch o := op.(type) {
	case nil:
		return exec.OperatorStats{}, false
	default:
		name := o.Explain().Name
		if name == "TableScan" || name == "IndexScan" || name == "IndexOnlyScan" {
			return o.Stats(), true
		}
		for _, ch := range o.Children() {
			if st, ok := findLeafScanStats(ch); ok {
				return st, true
			}
		}
		return exec.OperatorStats{}, false
	}
}

func TestExec_ScanLimitHintAndTruncCheck(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, 8*1024*1024)

	var tblRoot, vIdxRoot, txtIdxRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		bt, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = bt.Root
		vi, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		vIdxRoot = vi.Root
		ti, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		txtIdxRoot = ti.Root
		return nil
	}); err != nil {
		t.Fatalf("create btrees: %v", err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "docs",
		RootPageID:  tblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "v", Type: ir.TypeInt, Nullable: false},
			{Name: "body", Type: ir.TypeText, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable docs: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_docs_v",
		TableName:  "docs",
		RootPageID: vIdxRoot,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "v"}},
	}); err != nil {
		t.Fatalf("AddIndex v: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_docs_body",
		TableName:  "docs",
		RootPageID: txtIdxRoot,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "body"}},
	}); err != nil {
		t.Fatalf("AddIndex body: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build catalog: %v", err)
	}

	tblDef, _ := cat.Table("docs")
	recSchema := tblDef.RecordSchema()
	vSpec := []record.KeyColumnSpec{{Type: record.TypeInt}}
	txtSpec := []record.KeyColumnSpec{{Type: record.TypeText}}
	basePrefix := strings.Repeat("p", record.MaxIndexKeyBytes-4) // 1896 bytes
	missBody := basePrefix + "p"                                 // 1897 bytes == 1900B encoded, < longBound
	hitBody := basePrefix + "q"                                  // 1897 bytes == 1900B encoded, > longBound
	longBound := missBody + strings.Repeat("x", 100)             // >1900B -> loKey is EncodeKey(missBody)

	// Insert 1000 rows:
	// - Rows 1..15 have body == missBody (scanned inside [loKey, +inf), rejected by truncCheck)
	// - Rows 16..20 have body == hitBody (scanned after missBody, accepted by truncCheck)
	// - Rows 21..1000 have short keys ("a-short-...") sorting before missBody
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		bt := btree.Table{Root: tblRoot}
		vi := btree.Index{Root: vIdxRoot}
		ti := btree.Index{Root: txtIdxRoot}
		for i := int64(1); i <= 1000; i++ {
			body := fmt.Sprintf("a-short-%04d", i)
			switch {
			case i <= 15:
				body = missBody
			case i <= 20:
				body = hitBody
			}
			rowBytes, rerr := record.EncodeRow(
				nil,
				recSchema,
				[]record.Value{record.IntValue(i), record.IntValue(i), record.TextValue(body)},
			)
			if rerr != nil {
				return rerr
			}
			if rerr := bt.Put(ctx, rw, i, rowBytes); rerr != nil {
				return rerr
			}
			vk, _ := record.EncodeKey(nil, vSpec, []record.Value{record.IntValue(i)})
			if rerr := vi.Insert(ctx, rw, vk, false, i, nil); rerr != nil {
				return rerr
			}
			tk, err := record.EncodeKey(nil, txtSpec, []record.Value{record.TextValue(body)})
			if err != nil {
				return err
			}
			if rerr := ti.Insert(ctx, rw, tk, false, i, nil); rerr != nil {
				return rerr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed docs: %v", err)
	}

	tdb := &testDB{pager: p, cat: cat}

	// 1. TableScan take 10 reads and allocates only 10 rows (not 1024!).
	rows1, op1, _ := runQuery(t, tdb, `from docs | select { id, v } | take 10`, nil)
	if len(rows1) != 10 {
		t.Fatalf("take 10 len = %d, want 10", len(rows1))
	}
	if st, ok := findLeafScanStats(op1); !ok || st.RowsOut != 10 {
		t.Fatalf("TableScan take 10 Stats = (%+v, %v), want RowsOut=10", st, ok)
	}

	// Compare alloc bytes against a full-batch unfiltered take 1024 scan.
	rowsFull, opFull, _ := runQuery(t, tdb, `from docs | select { id, v }`, nil)
	if len(rowsFull) != 1000 {
		t.Fatalf("full scan len = %d, want 1000", len(rowsFull))
	}
	st1, _ := findLeafScanStats(op1)
	stFull, _ := findLeafScanStats(opFull)
	if st1.AllocBytes*4 >= stFull.AllocBytes {
		t.Fatalf("expected TableScan take 10 AllocBytes (%d) << full scan (%d)", st1.AllocBytes, stFull.AllocBytes)
	}

	// 2. TableScan take 5..14 reads 14 rows total and returns rows 5..14.
	rows2, op2, _ := runQuery(t, tdb, `from docs | sort { id } | select { id } | take 5..14`, nil)
	if len(rows2) != 10 || rows2[0][0].Int64() != 5 || rows2[9][0].Int64() != 14 {
		t.Fatalf("take 5..14 rows = %v", rows2)
	}
	if st, ok := findLeafScanStats(op2); !ok || st.RowsOut != 14 {
		t.Fatalf("TableScan take 5..14 Stats = (%+v, %v), want RowsOut=14", st, ok)
	}

	// 3. IndexScan take 10 reads only 10 rows (not 64!).
	rows3, op3, _ := runQuery(t, tdb, `from docs | filter v >= 100 | take 10 | select { id, v }`, nil)
	if len(rows3) != 10 || rows3[0][0].Int64() != 100 || rows3[9][0].Int64() != 109 {
		t.Fatalf("IndexScan take 10 rows = %v", rows3)
	}
	if st, ok := findLeafScanStats(op3); !ok || st.RowsOut != 10 {
		t.Fatalf("IndexScan take 10 Stats = (%+v, %v), want RowsOut=10", st, ok)
	}

	// 4. Residual Filter above TableScan gets BatchSizeHint and adaptive doubling reaches late matches!
	rows4, op4, _ := runQuery(t, tdb, `from docs | filter (id % 2) == 0 | sort { id } | take 10 | select { id }`, nil)
	if len(rows4) != 10 || rows4[0][0].Int64() != 2 || rows4[9][0].Int64() != 20 {
		t.Fatalf("filtered take 10 rows = %v", rows4)
	}
	if st, ok := findLeafScanStats(op4); !ok || st.RowsOut >= 1000 {
		t.Fatalf("filtered take 10 scanned too many rows: %+v", st)
	}
	rowsLate, _, _ := runQuery(t, tdb, `from docs | filter (v - 900) > 90 | take 5 | select { id }`, nil)
	if len(rowsLate) != 5 || rowsLate[0][0].Int64() != 991 || rowsLate[4][0].Int64() != 995 {
		t.Fatalf("late selective filter take 5 got %v, want 991..995", rowsLate)
	}

	// 4b. Adaptive BatchSizeHint doubling across multiple batches on IndexScan & IndexOnlyScan (> 64 rows scanned).
	for _, qIdxFilt := range []string{
		`from docs | filter v >= 1 && (v % 50) == 0 | take 5 | select { id }`,
		`from docs | filter v >= 1 && (v % 50) == 0 | take 5 | select { id, body }`,
	} {
		rowsIdxF, _, _ := runQuery(t, tdb, qIdxFilt, nil)
		if len(rowsIdxF) != 5 || rowsIdxF[0][0].Int64() != 50 || rowsIdxF[4][0].Int64() != 250 {
			t.Fatalf("%s got %v, want ids 50,100,150,200,250", qIdxFilt, rowsIdxF)
		}
	}

	// 5. Index truncation check (both IndexOnlyScan and IndexScan):
	// 15 prefix-colliding non-matching entries MUST NOT exhaust LimitHint=5!
	for _, qTrunc := range []string{
		`from docs | filter body > $1 | take 5 | select { id }`,
		`from docs | filter body > $1 | take 5 | select { id, v }`,
	} {
		rowsTrunc, _, physTrunc := runQuery(t, tdb, qTrunc, eval.Params{record.TextValue(longBound)})
		if len(rowsTrunc) != 5 || rowsTrunc[0][0].Int64() != 16 || rowsTrunc[4][0].Int64() != 20 {
			t.Fatalf("%s truncCheck take 5 got %v, want ids 16..20\nplan:\n%s",
				qTrunc, rowsTrunc, physTrunc.Explain())
		}
	}

	// 6. Rebind resets remaining LimitHint on both TableScan and IndexScan.
	for _, q := range []string{
		`from docs | take 3 | select { id }`,
		`from docs | filter v >= 50 | take 3 | select { id }`,
	} {
		cp, _ := compileAndBuild(t, cat, q)
		err := p.View(ctx, func(rtx *pager.ReadTx) error {
			op, oerr := cp.NewExecution(&exec.ExecContext{
				PageReader: rtx,
				Catalog:    cat,
				Mem:        eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil),
			})
			if oerr != nil {
				return oerr
			}
			defer func() { _ = op.Close() }()
			first := collectAllRows(t, op)
			if rerr := op.Rebind(nil); rerr != nil {
				return rerr
			}
			second := collectAllRows(t, op)
			if len(first) != 3 || len(second) != 3 {
				return fmt.Errorf("%q rebind counts = (%d, %d), want (3, 3)", q, len(first), len(second))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
