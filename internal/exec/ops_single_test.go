package exec_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
	"ghala.dev/internal/vfs"
)

type execPlanFolder struct{}

func (execPlanFolder) FoldConst(expr ir.Expr) (record.Value, bool, error) {
	return eval.FoldConstant(expr)
}

type testDB struct {
	pager *pager.Pager
	cat   *catalog.Catalog
}

func openTestPager(t *testing.T, cacheSizeBytes int64) *pager.Pager {
	t.Helper()
	p, err := pager.Open(t.Context(), "exec.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: cacheSizeBytes,
	})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func buildExecTestDB(t *testing.T, cacheSizeBytes int64, numUsers int, toastBody bool) *testDB {
	t.Helper()
	ctx := t.Context()
	p := openTestPager(t, cacheSizeBytes)

	var usersTblRoot, emailIdxRoot, orgAgeIdxRoot, scoreIdxRoot page.ID
	var itemsTblRoot, itemsPKIdxRoot page.ID

	// Create table and index B+Trees.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		ut, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		usersTblRoot = ut.Root

		ei, err := btree.CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		emailIdxRoot = ei.Root

		oai, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		orgAgeIdxRoot = oai.Root

		si, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		scoreIdxRoot = si.Root

		it, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		itemsTblRoot = it.Root

		ipi, err := btree.CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		itemsPKIdxRoot = ipi.Root
		return nil
	}); err != nil {
		t.Fatalf("create btrees: %v", err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  usersTblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "bio", Type: ir.TypeText, Nullable: true},
			{Name: "age", Type: ir.TypeInt, Nullable: false},
			{Name: "avatar", Type: ir.TypeBlob, Nullable: true},
			{Name: "email", Type: ir.TypeText, Nullable: false, Unique: true},
			{Name: "org_id", Type: ir.TypeInt, Nullable: false},
			{Name: "score", Type: ir.TypeFloat, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:       "idx_users_email",
			TableName:  "users",
			RootPageID: emailIdxRoot,
			Unique:     true,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "email"}},
		},
		{
			Name:       "idx_users_org_age",
			TableName:  "users",
			RootPageID: orgAgeIdxRoot,
			Unique:     false,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}, {ColumnName: "age"}},
		},
		{
			Name:       "idx_users_score",
			TableName:  "users",
			RootPageID: scoreIdxRoot,
			Unique:     false,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "items",
		RootPageID:  itemsTblRoot,
		ClusteredPK: false,
		PKColumns:   []string{"tenant", "code"},
		Columns: []catalog.ColumnDef{
			{Name: "tenant", Type: ir.TypeText, Nullable: false},
			{Name: "code", Type: ir.TypeInt, Nullable: false},
			{Name: "note", Type: ir.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable items: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:        "idx_items_pk",
		TableName:   "items",
		RootPageID:  itemsPKIdxRoot,
		Unique:      true,
		IsPKBacking: true,
		Keys:        []catalog.IndexKeyDef{{ColumnName: "tenant"}, {ColumnName: "code"}},
	}); err != nil {
		t.Fatalf("AddIndex items pk: %v", err)
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatalf("catalog Build: %v", err)
	}

	usersDef, _ := cat.Table("users")
	usersRecSchema := usersDef.RecordSchema()

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		ut := btree.Table{Root: usersTblRoot}
		ei := btree.Index{Root: emailIdxRoot, Unique: true}
		oai := btree.Index{Root: orgAgeIdxRoot, Unique: false}
		si := btree.Index{Root: scoreIdxRoot, Unique: false}

		for i := 1; i <= numUsers; i++ {
			bioText := fmt.Sprintf("bio-%04d", i)
			avatarBytes := []byte(fmt.Sprintf("av-%04d", i))
			if toastBody {
				// > 16 KiB each -> forces multi-page KindOverflow TOAST chains!
				bioText = fmt.Sprintf("bio-%04d-", i) + strings.Repeat("x", 18000)
				avatarBytes = []byte(fmt.Sprintf("av-%04d-", i) + strings.Repeat("y", 18000))
			}
			age := int64(20 + (i % 50))
			orgID := int64((i % 5) + 1)
			email := fmt.Sprintf("user%04d@example.com", i)
			scoreVal := record.NullValue()
			scoreNull := true
			if i%4 != 0 {
				scoreVal = record.FloatValue(float64(i) * 1.5)
				scoreNull = false
			}

			vals := []record.Value{
				record.IntValue(int64(i)),
				record.TextValue(bioText),
				record.IntValue(age),
				record.BlobValue(avatarBytes),
				record.TextValue(email),
				record.IntValue(orgID),
				scoreVal,
			}
			rowBytes, _, err := record.EncodeRowWithTOASTTo(
				ctx,
				rw,
				usersRecSchema,
				vals,
				record.DefaultInlineTargetBytes,
				nil,
			)
			if err != nil {
				return err
			}
			rk := int64(i)
			if err := ut.Insert(ctx, rw, rk, rowBytes); err != nil {
				return err
			}
			ek, err := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeText, NullsFirst: false}},
				[]record.Value{record.TextValue(email)},
			)
			if err != nil {
				return err
			}
			if err := ei.Insert(ctx, rw, ek, false, rk, nil); err != nil {
				return err
			}
			oak, err := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{
					{Type: record.TypeInt, NullsFirst: false},
					{Type: record.TypeInt, NullsFirst: false},
				},
				[]record.Value{record.IntValue(orgID), record.IntValue(age)},
			)
			if err != nil {
				return err
			}
			if err := oai.Insert(ctx, rw, oak, false, rk, nil); err != nil {
				return err
			}
			sk, err := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeFloat, NullsFirst: false}},
				[]record.Value{scoreVal},
			)
			if err != nil {
				return err
			}
			if err := si.Insert(ctx, rw, sk, scoreNull, rk, nil); err != nil {
				return err
			}
		}

		itemsDef, _ := cat.Table("items")
		itemsSchema := itemsDef.RecordSchema()
		it := btree.Table{Root: itemsTblRoot}
		ipi := btree.Index{Root: itemsPKIdxRoot, Unique: true}
		tenants := []string{"acme", "acme", "beta", "beta"}
		codes := []int64{10, 20, 10, 30}
		for idx := range tenants {
			rk := int64(idx + 1)
			rowBytes, err := record.EncodeRow(nil, itemsSchema, []record.Value{
				record.TextValue(tenants[idx]),
				record.IntValue(codes[idx]),
				record.TextValue(fmt.Sprintf("item-%s-%d", tenants[idx], codes[idx])),
			})
			if err != nil {
				return err
			}
			if err := it.Insert(ctx, rw, rk, rowBytes); err != nil {
				return err
			}
			pk, err := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{
					{Type: record.TypeText, NullsFirst: false},
					{Type: record.TypeInt, NullsFirst: false},
				},
				[]record.Value{record.TextValue(tenants[idx]), record.IntValue(codes[idx])},
			)
			if err != nil {
				return err
			}
			if err := ipi.Insert(ctx, rw, pk, false, rk, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	return &testDB{pager: p, cat: cat}
}

func compileAndBuild(t *testing.T, cat *catalog.Catalog, query string) (*exec.CompiledPlan, *plan.PhysicalPlan) {
	t.Helper()
	p, err := prql.CompileQuery(query, cat)
	if err != nil {
		t.Fatalf("CompileQuery(%q): %v", query, err)
	}
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{
		Catalog: cat,
		Folder:  execPlanFolder{},
	})
	if err != nil {
		t.Fatalf("OptimizeQuery(%q): %v", query, err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("exec.Build(%q): %v", query, err)
	}
	return cp, phys
}

func collectAllRows(t *testing.T, op exec.Operator) [][]record.Value {
	t.Helper()
	ctx := t.Context()
	if err := op.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := op.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	var rows [][]record.Value
	numCols := len(op.Schema())
	rowBuf := make([]record.Value, numCols)
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ch == nil {
			break
		}
		if ch.LogicalLen() == 0 {
			t.Fatalf("Next returned non-nil empty chunk")
		}
		for i := range ch.LogicalLen() {
			if err := ch.GetRow(i, rowBuf); err != nil {
				t.Fatalf("GetRow(%d): %v", i, err)
			}
			cloned := make([]record.Value, numCols)
			for c := range numCols {
				cloned[c] = rowBuf[c].Clone()
			}
			rows = append(rows, cloned)
		}
	}
	return rows
}

func runQuery(
	t *testing.T,
	db *testDB,
	query string,
	params eval.Params,
) ([][]record.Value, exec.Operator, *plan.PhysicalPlan) {
	t.Helper()
	cp, phys := compileAndBuild(t, db.cat, query)
	var rows [][]record.Value
	var op exec.Operator
	err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		var err error
		op, err = cp.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db.cat,
			Mem:        mem,
			Params:     params,
		})
		if err != nil {
			return err
		}
		rows = collectAllRows(t, op)
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak: PinnedCount=%d", rtx.PinnedCount())
		}
		if mem.Used() != 0 {
			return fmt.Errorf("memory leak: mem.Used=%d", mem.Used())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("runQuery(%q): %v", query, err)
	}
	return rows, op, phys
}

type mockVirtualCursor struct {
	rows [][]record.Value
	idx  int
}

func (m *mockVirtualCursor) Next(_ context.Context, dst *eval.Chunk) (bool, error) {
	if m.idx >= len(m.rows) {
		return false, nil
	}
	end := min(m.idx+2, len(m.rows))
	for m.idx < end {
		if err := dst.AppendRow(m.rows[m.idx]); err != nil {
			return false, err
		}
		m.idx++
	}
	return m.idx < len(m.rows), nil
}

func (m *mockVirtualCursor) Close() error { return nil }

type mockVirtualProvider struct {
	calledName string
	calledCols []uint16
	rows       [][]record.Value
}

func (m *mockVirtualProvider) OpenVirtual(
	_ context.Context,
	cat *catalog.Catalog,
	name string,
	cols []uint16,
) (exec.VirtualCursor, error) {
	m.calledName = name
	m.calledCols = slices.Clone(cols)
	if len(m.rows) > 0 {
		return &mockVirtualCursor{rows: m.rows}, nil
	}
	var out [][]record.Value
	for _, tbl := range cat.Tables() {
		full := []record.Value{
			record.TextValue(tbl.Name),
			record.TextValue("BASE TABLE"),
			record.TextValue("row_v1"),
			record.IntValue(int64(tbl.RootPageID)),
			record.IntValue(int64(len(tbl.Columns))),
			record.IntValue(tbl.SequenceVal),
		}
		proj := make([]record.Value, len(cols))
		for i, c := range cols {
			proj[i] = full[c]
		}
		out = append(out, proj)
	}
	return &mockVirtualCursor{rows: out}, nil
}

func TestExec_TableScanAndTOASTSkipping(t *testing.T) {
	// 1. Basic scans: full, reverse, exact PK, PK range, parameterized PK + Rebind.
	db := buildExecTestDB(t, 4*1024*1024, 25, false)

	rows, op, _ := runQuery(t, db, `from users | sort id | select { id, age }`, nil)
	if len(rows) != 25 || rows[0][0].Int64() != 1 || rows[24][0].Int64() != 25 {
		t.Fatalf("full scan got %d rows, first=%v last=%v", len(rows), rows[0], rows[len(rows)-1])
	}
	if op.Stats().RowsOut != 25 || op.Stats().PagesRead == 0 {
		t.Fatalf("unexpected TableScan stats: %+v", op.Stats())
	}

	// Reverse PK scan.
	revRows, _, _ := runQuery(t, db, `from users | sort {-id} | select { id }`, nil)
	if len(revRows) != 25 || revRows[0][0].Int64() != 25 || revRows[24][0].Int64() != 1 {
		t.Fatalf("reverse scan first=%v last=%v", revRows[0], revRows[len(revRows)-1])
	}

	// Exact PK lookup.
	exactRows, _, _ := runQuery(t, db, `from users | filter id == 17 | select { id, email }`, nil)
	if len(exactRows) != 1 || exactRows[0][0].Int64() != 17 || exactRows[0][1].Text() != "user0017@example.com" {
		t.Fatalf("exact PK rows = %v", exactRows)
	}

	// Range PK lookup (reverse).
	rngRows, _, _ := runQuery(t, db, `from users | filter (id >= 10 && id < 15) | sort {-id} | select { id }`, nil)
	wantIDs := []int64{14, 13, 12, 11, 10}
	if len(rngRows) != len(wantIDs) {
		t.Fatalf("range rows len=%d, want %d", len(rngRows), len(wantIDs))
	}
	for i, w := range wantIDs {
		if rngRows[i][0].Int64() != w {
			t.Fatalf("rngRows[%d] = %d, want %d", i, rngRows[i][0].Int64(), w)
		}
	}

	// Parameterized PK bound + NULL + float narrowing + Rebind!
	cpParam, _ := compileAndBuild(t, db.cat, `from users | filter id == $1 | select { id }`)
	if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		execOp, err := cpParam.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db.cat,
			Mem:        mem,
			Params:     eval.Params{record.IntValue(5)},
		})
		if err != nil {
			return err
		}
		got1 := collectAllRows(t, execOp)
		if len(got1) != 1 || got1[0][0].Int64() != 5 {
			return fmt.Errorf("rebind run 1 = %v, want [5]", got1)
		}
		// Rebind to NULL -> 0 rows.
		if err := execOp.Rebind(eval.Params{record.NullValue()}); err != nil {
			return err
		}
		got2 := collectAllRows(t, execOp)
		if len(got2) != 0 {
			return fmt.Errorf("rebind NULL = %v, want empty", got2)
		}
		// Rebind to float 5.5 -> NarrowNumericBound -> 0 rows.
		if err := execOp.Rebind(eval.Params{record.FloatValue(5.5)}); err != nil {
			return err
		}
		got3 := collectAllRows(t, execOp)
		if len(got3) != 0 {
			return fmt.Errorf("rebind float 5.5 = %v, want empty", got3)
		}
		// Rebind to float 9.0 -> NarrowNumericBound -> exact row 9.
		if err := execOp.Rebind(eval.Params{record.FloatValue(9.0)}); err != nil {
			return err
		}
		got4 := collectAllRows(t, execOp)
		if len(got4) != 1 || got4[0][0].Int64() != 9 {
			return fmt.Errorf("rebind float 9.0 = %v, want [9]", got4)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. TOAST-skipping column pruning test:
	// Build fresh DB with 10 rows where BOTH bio (col 1) and avatar (col 3) are 18 KiB TOAST chains (~3 pages each).
	// Fresh pager cold-cache read: projecting { id, age } must read ZERO overflow pages!
	toastDB := buildExecTestDB(t, 4*1024*1024, 10, true)
	// Re-open or count via a second ReadTx / operator PagesRead!
	// Measure operator PagesRead when pruning TOAST columns vs projecting bio!
	_, opPruned, _ := runQuery(t, toastDB, `from users | select { id, age }`, nil)
	_, opWithBio, _ := runQuery(t, toastDB, `from users | select { id, bio }`, nil)
	// 10 rows * 18 KB bio = ~3 overflow pages per row = ~30 extra overflow pages read when bio is projected!
	if opWithBio.Stats().PagesRead <= opPruned.Stats().PagesRead+15 {
		t.Fatalf(
			"expected TOAST column pruning to skip overflow pages: prunedPages=%d, withBioPages=%d",
			opPruned.Stats().PagesRead,
			opWithBio.Stats().PagesRead,
		)
	}
	// Also verify zero-column projection works.
	zeroRows, _, _ := runQuery(t, toastDB, `from users | select { one = 1 }`, nil)
	if len(zeroRows) != 10 || zeroRows[0][0].Int64() != 1 {
		t.Fatalf("zero-col projection rows = %v", zeroRows)
	}
}

func TestExec_IndexScanAnd16FramePool(t *testing.T) {
	// 16-frame buffer pool (16 * 8192 = 128 KiB) with 400 rows + TOASTed blobs!
	// Forces multi-level B+Tree for both index and table AND verifies ZERO pin deadlock / ErrBufferPoolExhausted.
	const numRows = 400
	db := buildExecTestDB(t, int64(pager.MinCacheFrames)*page.PageSize, numRows, true)

	// Composite prefix + range scan on idx_users_org_age (org_id=3, age in [25..40])
	// with bio != "" residual predicate (reads TOASTed bio on matched rows!).
	qComp := `from users | filter (org_id == 3 && age >= 25 && age <= 40 && bio != "") | sort age | select { id, org_id, age }`
	rows, _, phys := runQuery(t, db, qComp, nil)
	if !strings.Contains(phys.Explain(), "IndexScan") {
		t.Fatalf("expected IndexScan, got:\n%s", phys.Explain())
	}
	var wantComp []int64
	for i := 1; i <= numRows; i++ {
		org := (i % 5) + 1
		age := 20 + (i % 50)
		if org == 3 && age >= 25 && age <= 40 {
			wantComp = append(wantComp, int64(i))
		}
	}
	if len(rows) != len(wantComp) {
		t.Fatalf("16-frame IndexScan got %d rows, want %d", len(rows), len(wantComp))
	}
	// Verify ascending age order.
	for i := 1; i < len(rows); i++ {
		if rows[i][2].Int64() < rows[i-1][2].Int64() {
			t.Fatalf("age not sorted ascending at %d: %d < %d", i, rows[i][2].Int64(), rows[i-1][2].Int64())
		}
	}

	// Unique index lookup fast-path on email (id is clustered RowKey -> IndexOnlyScan).
	uniqRows, _, uniqPhys := runQuery(t, db, `from users | filter email == "user0250@example.com" | select { id }`, nil)
	if !strings.Contains(uniqPhys.Explain(), "IndexOnlyScan") {
		t.Fatalf("expected IndexOnlyScan for unique email -> id, got:\n%s", uniqPhys.Explain())
	}
	if len(uniqRows) != 1 || uniqRows[0][0].Int64() != 250 {
		t.Fatalf("unique email lookup = %v, want [250]", uniqRows)
	}

	// NULL exclusion on nullable score index: score > 100.0 must NOT return rows where score is NULL (i%4 == 0).
	scoreRows, _, scorePhys := runQuery(t, db, `from users | filter score > 100.0 | select { id, score }`, nil)
	if !strings.Contains(scorePhys.Explain(), "IndexScan") {
		t.Fatalf("expected IndexScan for score, got:\n%s", scorePhys.Explain())
	}
	for _, r := range scoreRows {
		if r[1].IsNull() || r[1].Float64() <= 100.0 {
			t.Fatalf("score index scan leaked invalid row: %v", r)
		}
	}

	// Reverse unbounded/bounded index scan on non-clustered PK table items.
	revItems, _, revPhys := runQuery(
		t,
		db,
		`from items | filter tenant == "beta" | sort {-code} | select { code, note }`,
		nil,
	)
	if !strings.Contains(revPhys.Explain(), "IndexScan") {
		t.Fatalf("expected IndexScan on items, got:\n%s", revPhys.Explain())
	}
	if len(revItems) != 2 || revItems[0][0].Int64() != 30 || revItems[1][0].Int64() != 10 {
		t.Fatalf("reverse items = %v, want [30, 10]", revItems)
	}

	// Parameterized IndexScan + Rebind.
	cpIdxParam, _ := compileAndBuild(t, db.cat, `from users | filter email == $1 | select { id }`)
	if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		op, err := cpIdxParam.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db.cat,
			Params:     eval.Params{record.TextValue("user0007@example.com")},
		})
		if err != nil {
			return err
		}
		r1 := collectAllRows(t, op)
		if len(r1) != 1 || r1[0][0].Int64() != 7 {
			return fmt.Errorf("index param run 1 = %v", r1)
		}
		if err := op.Rebind(eval.Params{record.NullValue()}); err != nil {
			return err
		}
		r2 := collectAllRows(t, op)
		if len(r2) != 0 {
			return fmt.Errorf("index param NULL = %v, want empty", r2)
		}
		if err := op.Rebind(eval.Params{record.TextValue("user0399@example.com")}); err != nil {
			return err
		}
		r3 := collectAllRows(t, op)
		if len(r3) != 1 || r3[0][0].Int64() != 399 {
			return fmt.Errorf("index param run 3 = %v", r3)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExec_VirtualValuesFilterProjectLimitEmpty(t *testing.T) {
	db := buildExecTestDB(t, 4*1024*1024, 15, false)

	// 1. VirtualScan: missing VirtualTables fails; mock provider succeeds with column pruning.
	cpVirt, _ := compileAndBuild(
		t,
		db.cat,
		`from information_schema.tables | filter column_count > 3 | select { table_name }`,
	)
	opNoProv, err := cpVirt.NewExecution(&exec.ExecContext{Catalog: db.cat})
	if err != nil {
		t.Fatalf("NewExecution without provider: %v", err)
	}
	if err := opNoProv.Open(t.Context()); err == nil {
		_ = opNoProv.Close()
		t.Fatalf("expected error opening VirtualScan with nil VirtualTables")
	}

	prov := &mockVirtualProvider{}
	opVirt, err := cpVirt.NewExecution(&exec.ExecContext{
		Catalog:       db.cat,
		VirtualTables: prov,
	})
	if err != nil {
		t.Fatalf("NewExecution VirtualScan: %v", err)
	}
	virtRows := collectAllRows(t, opVirt)
	if prov.calledName != "information_schema.tables" || !slices.Equal(prov.calledCols, []uint16{0, 4}) {
		t.Fatalf(
			"VirtualTables called (%q, %v), want (information_schema.tables, [0 4])",
			prov.calledName,
			prov.calledCols,
		)
	}
	if len(virtRows) != 1 || virtRows[0][0].Text() != "users" {
		t.Fatalf("virtRows = %v, want [[users]]", virtRows)
	}

	// 2. Values + Project (derive/select) + date.now snapshot stability across rows.
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cpVal, _ := compileAndBuild(
		t,
		db.cat,
		`from [{ a = 1, b = $1 }, { a = 2, b = $1 }, { a = 3, b = $1 }] | filter a >= 2 | derive { c = a * 10, ts = date.now } | select { b, c, ts }`,
	)
	opVal, err := cpVal.NewExecution(&exec.ExecContext{
		Catalog: db.cat,
		Params:  eval.Params{record.TextValue("tag")},
		Now:     fixedNow,
	})
	if err != nil {
		t.Fatalf("NewExecution Values: %v", err)
	}
	valRows := collectAllRows(t, opVal)
	if len(valRows) != 2 || valRows[0][1].Int64() != 20 || valRows[1][1].Int64() != 30 {
		t.Fatalf("valRows = %v", valRows)
	}
	if c, err := valcmp.CompareOrder(valRows[0][2], valRows[1][2], valcmp.OrderOptions{}); err != nil ||
		valRows[0][0].Text() != "tag" || c != 0 {
		t.Fatalf("expected consistent param and snapshot date.now: %v (err=%v)", valRows, err)
	}

	// Also verify zero-Now defaults to a single snapshot timestamp per execution.
	cpNow, _ := compileAndBuild(t, db.cat, `from [{ a = 1 }, { a = 2 }] | derive { ts = date.now } | select { ts }`)
	opNow, err := cpNow.NewExecution(&exec.ExecContext{Catalog: db.cat})
	if err != nil {
		t.Fatalf("NewExecution Now: %v", err)
	}
	nowRows := collectAllRows(t, opNow)
	if len(nowRows) != 2 {
		t.Fatalf("expected 2 rows for Now test, got %v", nowRows)
	}
	if c, err := valcmp.CompareOrder(nowRows[0][0], nowRows[1][0], valcmp.OrderOptions{}); err != nil || c != 0 {
		t.Fatalf("expected single snapshot timestamp per execution, got %v (err=%v)", nowRows, err)
	}

	// 3. Limit: static offset+limit, parameterized $1..$2, negative param validation.
	limRows, _, _ := runQuery(t, db, `from users | sort id | take 4..7 | select { id }`, nil)
	if len(limRows) != 4 || limRows[0][0].Int64() != 4 || limRows[3][0].Int64() != 7 {
		t.Fatalf("take 4..7 = %v", limRows)
	}
	cpLimParam, _ := compileAndBuild(t, db.cat, `from users | sort id | take $1..$2 | select { id }`)
	if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		op, err := cpLimParam.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db.cat,
			Params:     eval.Params{record.IntValue(3), record.IntValue(5)},
		})
		if err != nil {
			return err
		}
		got := collectAllRows(t, op)
		if len(got) != 3 || got[0][0].Int64() != 3 || got[2][0].Int64() != 5 {
			return fmt.Errorf("take $1..$2 = %v", got)
		}
		// Negative bound must fail.
		if err := op.Rebind(eval.Params{record.IntValue(-1), record.IntValue(5)}); err != nil {
			return err
		}
		if err := op.Open(t.Context()); err == nil {
			_ = op.Close()
			return errors.New("expected error for negative take start")
		}
		_ = op.Close()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Empty operator.
	emptyRows, opEmpty, physEmpty := runQuery(t, db, `from users | filter (id > 10 && id < 5) | select { id }`, nil)
	if _, ok := physEmpty.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf("expected PhysicalEmpty, got %T", physEmpty.Root)
	}
	if len(emptyRows) != 0 || opEmpty.Stats().RowsOut != 0 {
		t.Fatalf("emptyRows = %v", emptyRows)
	}
}

func TestExec_SortAndTopNWorkMem(t *testing.T) {
	db := buildExecTestDB(t, 4*1024*1024, 120, false)

	// 1. Multi-key Sort (ASC + DESC + NULLs last).
	// score is NULL when id%4 == 0; non-null scores are 1.5*id.
	sortRows, opSort, physSort := runQuery(t, db, `from users | sort {-score, id} | select { id, score }`, nil)
	if !strings.Contains(physSort.Explain(), "Sort") {
		t.Fatalf("expected Sort node, got:\n%s", physSort.Explain())
	}
	if len(sortRows) != 120 {
		t.Fatalf("sortRows len = %d, want 120", len(sortRows))
	}
	// First 90 rows must be non-null descending, last 30 rows must be NULL ordered by id ASC.
	if sortRows[0][1].IsNull() || sortRows[0][0].Int64() != 119 {
		t.Fatalf("first sorted row = %v, want id=119", sortRows[0])
	}
	if !sortRows[90][1].IsNull() || sortRows[90][0].Int64() != 4 {
		t.Fatalf("first NULL row at 90 = %v, want id=4 NULL", sortRows[90])
	}
	if !sortRows[119][1].IsNull() || sortRows[119][0].Int64() != 120 {
		t.Fatalf("last NULL row at 119 = %v, want id=120 NULL", sortRows[119])
	}
	_ = opSort

	// 2. Sort under tight WorkMem cap -> ErrMemoryLimitExceeded & full release on Close().
	cpSort, _ := compileAndBuild(t, db.cat, `from users | sort {-score, id} | select { id, score }`)
	if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		tightMem := eval.NewMemoryAccount(4096, nil)
		op, err := cpSort.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db.cat,
			Mem:        tightMem,
		})
		if err != nil {
			return err
		}
		if err := op.Open(t.Context()); err != nil {
			_ = op.Close()
			return err
		}
		_, nextErr := op.Next(t.Context())
		closeErr := op.Close()
		if closeErr != nil {
			return closeErr
		}
		if !errors.Is(nextErr, eval.ErrMemoryLimitExceeded) {
			return fmt.Errorf("expected ErrMemoryLimitExceeded, got %w", nextErr)
		}
		if tightMem.Used() != 0 {
			return fmt.Errorf("memory leaked after Sort OOM Close: used=%d", tightMem.Used())
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak after Sort OOM Close: pins=%d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. TopN: Sort + Take bounded heap vs full Sort peak memory!
	cpFullSort, _ := compileAndBuild(t, db.cat, `from users | sort {-age, id} | select { id, age, bio, email }`)
	cpTopN, physTopN := compileAndBuild(
		t,
		db.cat,
		`from users | sort {-age, id} | take 3..7 | select { id, age, bio, email }`,
	)
	if !strings.Contains(physTopN.Explain(), "TopN") {
		t.Fatalf("expected TopN node, got:\n%s", physTopN.Explain())
	}

	var sortPeak, topNPeak, sortChildPeak, topNChildPeak int64
	if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		memSort := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		opS, err := cpFullSort.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Mem: memSort})
		if err != nil {
			return err
		}
		fullRows := collectAllRows(t, opS)
		sortPeak = memSort.Peak()
		sortChildPeak = opS.Children()[0].Stats().PeakMemBytes

		memTop := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		opT, err := cpTopN.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Mem: memTop})
		if err != nil {
			return err
		}
		topRows := collectAllRows(t, opT)
		topNPeak = memTop.Peak()
		topNChildPeak = opT.Children()[0].Stats().PeakMemBytes

		if len(topRows) != 5 {
			return fmt.Errorf("TopN len = %d, want 5", len(topRows))
		}
		for i := range 5 {
			if topRows[i][0].Int64() != fullRows[2+i][0].Int64() {
				return fmt.Errorf("TopN[%d] id=%d, want %d", i, topRows[i][0].Int64(), fullRows[2+i][0].Int64())
			}
		}
		if memSort.Used() != 0 || memTop.Used() != 0 {
			return fmt.Errorf("mem leak: sort=%d topN=%d", memSort.Used(), memTop.Used())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if sortPeak <= 0 || topNPeak <= 0 || topNPeak >= sortPeak {
		t.Fatalf("expected 0 < TopN Peak (%d) < full Sort Peak (%d)", topNPeak, sortPeak)
	}
	if topNChildPeak >= sortChildPeak {
		t.Fatalf("expected TopN child PeakMemBytes (%d) < Sort child PeakMemBytes (%d)", topNChildPeak, sortChildPeak)
	}
}

func TestExec_ConcurrencyEarlyCloseExplainStats(t *testing.T) {
	db := buildExecTestDB(t, 4*1024*1024, 100, false)

	// One immutable *CompiledPlan shared across 8 concurrent goroutines under -race!
	cp, _ := compileAndBuild(
		t,
		db.cat,
		`from users | filter (org_id == $1 && age >= 20) | sort {-age, id} | take 5 | select { id, org_id, age }`,
	)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			org := int64((worker % 5) + 1)
			err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
				mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
				op, err := cp.NewExecution(&exec.ExecContext{
					PageReader: rtx,
					Catalog:    db.cat,
					Mem:        mem,
					Params:     eval.Params{record.IntValue(org)},
				})
				if err != nil {
					return err
				}
				rows := collectAllRows(t, op)
				if len(rows) != 5 {
					return fmt.Errorf("worker %d got %d rows, want 5", worker, len(rows))
				}
				for _, r := range rows {
					if r[1].Int64() != org {
						return fmt.Errorf("worker %d got org %d, want %d", worker, r[1].Int64(), org)
					}
				}
				ex := op.Explain()
				if ex.Name == "" || !strings.Contains(ex.Format(true), "rows_out=5") {
					return fmt.Errorf("unexpected ExplainNode: %s", ex.Format(true))
				}
				// Idempotent double Close().
				if err := op.Close(); err != nil {
					return err
				}
				if mem.Used() != 0 || rtx.PinnedCount() != 0 {
					return fmt.Errorf("leak after Close: mem=%d pins=%d", mem.Used(), rtx.PinnedCount())
				}
				return nil
			})
			errs <- err
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	// Early Close() before EOF on TableScan, IndexScan, and Sort releases all pins & WorkMem.
	for _, q := range []string{
		`from users | select { id, bio }`,
		`from users | filter org_id == 2 | select { id }`,
		`from users | sort {-age, id} | select { id, bio }`,
	} {
		cpEarly, _ := compileAndBuild(t, db.cat, q)
		if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
			mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
			op, err := cpEarly.NewExecution(&exec.ExecContext{
				PageReader: rtx,
				Catalog:    db.cat,
				Mem:        mem,
			})
			if err != nil {
				return err
			}
			if err := op.Open(t.Context()); err != nil {
				return err
			}
			if _, err := op.Next(t.Context()); err != nil {
				return err
			}
			// Close immediately after 1 chunk (before EOF), then call Close again (idempotency).
			if err := op.Close(); err != nil {
				return err
			}
			if err := op.Close(); err != nil {
				return err
			}
			if mem.Used() != 0 {
				return fmt.Errorf("%q early Close leaked memory: %d", q, mem.Used())
			}
			if rtx.PinnedCount() != 0 {
				return fmt.Errorf("%q early Close leaked pins: %d", q, rtx.PinnedCount())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Build rejects nil plan.
	if _, err := exec.Build(nil); !errors.Is(err, eval.ErrInvalidArgument) {
		t.Fatalf("Build(nil) err = %v, want ErrInvalidArgument", err)
	}
	// NewExecution rejects nil CompiledPlan.
	var nilCP *exec.CompiledPlan
	if _, err := nilCP.NewExecution(nil); !errors.Is(err, eval.ErrInvalidArgument) {
		t.Fatalf("nilCP.NewExecution err = %v, want ErrInvalidArgument", err)
	}
}

func TestExec_EdgeCasesAndMultiBatch(t *testing.T) {
	// 1. Multi-batch IndexScan (> 64 rows, forward & reverse) under 16-frame buffer pool.
	const numRows = 320
	db16 := buildExecTestDB(t, int64(pager.MinCacheFrames)*page.PageSize, numRows, true)

	// 240 rows have non-null score (i%4 != 0). Forward & reverse over 4 batches of 64!
	fwdScore, _, _ := runQuery(t, db16, `from users | filter score > 0.0 | sort score | select { id, score }`, nil)
	if len(fwdScore) != 240 {
		t.Fatalf("multi-batch forward IndexScan = %d rows, want 240", len(fwdScore))
	}
	for i := 1; i < len(fwdScore); i++ {
		if fwdScore[i][1].Float64() <= fwdScore[i-1][1].Float64() {
			t.Fatalf("score not strictly ascending at %d", i)
		}
	}
	revScore, _, revScorePhys := runQuery(
		t, db16, `from users | filter score > 0.0 | sort {-score} | select { id, score }`, nil,
	)
	if !strings.Contains(revScorePhys.Explain(), "IndexScan") {
		t.Fatalf("expected reverse IndexScan, got:\n%s", revScorePhys.Explain())
	}
	if len(revScore) != 240 || revScore[0][0].Int64() != fwdScore[239][0].Int64() {
		t.Fatalf("reverse score IndexScan mismatch: len=%d first=%v", len(revScore), revScore[0])
	}

	// Composite index: range on leading column + open-upper + open-lower reverse.
	orgRng, _, _ := runQuery(t, db16, `from users | filter (org_id >= 2 && org_id < 4) | select { id, org_id }`, nil)
	if len(orgRng) != 128 {
		t.Fatalf("org_id in [2,3] got %d rows, want 128", len(orgRng))
	}
	ageGt, _, _ := runQuery(t, db16, `from users | filter (org_id == 2 && age > 50) | select { id, age }`, nil)
	for _, r := range ageGt {
		if r[1].Int64() <= 50 {
			t.Fatalf("age > 50 leaked %d", r[1].Int64())
		}
	}
	ageLtRev, _, _ := runQuery(
		t, db16, `from users | filter (org_id == 2 && age < 30) | sort {-age} | select { id, age }`, nil,
	)
	for i := 1; i < len(ageLtRev); i++ {
		if ageLtRev[i][1].Int64() > ageLtRev[i-1][1].Int64() || ageLtRev[i][1].Int64() >= 30 {
			t.Fatalf("reverse age < 30 invalid at %d: %d", i, ageLtRev[i][1].Int64())
		}
	}

	// 2. Values > DefaultBatchSize (1050 rows) & 0-row Values.
	relRows := make([][]ir.Expr, 1050)
	for i := range relRows {
		relRows[i] = []ir.Expr{&ir.Literal{Value: int64(i + 1), Type: ir.TypeInt}}
	}
	pBigVal := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{Name: "n", Type: ir.TypeInt}},
			Rows:    relRows,
		},
	}
	physBigVal, err := plan.OptimizeQuery(pBigVal, plan.OptimizeOptions{})
	if err != nil {
		t.Fatalf("OptimizeQuery big Values: %v", err)
	}
	cpBigVal, err := exec.Build(physBigVal)
	if err != nil {
		t.Fatalf("Build big Values: %v", err)
	}
	opBigVal, err := cpBigVal.NewExecution(nil)
	if err != nil {
		t.Fatalf("NewExecution big Values: %v", err)
	}
	bigGot := collectAllRows(t, opBigVal)
	if len(bigGot) != 1050 || bigGot[1049][0].Int64() != 1050 {
		t.Fatalf("big Values len=%d last=%v", len(bigGot), bigGot[len(bigGot)-1])
	}
	if opBigVal.Stats().ChunksOut != 2 {
		t.Fatalf("big Values ChunksOut=%d, want 2", opBigVal.Stats().ChunksOut)
	}

	pZeroVal := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{Name: "n", Type: ir.TypeInt}},
			Rows:    nil,
		},
	}
	physZeroVal, _ := plan.OptimizeQuery(pZeroVal, plan.OptimizeOptions{})
	cpZeroVal, _ := exec.Build(physZeroVal)
	opZeroVal, _ := cpZeroVal.NewExecution(nil)
	if got := collectAllRows(t, opZeroVal); len(got) != 0 {
		t.Fatalf("zero Values = %v, want empty", got)
	}

	// 3. Limit runtime edge cases: $1=0, $1=NULL, inverted $1=10..$2=5.
	cpLim, _ := compileAndBuild(t, db16.cat, `from users | sort id | take $1..$2 | select { id }`)
	if err := db16.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		op, err := cpLim.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db16.cat,
			Params:     eval.Params{record.IntValue(1), record.IntValue(0)},
		})
		if err != nil {
			return err
		}
		if got := collectAllRows(t, op); len(got) != 0 {
			return fmt.Errorf("take 1..0 = %v, want empty", got)
		}
		if err := op.Rebind(eval.Params{record.NullValue(), record.IntValue(5)}); err != nil {
			return err
		}
		if got := collectAllRows(t, op); len(got) != 0 {
			return fmt.Errorf("take NULL..5 = %v, want empty", got)
		}
		if err := op.Rebind(eval.Params{record.IntValue(10), record.IntValue(5)}); err != nil {
			return err
		}
		if got := collectAllRows(t, op); len(got) != 0 {
			return fmt.Errorf("take 10..5 = %v, want empty", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 4. TopN tight WorkMem OOM, Offset >= len(rows), and Rebind through TopN -> Filter -> TableScan.
	cpTopNOOM, _ := compileAndBuild(t, db16.cat, `from users | sort {-age, id} | take 50 | select { id, age }`)
	if err := db16.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		tight := eval.NewMemoryAccount(2048, nil)
		op, err := cpTopNOOM.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db16.cat,
			Mem:        tight,
		})
		if err != nil {
			return err
		}
		if err := op.Open(t.Context()); err != nil {
			_ = op.Close()
			return err
		}
		_, nextErr := op.Next(t.Context())
		if closeErr := op.Close(); closeErr != nil {
			return closeErr
		}
		if !errors.Is(nextErr, eval.ErrMemoryLimitExceeded) {
			return fmt.Errorf("TopN OOM got %w, want ErrMemoryLimitExceeded", nextErr)
		}
		if tight.Used() != 0 {
			return fmt.Errorf("TopN OOM leaked memory: %d", tight.Used())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	topNOffset, _, _ := runQuery(t, db16, `from users | sort {-age, id} | take 500..510 | select { id }`, nil)
	if len(topNOffset) != 0 {
		t.Fatalf("TopN offset >= len = %v, want empty", topNOffset)
	}

	// Rebind through TopN -> Filter -> IndexScan/TableScan & Operator.Children()/Schema()/Explain().
	cpRebindTopN, _ := compileAndBuild(
		t, db16.cat, `from users | filter org_id == $1 | sort {-age, id} | take 3 | select { id, org_id, age }`,
	)
	if err := db16.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		op, err := cpRebindTopN.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db16.cat,
			Params:     eval.Params{record.IntValue(1)},
		})
		if err != nil {
			return err
		}
		if len(op.Children()) == 0 || len(op.Schema()) != 3 {
			return fmt.Errorf("unexpected Children=%d Schema=%d", len(op.Children()), len(op.Schema()))
		}
		r1 := collectAllRows(t, op)
		if len(r1) != 3 || r1[0][1].Int64() != 1 {
			return fmt.Errorf("rebind TopN run 1 = %v", r1)
		}
		if err := op.Rebind(eval.Params{record.IntValue(4)}); err != nil {
			return err
		}
		r2 := collectAllRows(t, op)
		if len(r2) != 3 || r2[0][1].Int64() != 4 {
			return fmt.Errorf("rebind TopN run 2 = %v", r2)
		}
		exStr := op.Explain().String()
		if exStr == "" || op.Explain().Format(true) == "" {
			return errors.New("empty Explain output")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExec_LongIndexBoundsAndDynamicRebind(t *testing.T) {
	// 1. > 1900-byte IndexScan text bounds (exact, range >, range <, prefix-sharing range, composite prefix, reverse).
	db := buildExecTestDB(t, 4*1024*1024, 25, false)

	t.Run("long_index_bounds", func(t *testing.T) {
		longA := strings.Repeat("a", 2000)
		longZ := strings.Repeat("z", 2000)
		longMid := "user0010@example.com" + strings.Repeat("m", 1980)

		cpEq, _ := compileAndBuild(t, db.cat, `from users | filter email == $1 | select { id }`)
		cpGt, _ := compileAndBuild(t, db.cat, `from users | filter email > $1 | select { id }`)
		cpLt, _ := compileAndBuild(t, db.cat, `from users | filter email < $1 | select { id }`)
		cpRev, _ := compileAndBuild(t, db.cat, `from users | filter email > $1 | sort {-email} | select { id }`)

		if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
			// Exact >1900B lookup -> 0 rows, no ErrIndexKeyTooLarge.
			opEq, err := cpEq.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: db.cat, Params: eval.Params{record.TextValue(longA)},
			})
			if err != nil {
				return err
			}
			if got := collectAllRows(t, opEq); len(got) != 0 {
				return fmt.Errorf("email == longA got %d rows, want 0", len(got))
			}

			// email > "aaa..."(2000B) -> all 25 "user00XX@example.com" rows.
			opGt, err := cpGt.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: db.cat, Params: eval.Params{record.TextValue(longA)},
			})
			if err != nil {
				return err
			}
			if got := collectAllRows(t, opGt); len(got) != 25 {
				return fmt.Errorf("email > longA got %d rows, want 25", len(got))
			}

			// email > "user0010@example.com..."(2000B) -> only user0011..user0025 (15 rows!).
			if err := opGt.Rebind(eval.Params{record.TextValue(longMid)}); err != nil {
				return err
			}
			gotMid := collectAllRows(t, opGt)
			if len(gotMid) != 15 || gotMid[0][0].Int64() != 11 || gotMid[14][0].Int64() != 25 {
				return fmt.Errorf("email > longMid got %v (len=%d), want ids 11..25", gotMid, len(gotMid))
			}

			// email < "zzz..."(2000B) -> all 25 rows.
			opLt, err := cpLt.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: db.cat, Params: eval.Params{record.TextValue(longZ)},
			})
			if err != nil {
				return err
			}
			if got := collectAllRows(t, opLt); len(got) != 25 {
				return fmt.Errorf("email < longZ got %d rows, want 25", len(got))
			}

			// email < "user0010@example.com..."(2000B) -> user0001..user0010 (10 rows!).
			if err := opLt.Rebind(eval.Params{record.TextValue(longMid)}); err != nil {
				return err
			}
			gotLtMid := collectAllRows(t, opLt)
			if len(gotLtMid) != 10 || gotLtMid[0][0].Int64() != 1 || gotLtMid[9][0].Int64() != 10 {
				return fmt.Errorf("email < longMid got %v (len=%d), want ids 1..10", gotLtMid, len(gotLtMid))
			}

			// Reverse scan with truncated >1900B bound.
			opRev, err := cpRev.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: db.cat, Params: eval.Params{record.TextValue(longMid)},
			})
			if err != nil {
				return err
			}
			gotRev := collectAllRows(t, opRev)
			if len(gotRev) != 15 || gotRev[0][0].Int64() != 25 || gotRev[14][0].Int64() != 11 {
				return fmt.Errorf("reverse email > longMid got %v, want 25..11", gotRev)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Static >1900B bound subsumed by optimizer (email pruned from ProjectedCols -> IndexOnlyScan for id).
		cpStaticGt, staticPhys := compileAndBuild(
			t, db.cat, fmt.Sprintf(`from users | filter email > %q | select { id }`, longMid),
		)
		if !strings.Contains(staticPhys.Explain(), "IndexOnlyScan") {
			t.Fatalf("expected IndexOnlyScan for static long bound, got:\n%s", staticPhys.Explain())
		}
		if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
			op, err := cpStaticGt.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat})
			if err != nil {
				return err
			}
			got := collectAllRows(t, op)
			if len(got) != 15 || got[0][0].Int64() != 11 {
				return fmt.Errorf("static pruned email > longMid got %v, want 11..25", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Composite (org_id, email) index with >1900B bound.
		compPager := openTestPager(t, 4*1024*1024)
		var tblRoot, idxRoot page.ID
		if err := compPager.Update(t.Context(), func(rw pager.PageReadWriter) error {
			tbl, err := btree.CreateTable(t.Context(), rw)
			if err != nil {
				return err
			}
			tblRoot = tbl.Root
			idx, err := btree.CreateIndex(t.Context(), rw, false)
			if err != nil {
				return err
			}
			idxRoot = idx.Root
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		cb := catalog.NewBuilder(1, page.ID(1))
		_ = cb.AddTable(catalog.TableDef{
			Name: "docs", RootPageID: tblRoot, ClusteredPK: true, PKColumns: []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "org_id", Type: ir.TypeInt, Nullable: false},
				{Name: "email", Type: ir.TypeText, Nullable: false},
			},
		})
		_ = cb.AddIndex(catalog.IndexDef{
			Name: "idx_docs_org_email", TableName: "docs", RootPageID: idxRoot,
			Keys: []catalog.IndexKeyDef{{ColumnName: "org_id"}, {ColumnName: "email"}},
		})
		compCat, err := cb.Build()
		if err != nil {
			t.Fatal(err)
		}
		docsDef, _ := compCat.Table("docs")
		docsSpecs := []record.KeyColumnSpec{
			{Type: record.TypeInt, NullsFirst: false},
			{Type: record.TypeText, NullsFirst: false},
		}
		if err := compPager.Update(t.Context(), func(rw pager.PageReadWriter) error {
			bt := btree.Table{Root: tblRoot}
			bi := btree.Index{Root: idxRoot}
			entries := []struct {
				id    int64
				org   int64
				email string
			}{
				{1, 1, "a@x.com"},
				{2, 1, "z@x.com"},
				{3, 2, "z@x.com"},
			}
			for _, e := range entries {
				rb, err := record.EncodeRow(nil, docsDef.RecordSchema(), []record.Value{
					record.IntValue(e.id), record.IntValue(e.org), record.TextValue(e.email),
				})
				if err != nil {
					return err
				}
				if err := bt.Insert(t.Context(), rw, e.id, rb); err != nil {
					return err
				}
				kb, err := record.EncodeKey(nil, docsSpecs, []record.Value{
					record.IntValue(e.org), record.TextValue(e.email),
				})
				if err != nil {
					return err
				}
				if err := bi.Insert(t.Context(), rw, kb, false, e.id, nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		cpCompLong, _ := compileAndBuild(
			t, compCat, fmt.Sprintf(`from docs | filter (org_id == 1 && email >= %q) | select { id }`, longA),
		)
		if err := compPager.View(t.Context(), func(rtx *pager.ReadTx) error {
			op, err := cpCompLong.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: compCat})
			if err != nil {
				return err
			}
			got := collectAllRows(t, op)
			if len(got) != 1 || got[0][0].Int64() != 2 {
				return fmt.Errorf("composite long bound got %v, want [2]", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("sort_topn_rebind", func(t *testing.T) {
		pDynSort, _ := prql.CompileQuery(`from [{ a = $1 }] | sort a`, db.cat)
		physDynSort, _ := plan.OptimizeQuery(pDynSort, plan.OptimizeOptions{Catalog: db.cat})
		cpDynSort, err := exec.Build(physDynSort)
		if err != nil {
			t.Fatalf("Build dyn Sort: %v", err)
		}
		opDynSort, err := cpDynSort.NewExecution(&exec.ExecContext{Params: eval.Params{record.IntValue(42)}})
		if err != nil {
			t.Fatal(err)
		}
		if r1 := collectAllRows(t, opDynSort); len(r1) != 1 || r1[0][0].Int64() != 42 {
			t.Fatalf("dyn Sort run 1 = %v", r1)
		}
		if err := opDynSort.Rebind(eval.Params{record.TextValue("hello")}); err != nil {
			t.Fatal(err)
		}
		if r2 := collectAllRows(t, opDynSort); len(r2) != 1 || r2[0][0].Text() != "hello" {
			t.Fatalf("dyn Sort run 2 = %v", r2)
		}

		pDynTopN, _ := prql.CompileQuery(`from [{ a = $1 }] | sort a | take 1`, db.cat)
		physDynTopN, _ := plan.OptimizeQuery(pDynTopN, plan.OptimizeOptions{Catalog: db.cat})
		cpDynTopN, err := exec.Build(physDynTopN)
		if err != nil {
			t.Fatalf("Build dyn TopN: %v", err)
		}
		opDynTopN, err := cpDynTopN.NewExecution(&exec.ExecContext{Params: eval.Params{record.IntValue(7)}})
		if err != nil {
			t.Fatal(err)
		}
		if r1 := collectAllRows(t, opDynTopN); len(r1) != 1 || r1[0][0].Int64() != 7 {
			t.Fatalf("dyn TopN run 1 = %v", r1)
		}
		if err := opDynTopN.Rebind(eval.Params{record.TextValue("world")}); err != nil {
			t.Fatal(err)
		}
		if r2 := collectAllRows(t, opDynTopN); len(r2) != 1 || r2[0][0].Text() != "world" {
			t.Fatalf("dyn TopN run 2 = %v", r2)
		}
	})

	t.Run("values_batch_unification", func(t *testing.T) {
		pNullFirst, _ := prql.CompileQuery(`from [{ a = $1 }, { a = 5 }]`, db.cat)
		physNullFirst, _ := plan.OptimizeQuery(pNullFirst, plan.OptimizeOptions{Catalog: db.cat})
		cpNullFirst, err := exec.Build(physNullFirst)
		if err != nil {
			t.Fatalf("Build null-first Values: %v", err)
		}
		opNullFirst, err := cpNullFirst.NewExecution(&exec.ExecContext{Params: eval.Params{record.NullValue()}})
		if err != nil {
			t.Fatal(err)
		}
		gotNullFirst := collectAllRows(t, opNullFirst)
		if len(gotNullFirst) != 2 || !gotNullFirst[0][0].IsNull() || gotNullFirst[1][0].Int64() != 5 {
			t.Fatalf("null-first Values = %v, want [NULL, 5]", gotNullFirst)
		}

		pMixNum := &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{{Name: "a", Type: ir.TypeUnknown}},
				Rows: [][]ir.Expr{
					{&ir.Literal{Value: int64(1), Type: ir.TypeInt}},
					{&ir.Literal{Value: float64(2.5), Type: ir.TypeFloat}},
				},
			},
		}
		physMixNum, _ := plan.OptimizeQuery(pMixNum, plan.OptimizeOptions{})
		cpMixNum, err := exec.Build(physMixNum)
		if err != nil {
			t.Fatalf("Build mixed num Values: %v", err)
		}
		opMixNum, err := cpMixNum.NewExecution(nil)
		if err != nil {
			t.Fatal(err)
		}
		gotMixNum := collectAllRows(t, opMixNum)
		if len(gotMixNum) != 2 || gotMixNum[0][0].Float64() != 1.0 || gotMixNum[1][0].Float64() != 2.5 {
			t.Fatalf("mixed num Values = %v, want [1.0, 2.5]", gotMixNum)
		}
	})
}

func TestExec_CrossBatchTypesAndEscapedBlobIndex(t *testing.T) {
	t.Run("multibatch_null_then_int_sort_topn", func(t *testing.T) {
		rows := make([][]ir.Expr, eval.DefaultBatchSize+1)
		for i := range eval.DefaultBatchSize {
			rows[i] = []ir.Expr{&ir.Literal{Value: nil, Type: ir.TypeNull}}
		}
		rows[eval.DefaultBatchSize] = []ir.Expr{&ir.Literal{Value: int64(42), Type: ir.TypeInt}}

		// Sort over 1024 NULLs in batch 0 + int 42 in batch 1.
		pSort := &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{{Name: "a", Type: ir.TypeUnknown}},
				Rows:    rows,
			},
			Transforms: []ir.Transform{
				&ir.Sort{Fields: []ir.SortField{{Expr: &ir.ColumnRef{Index: 0, Name: "a"}}}},
			},
		}
		physSort, err := plan.OptimizeQuery(pSort, plan.OptimizeOptions{})
		if err != nil {
			t.Fatalf("OptimizeQuery sort: %v", err)
		}
		cpSort, err := exec.Build(physSort)
		if err != nil {
			t.Fatalf("Build sort: %v", err)
		}
		opSort, err := cpSort.NewExecution(nil)
		if err != nil {
			t.Fatal(err)
		}
		gotSort := collectAllRows(t, opSort)
		if len(gotSort) != eval.DefaultBatchSize+1 || gotSort[0][0].Int64() != 42 || !gotSort[1][0].IsNull() {
			t.Fatalf("sort null->int got len=%d first=%v second=%v", len(gotSort), gotSort[0], gotSort[1])
		}

		// TopN over 1024 NULLs in batch 0 + int 42 in batch 1.
		pTopN := &ir.Pipeline{
			Relation: pSort.Relation,
			Transforms: []ir.Transform{
				&ir.Sort{Fields: []ir.SortField{{Expr: &ir.ColumnRef{Index: 0, Name: "a"}}}},
				&ir.Take{End: &ir.Literal{Value: int64(1), Type: ir.TypeInt}},
			},
		}
		physTopN, err := plan.OptimizeQuery(pTopN, plan.OptimizeOptions{})
		if err != nil {
			t.Fatalf("OptimizeQuery topN: %v", err)
		}
		cpTopN, err := exec.Build(physTopN)
		if err != nil {
			t.Fatalf("Build topN: %v", err)
		}
		opTopN, err := cpTopN.NewExecution(nil)
		if err != nil {
			t.Fatal(err)
		}
		gotTopN := collectAllRows(t, opTopN)
		if len(gotTopN) != 1 || gotTopN[0][0].Int64() != 42 {
			t.Fatalf("topN null->int got %v, want [42]", gotTopN)
		}
	})

	t.Run("multibatch_int_then_float_sort_topn", func(t *testing.T) {
		rows := make([][]ir.Expr, eval.DefaultBatchSize+1)
		for i := range eval.DefaultBatchSize {
			rows[i] = []ir.Expr{&ir.Literal{Value: int64(i + 10), Type: ir.TypeInt}}
		}
		rows[eval.DefaultBatchSize] = []ir.Expr{&ir.Literal{Value: float64(2.5), Type: ir.TypeFloat}}

		pTopN := &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{{Name: "a", Type: ir.TypeUnknown}},
				Rows:    rows,
			},
			Transforms: []ir.Transform{
				&ir.Sort{Fields: []ir.SortField{{Expr: &ir.ColumnRef{Index: 0, Name: "a"}}}},
				&ir.Take{End: &ir.Literal{Value: int64(2), Type: ir.TypeInt}},
			},
		}
		physTopN, err := plan.OptimizeQuery(pTopN, plan.OptimizeOptions{})
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		cpTopN, err := exec.Build(physTopN)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		opTopN, err := cpTopN.NewExecution(nil)
		if err != nil {
			t.Fatal(err)
		}
		gotTopN := collectAllRows(t, opTopN)
		if len(gotTopN) != 2 || gotTopN[0][0].Float64() != 2.5 || gotTopN[1][0].Float64() != 10.0 {
			t.Fatalf("topN int->float got %v, want [2.5, 10.0]", gotTopN)
		}
	})

	t.Run("multibatch_genuine_bool_then_int_rejected", func(t *testing.T) {
		rows := make([][]ir.Expr, eval.DefaultBatchSize+1)
		for i := range eval.DefaultBatchSize {
			rows[i] = []ir.Expr{&ir.Literal{Value: false, Type: ir.TypeBool}}
		}
		rows[eval.DefaultBatchSize] = []ir.Expr{&ir.Literal{Value: int64(42), Type: ir.TypeInt}}

		p := &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{{Name: "a", Type: ir.TypeUnknown}},
				Rows:    rows,
			},
		}
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{})
		if err != nil {
			t.Fatalf("OptimizeQuery: %v", err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		op, err := cp.NewExecution(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Open(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = op.Close() }()
		if _, err := op.Next(t.Context()); err != nil {
			t.Fatalf("batch 0 failed unexpectedly: %v", err)
		}
		if _, err := op.Next(t.Context()); !errors.Is(err, record.ErrTypeMismatch) {
			t.Fatalf("batch 1 err = %v, want record.ErrTypeMismatch", err)
		}
	})

	t.Run("escaped_zero_byte_blob_long_index_scan", func(t *testing.T) {
		p := openTestPager(t, 4*1024*1024)
		var tblRoot, idxRoot page.ID
		if err := p.Update(t.Context(), func(rw pager.PageReadWriter) error {
			tbl, err := btree.CreateTable(t.Context(), rw)
			if err != nil {
				return err
			}
			tblRoot = tbl.Root
			idx, err := btree.CreateIndex(t.Context(), rw, false)
			if err != nil {
				return err
			}
			idxRoot = idx.Root
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		b := catalog.NewBuilder(1, page.ID(1))
		_ = b.AddTable(catalog.TableDef{
			Name: "blobs", RootPageID: tblRoot, ClusteredPK: true, PKColumns: []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "payload", Type: ir.TypeBlob, Nullable: false},
			},
		})
		_ = b.AddIndex(catalog.IndexDef{
			Name: "idx_blobs_payload", TableName: "blobs", RootPageID: idxRoot,
			Keys: []catalog.IndexKeyDef{{ColumnName: "payload"}},
		})
		cat, err := b.Build()
		if err != nil {
			t.Fatal(err)
		}
		tblDef, _ := cat.Table("blobs")
		specs := []record.KeyColumnSpec{{Type: record.TypeBlob, NullsFirst: false}}
		rawRows := []struct {
			id int64
			b  []byte
		}{
			{1, []byte{0x00, 0x01, 0x02}},
			{2, make([]byte, 948)},
			{3, append(make([]byte, 948), 0x01)},
			{4, []byte{0x7f, 0x80}},
		}
		if err := p.Update(t.Context(), func(rw pager.PageReadWriter) error {
			bt := btree.Table{Root: tblRoot}
			bi := btree.Index{Root: idxRoot}
			for _, r := range rawRows {
				rb, err := record.EncodeRow(nil, tblDef.RecordSchema(), []record.Value{
					record.IntValue(r.id), record.BlobValue(r.b),
				})
				if err != nil {
					return err
				}
				if err := bt.Insert(t.Context(), rw, r.id, rb); err != nil {
					return err
				}
				kb, err := record.EncodeKey(nil, specs, []record.Value{record.BlobValue(r.b)})
				if err != nil {
					return err
				}
				if err := bi.Insert(t.Context(), rw, kb, false, r.id, nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// 950 zero bytes + 0x05 -> > 1900 escaped bytes; truncates to 948 zero bytes so row 2 must be filtered out!
		longZeroBlob := append(make([]byte, 950), 0x05)
		pFwd := &ir.Pipeline{
			Source: "blobs",
			Transforms: []ir.Transform{
				&ir.Filter{
					Predicate: &ir.Binary{
						Op:    token.TokenGt,
						Left:  &ir.ColumnRef{Index: 1, Name: "payload", Type: ir.TypeBlob},
						Right: &ir.Param{Index: 1, Name: "1", Type: ir.TypeBlob},
						Type:  ir.TypeBool,
					},
				},
				&ir.Sort{
					Fields: []ir.SortField{{Expr: &ir.ColumnRef{Index: 1, Name: "payload", Type: ir.TypeBlob}}},
				},
			},
		}
		physFwd, err := plan.OptimizeQuery(pFwd, plan.OptimizeOptions{Catalog: cat})
		if err != nil {
			t.Fatalf("OptimizeQuery blob fwd: %v", err)
		}
		cpFwd, err := exec.Build(physFwd)
		if err != nil {
			t.Fatalf("Build blob fwd: %v", err)
		}

		pRev := &ir.Pipeline{
			Source: "blobs",
			Transforms: []ir.Transform{
				pFwd.Transforms[0],
				&ir.Sort{
					Fields: []ir.SortField{
						{Expr: &ir.ColumnRef{Index: 1, Name: "payload", Type: ir.TypeBlob}, Desc: true},
					},
				},
			},
		}
		physRev, err := plan.OptimizeQuery(pRev, plan.OptimizeOptions{Catalog: cat})
		if err != nil {
			t.Fatalf("OptimizeQuery blob rev: %v", err)
		}
		cpRev, err := exec.Build(physRev)
		if err != nil {
			t.Fatalf("Build blob rev: %v", err)
		}

		if err := p.View(t.Context(), func(rtx *pager.ReadTx) error {
			opFwd, err := cpFwd.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: cat, Params: eval.Params{record.BlobValue(longZeroBlob)},
			})
			if err != nil {
				return err
			}
			gotFwd := collectAllRows(t, opFwd)
			if len(gotFwd) != 3 || gotFwd[0][0].Int64() != 3 || gotFwd[1][0].Int64() != 1 || gotFwd[2][0].Int64() != 4 {
				return fmt.Errorf("blob fwd got %v, want ids [3, 1, 4]", gotFwd)
			}

			opRev, err := cpRev.NewExecution(&exec.ExecContext{
				PageReader: rtx, Catalog: cat, Params: eval.Params{record.BlobValue(longZeroBlob)},
			})
			if err != nil {
				return err
			}
			gotRev := collectAllRows(t, opRev)
			if len(gotRev) != 3 || gotRev[0][0].Int64() != 4 || gotRev[1][0].Int64() != 1 || gotRev[2][0].Int64() != 3 {
				return fmt.Errorf("blob rev got %v, want ids [4, 1, 3]", gotRev)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("tablescan_next_before_open_and_maxint64_limit", func(t *testing.T) {
		db := buildExecTestDB(t, 4*1024*1024, 3, false)
		cpTbl, _ := compileAndBuild(t, db.cat, `from users | select { id }`)
		opTbl, err := cpTbl.NewExecution(&exec.ExecContext{Catalog: db.cat})
		if err != nil {
			t.Fatal(err)
		}
		if ch, err := opTbl.Next(t.Context()); err != nil || ch != nil {
			t.Fatalf("TableScan.Next before Open = (%v, %v), want (nil, nil)", ch, err)
		}

		physMaxOff := &plan.PhysicalPlan{
			Root: &plan.PhysicalLimit{
				Input:   &plan.PhysicalValues{Columns: []ir.Column{{Name: "id", Type: ir.TypeInt}}},
				Offset:  math.MaxInt64,
				EndExpr: &ir.Literal{Value: int64(5), Type: ir.TypeInt},
			},
			Schema: []ir.Column{{Name: "id", Type: ir.TypeInt}},
		}
		cpMaxOff, err := exec.Build(physMaxOff)
		if err != nil {
			t.Fatal(err)
		}
		opMaxOff, err := cpMaxOff.NewExecution(nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := collectAllRows(t, opMaxOff); len(got) != 0 {
			t.Fatalf("maxInt64 offset Limit = %v, want empty", got)
		}
	})
}

type tableForbidPageReader struct {
	inner     pager.PageReader
	forbidIDs map[page.ID]bool
	reads     int64
}

func (r *tableForbidPageReader) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	if r.forbidIDs[id] {
		return pager.PageView{}, fmt.Errorf("unexpected primary table page read %d during IndexOnlyScan", id)
	}
	r.reads++
	return r.inner.ReadPage(ctx, id)
}

func (r *tableForbidPageReader) UsableSize() int                 { return r.inner.UsableSize() }
func (r *tableForbidPageReader) TotalPages() uint32              { return r.inner.TotalPages() }
func (r *tableForbidPageReader) Superblock() page.SuperblockMeta { return r.inner.Superblock() }

func TestIndexOnlyScan_ZeroTableReadsAndLosslessDecode(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, 4*1024*1024)

	var tblRoot, idxOrgCovRoot, idxEmailUniqueCovRoot, idxScoreCovRoot, idxTruncTextRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = tb.Root
		i1, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		idxOrgCovRoot = i1.Root
		i2, err := btree.CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		idxEmailUniqueCovRoot = i2.Root
		i3, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		idxScoreCovRoot = i3.Root
		i4, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		idxTruncTextRoot = i4.Root
		return nil
	}); err != nil {
		t.Fatalf("create btrees: %v", err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		Name: "Role",
		Members: []ir.EnumMember{
			{Name: "guest", Value: 0},
			{Name: "admin", Value: 1},
		},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddType(catalog.CompositeDef{
		Name: "Addr",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 1, Name: "city", Type: ir.TypeText},
			{FieldID: 2, Name: "zip", Type: ir.TypeInt},
		},
	}); err != nil {
		t.Fatalf("AddComposite: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "cov_tbl",
		RootPageID:  tblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "org_id", Type: ir.TypeInt, Nullable: false},
			{Name: "email", Type: ir.TypeText, Nullable: false, Unique: true},
			{Name: "score", Type: ir.TypeFloat, Nullable: true},
			{Name: "role", Type: ir.TypeEnum, TypeName: "Role", Nullable: true},
			{Name: "addr", Type: ir.TypeComposite, TypeName: "Addr", Nullable: true},
			{Name: "bio", Type: ir.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:       "idx_cov_org",
			TableName:  "cov_tbl",
			RootPageID: idxOrgCovRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}},
			Include:    []string{"email", "score", "role", "addr"},
		},
		{
			Name:       "idx_cov_email_u",
			TableName:  "cov_tbl",
			RootPageID: idxEmailUniqueCovRoot,
			Unique:     true,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "email"}},
			Include:    []string{"org_id", "score"},
		},
		{
			Name:       "idx_cov_score",
			TableName:  "cov_tbl",
			RootPageID: idxScoreCovRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
			Include:    []string{"score"},
		},
		{
			Name:       "idx_cov_email_range",
			TableName:  "cov_tbl",
			RootPageID: idxTruncTextRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "email"}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}
	if err := b.AddView(catalog.ViewDef{
		Name:           "v_cov_users",
		CanonicalQuery: `from cov_tbl | filter org_id >= 1 | select { uid = id, org_id, email, score, bio }`,
	}); err != nil {
		t.Fatalf("AddView: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build catalog: %v", err)
	}

	tblDef, _ := cat.Table("cov_tbl")
	recSchema := tblDef.RecordSchema()
	roleCol := recSchema.Column(4)
	addrCol := recSchema.Column(5)
	incOrgSchema, err := record.NewSchema([]record.ColumnSpec{
		recSchema.Column(2), recSchema.Column(3), roleCol, addrCol,
	})
	if err != nil {
		t.Fatalf("incOrgSchema: %v", err)
	}
	incEmailSchema, err := record.NewSchema([]record.ColumnSpec{
		recSchema.Column(1), recSchema.Column(3),
	})
	if err != nil {
		t.Fatalf("incEmailSchema: %v", err)
	}
	incScoreSchema, err := record.NewSchema([]record.ColumnSpec{
		recSchema.Column(3),
	})
	if err != nil {
		t.Fatalf("incScoreSchema: %v", err)
	}

	negZero := math.Copysign(0, -1)
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		btTbl := btree.Table{Root: tblRoot}
		btOrg := btree.Index{Root: idxOrgCovRoot}
		btEmailU := btree.Index{Root: idxEmailUniqueCovRoot, Unique: true}
		btScore := btree.Index{Root: idxScoreCovRoot}
		btEmailR := btree.Index{Root: idxTruncTextRoot}

		type seedRow struct {
			id    int64
			org   int64
			email string
			score record.Value
			role  record.Value
			addr  record.Value
		}
		seeds := []seedRow{
			{
				id: 1, org: 10, email: "a@x.com",
				score: record.FloatValue(negZero),
				role:  record.EnumValue(1),
				addr:  record.StructValue([]record.Value{record.TextValue("NBO"), record.IntValue(100)}),
			},
			{
				id: 2, org: 10, email: "b@x.com",
				score: record.NullValue(),
				role:  record.NullValue(),
				addr:  record.NullValue(),
			},
			{
				id: 3, org: 20, email: "c@x.com",
				score: record.FloatValue(9.5),
				role:  record.EnumValue(0),
				addr:  record.StructValue([]record.Value{record.TextValue("NYC"), record.NullValue()}),
			},
		}
		for _, s := range seeds {
			bio := "bio-" + strings.Repeat("z", 18000)
			rowVals := []record.Value{
				record.IntValue(s.id),
				record.IntValue(s.org),
				record.TextValue(s.email),
				s.score,
				s.role,
				s.addr,
				record.TextValue(bio),
			}
			rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, recSchema, rowVals, record.DefaultInlineTargetBytes, nil)
			if err != nil {
				return err
			}
			if err := btTbl.Insert(ctx, rw, s.id, rb); err != nil {
				return err
			}

			kOrg, _ := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeInt}},
				[]record.Value{record.IntValue(s.org)},
			)
			incOrg, err := record.EncodeRow(nil, incOrgSchema, []record.Value{
				record.TextValue(s.email), s.score, s.role, s.addr,
			})
			if err != nil {
				return err
			}
			if err := btOrg.Insert(ctx, rw, kOrg, false, s.id, incOrg); err != nil {
				return err
			}

			kEmail, _ := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeText}},
				[]record.Value{record.TextValue(s.email)},
			)
			incEmail, err := record.EncodeRow(nil, incEmailSchema, []record.Value{
				record.IntValue(s.org), s.score,
			})
			if err != nil {
				return err
			}
			if err := btEmailU.Insert(ctx, rw, kEmail, false, s.id, incEmail); err != nil {
				return err
			}
			if err := btEmailR.Insert(ctx, rw, kEmail, false, s.id, nil); err != nil {
				return err
			}

			kScore, _ := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeFloat}},
				[]record.Value{s.score},
			)
			incScore, err := record.EncodeRow(nil, incScoreSchema, []record.Value{s.score})
			if err != nil {
				return err
			}
			if err := btScore.Insert(ctx, rw, kScore, s.score.IsNull(), s.id, incScore); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed cov_tbl: %v", err)
	}

	runNoTableReads := func(
		query string,
		params eval.Params,
		checkRebind eval.Params,
	) ([][]record.Value, exec.Operator) {
		t.Helper()
		cp, phys := compileAndBuild(t, cat, query)
		if !strings.Contains(phys.Explain(), "IndexOnlyScan(") {
			t.Fatalf("%q: expected IndexOnlyScan in physical plan, got:\n%s", query, phys.Explain())
		}
		var rows [][]record.Value
		var op exec.Operator
		err := p.View(ctx, func(rtx *pager.ReadTx) error {
			forbid := &tableForbidPageReader{
				inner:     rtx,
				forbidIDs: map[page.ID]bool{tblRoot: true},
			}
			var err error
			op, err = cp.NewExecution(&exec.ExecContext{
				PageReader: forbid,
				Catalog:    cat,
				Params:     params,
			})
			if err != nil {
				return err
			}
			rows = collectAllRows(t, op)
			if checkRebind != nil {
				if err := op.Rebind(checkRebind); err != nil {
					return err
				}
				_ = collectAllRows(t, op)
			}
			if rtx.PinnedCount() != 0 {
				return fmt.Errorf("pin leak: %d", rtx.PinnedCount())
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%q failed: %v", query, err)
		}
		return rows, op
	}

	// 1. Covering INCLUDE with NULLs, -0.0 float, Enum, Composite struct, and Clustered PK via RowKey.
	rows1, op1 := runNoTableReads(
		`from cov_tbl | filter org_id == 10 | sort id | select { id, org_id, email, score, role, addr }`,
		nil,
		nil,
	)
	if len(rows1) != 2 {
		t.Fatalf("rows1 len = %d, want 2: %v", len(rows1), rows1)
	}
	if rows1[0][0].Int64() != 1 || rows1[0][2].Text() != "a@x.com" ||
		rows1[0][3].Float64() != 0.0 || rows1[0][4].Enum() != 1 ||
		rows1[0][5].StructFields()[0].Text() != "NBO" {
		t.Fatalf("row 0 mismatch: %#v", rows1[0])
	}
	if rows1[1][0].Int64() != 2 || !rows1[1][3].IsNull() || !rows1[1][4].IsNull() || !rows1[1][5].IsNull() {
		t.Fatalf("row 1 NULLs mismatch: %#v", rows1[1])
	}
	if op1.Explain().Name != "IndexOnlyScan" && !strings.Contains(op1.Explain().String(), "IndexOnlyScan") {
		t.Fatalf("expected IndexOnlyScan in exec Explain(), got %s", op1.Explain().String())
	}

	// 2. Unique exact lookup + Rebind + Reverse + Limit.
	rows2, _ := runNoTableReads(
		`from cov_tbl | filter email == $1 | select { id, org_id, email, score }`,
		eval.Params{record.TextValue("a@x.com")},
		eval.Params{record.TextValue("c@x.com")},
	)
	if len(rows2) != 1 || rows2[0][0].Int64() != 1 || rows2[0][1].Int64() != 10 {
		t.Fatalf("unique exact IndexOnlyScan mismatch: %v", rows2)
	}

	// 3. Reverse scan on Float INCLUDE index preserving exact float values.
	rows3, _ := runNoTableReads(
		`from cov_tbl | filter score >= -1.0 | sort {-score} | take 2 | select { id, score }`,
		nil,
		nil,
	)
	if len(rows3) != 2 || rows3[0][0].Int64() != 3 || rows3[0][1].Float64() != 9.5 ||
		rows3[1][0].Int64() != 1 || rows3[1][1].Float64() != 0.0 {
		t.Fatalf("reverse float INCLUDE IndexOnlyScan mismatch: %v", rows3)
	}

	// 4. Truncated long-string bound (> 1900 bytes) on key-only IndexOnlyScan without reading table.
	longBound := "b" + strings.Repeat("x", 2500)
	rows4, _ := runNoTableReads(
		`from cov_tbl | filter email > $1 | select { id, email }`,
		eval.Params{record.TextValue(longBound)},
		nil,
	)
	if len(rows4) != 1 || rows4[0][1].Text() != "c@x.com" {
		t.Fatalf("truncated bound IndexOnlyScan mismatch: %v", rows4)
	}

	// 5. View execution skips TOAST column `bio` when outer query only projects `email`.
	dbView := &testDB{pager: p, cat: cat}
	vRows, _, vPhys := runQuery(t, dbView, `from v_cov_users | filter uid == 1 | select { email }`, nil)
	if len(vRows) != 1 || vRows[0][0].Text() != "a@x.com" {
		t.Fatalf("view execution mismatch: %v", vRows)
	}
	if strings.Contains(vPhys.Explain(), "bio") {
		t.Fatalf("expected bio TOAST column pruned through view, got:\n%s", vPhys.Explain())
	}
}

func TestExprAndCompositeIndexExecution(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, 4*1024*1024)

	var tblRoot, idxZipRoot, idxLowerRoot, idxJSONRoot, idxOrgLowerRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		bt, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = bt.Root
		for _, spec := range []struct {
			dst    *page.ID
			unique bool
		}{
			{&idxZipRoot, false},
			{&idxLowerRoot, true},
			{&idxJSONRoot, false},
			{&idxOrgLowerRoot, false},
		} {
			idx, err := btree.CreateIndex(ctx, rw, spec.unique)
			if err != nil {
				return err
			}
			*spec.dst = idx.Root
		}
		return nil
	}); err != nil {
		t.Fatalf("create btrees: %v", err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddType(catalog.CompositeDef{
		Name: "Location",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 1, Name: "city", Type: ir.TypeText},
			{FieldID: 2, Name: "zip", Type: ir.TypeInt},
		},
	}); err != nil {
		t.Fatalf("AddType: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "docs",
		RootPageID:  tblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "org_id", Type: ir.TypeInt, Nullable: false},
			{Name: "name", Type: ir.TypeText, Nullable: false},
			{Name: "location", Type: ir.TypeComposite, TypeName: "Location", Nullable: true},
			{Name: "meta", Type: ir.TypeJSON, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	preCat, err := b.Build()
	if err != nil {
		t.Fatalf("preBuild: %v", err)
	}
	roots := []page.ID{idxZipRoot, idxLowerRoot, idxJSONRoot, idxOrgLowerRoot}
	for i, ddl := range []string{
		`create index idx_docs_zip on docs { location.zip }`,
		`create unique index idx_docs_lower on docs { (text.lower name) }`,
		`create index idx_docs_json on docs { (json.get "$.kind" meta) }`,
		`create index idx_docs_org_lower on docs { org_id, (text.lower name) }`,
	} {
		stmts, err := prql.Compile(ddl, preCat)
		if err != nil {
			t.Fatalf("Compile %q: %v", ddl, err)
		}
		ci := stmts[0].(*ir.CreateIndexStmt)
		keys := make([]catalog.IndexKeyDef, len(ci.Keys))
		for j, k := range ci.Keys {
			colName := k.Column
			if colName == "" && len(k.Segments) > 0 {
				colName = strings.Join(k.Segments, ".")
			}
			keys[j] = catalog.IndexKeyDef{
				ColumnName: colName,
				Segments:   slices.Clone(k.Segments),
				Expr:       k.Expr,
				ExprText:   k.ExprText,
			}
		}
		if err := b.AddIndex(catalog.IndexDef{
			Name:       ci.Name,
			TableName:  "docs",
			RootPageID: roots[i],
			Unique:     ci.Unique,
			Keys:       keys,
		}); err != nil {
			t.Fatalf("AddIndex %s: %v", ci.Name, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	tblDef, _ := cat.Table("docs")
	recSchema := tblDef.RecordSchema()

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		btTbl := btree.Table{Root: tblRoot}
		btZip := btree.Index{Root: idxZipRoot}
		btLow := btree.Index{Root: idxLowerRoot, Unique: true}
		btJSON := btree.Index{Root: idxJSONRoot}
		btOrgLow := btree.Index{Root: idxOrgLowerRoot}

		type seed struct {
			id      int64
			org     int64
			name    string
			city    string
			zip     int64
			kind    string
			nullLoc bool
		}
		seeds := []seed{
			{id: 1, org: 1, name: "Alice", city: "NYC", zip: 10001, kind: "book"},
			{id: 2, org: 1, name: "Bob", city: "LA", zip: 90001, kind: "film"},
			{id: 3, org: 2, name: "Carol", city: "BOS", zip: 10001, kind: "book"},
			{id: 4, org: 2, name: "Dave", nullLoc: true, kind: ""},
		}
		for _, s := range seeds {
			var locVal record.Value
			var zipVal record.Value
			if s.nullLoc {
				locVal = record.NullValue()
				zipVal = record.NullValue()
			} else {
				locVal = record.StructValue([]record.Value{record.TextValue(s.city), record.IntValue(s.zip)})
				zipVal = record.IntValue(s.zip)
			}
			jsonStr := `{}`
			var kindVal record.Value
			if s.kind != "" {
				jsonStr = fmt.Sprintf(`{"kind":%q}`, s.kind)
				kindVal = record.TextValue(s.kind)
			} else {
				kindVal = record.NullValue()
			}
			jv, err := record.JSONTextValue([]byte(jsonStr))
			if err != nil {
				return err
			}
			rowVals := []record.Value{
				record.IntValue(s.id),
				record.IntValue(s.org),
				record.TextValue(s.name),
				locVal,
				jv,
			}
			rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, recSchema, rowVals, record.DefaultInlineTargetBytes, nil)
			if err != nil {
				return err
			}
			if err := btTbl.Insert(ctx, rw, s.id, rb); err != nil {
				return err
			}
			kZip, _ := record.EncodeKey(nil, []record.KeyColumnSpec{{Type: record.TypeInt}}, []record.Value{zipVal})
			if err := btZip.Insert(ctx, rw, kZip, zipVal.IsNull(), s.id, nil); err != nil {
				return err
			}
			low := record.TextValue(strings.ToLower(s.name))
			kLow, _ := record.EncodeKey(nil, []record.KeyColumnSpec{{Type: record.TypeText}}, []record.Value{low})
			if err := btLow.Insert(ctx, rw, kLow, false, s.id, nil); err != nil {
				return err
			}
			kJSON, _ := record.EncodeKey(nil, []record.KeyColumnSpec{{Dynamic: true}}, []record.Value{kindVal})
			if err := btJSON.Insert(ctx, rw, kJSON, kindVal.IsNull(), s.id, nil); err != nil {
				return err
			}
			kOrgLow, _ := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeInt}, {Type: record.TypeText}},
				[]record.Value{record.IntValue(s.org), low},
			)
			if err := btOrgLow.Insert(ctx, rw, kOrgLow, false, s.id, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed docs: %v", err)
	}

	db := &testDB{pager: p, cat: cat}

	// 1. Composite subfield index lookup + symmetric flip.
	rowsZip, _, physZip := runQuery(
		t,
		db,
		`from docs | filter 10001 == location.zip | sort id | select { id, name }`,
		nil,
	)
	if !strings.Contains(physZip.Explain(), "idx_docs_zip") || len(rowsZip) != 2 ||
		rowsZip[0][0].Int64() != 1 || rowsZip[1][0].Int64() != 3 {
		t.Fatalf("zip index exec = %v\n%s", rowsZip, physZip.Explain())
	}

	// 2. Expression index (text.lower name) + Rebind + >1900 byte truncated bound.
	cpLow, physLow := compileAndBuild(t, cat, `from docs | filter (text.lower name) == $1 | select { id, name }`)
	if !strings.Contains(physLow.Explain(), "idx_docs_lower") {
		t.Fatalf("expected idx_docs_lower, got:\n%s", physLow.Explain())
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		op, err := cpLow.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    cat,
			Params:     eval.Params{record.TextValue("alice")},
		})
		if err != nil {
			return err
		}
		defer func() { _ = op.Close() }()
		r1 := collectAllRows(t, op)
		if len(r1) != 1 || r1[0][0].Int64() != 1 {
			return fmt.Errorf("lower(alice) = %v", r1)
		}
		if err := op.Rebind(eval.Params{record.TextValue("carol")}); err != nil {
			return err
		}
		r2 := collectAllRows(t, op)
		if len(r2) != 1 || r2[0][0].Int64() != 3 {
			return fmt.Errorf("rebind lower(carol) = %v", r2)
		}
		if err := op.Rebind(eval.Params{record.TextValue("b" + strings.Repeat("x", 2200))}); err != nil {
			return err
		}
		r3 := collectAllRows(t, op)
		if len(r3) != 0 {
			return fmt.Errorf("truncated long lower bound = %v, want 0 rows", r3)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. json.get index lookup.
	rowsJSON, _, physJSON := runQuery(
		t,
		db,
		`from docs | filter (json.get "$.kind" meta) == "book" | sort id | select { id }`,
		nil,
	)
	if !strings.Contains(physJSON.Explain(), "idx_docs_json") || len(rowsJSON) != 2 ||
		rowsJSON[0][0].Int64() != 1 || rowsJSON[1][0].Int64() != 3 {
		t.Fatalf("json.get index exec = %v\n%s", rowsJSON, physJSON.Explain())
	}

	// 4. Multi-key prefix + Sort elimination on expression index.
	rowsOrgLow, _, physOrgLow := runQuery(
		t,
		db,
		`from docs | filter org_id == 1 && (text.lower name) >= "a" | sort { -(text.lower name) } | select { id }`,
		nil,
	)
	if !strings.Contains(physOrgLow.Explain(), "idx_docs_org_lower") ||
		strings.Contains(physOrgLow.Explain(), "Sort(") ||
		len(rowsOrgLow) != 2 || rowsOrgLow[0][0].Int64() != 2 ||
		rowsOrgLow[1][0].Int64() != 1 {
		t.Fatalf("multi-key expr sort elim = %v\n%s", rowsOrgLow, physOrgLow.Explain())
	}
}

func TestIndexUnionExecutionAndSafety(t *testing.T) {
	ctx := t.Context()
	// Minimum 16-frame Clock Pool (16 * 8 KiB = 128 KiB) + >64 rows + TOAST columns!
	db := buildExecTestDB(t, int64(pager.MinCacheFrames)*page.PageSize, 120, true)

	// 1. Overlapping OR branches across PK + secondary index under 16-frame pool:
	//    id <= 20 matches 1..20; org_id == 1 matches 5,10,15,20,25..120 (overlap at 5,10,15,20!).
	rows, stats, phys := runQuery(
		t,
		db,
		`from users | filter id <= 20 || org_id == 1 | sort id | select { id, org_id, bio }`,
		nil,
	)
	if !strings.Contains(phys.Explain(), "IndexUnion(") {
		t.Fatalf("expected IndexUnion in plan:\n%s", phys.Explain())
	}
	wantIDs := make(map[int64]bool)
	for id := int64(1); id <= 120; id++ {
		if id <= 20 || (id%5)+1 == 1 {
			wantIDs[id] = true
		}
	}
	if len(rows) != len(wantIDs) {
		t.Fatalf("IndexUnion row count = %d, want %d (stats=%+v)", len(rows), len(wantIDs), stats)
	}
	for _, r := range rows {
		id := r[0].Int64()
		if !wantIDs[id] {
			t.Fatalf("unexpected id %d", id)
		}
		delete(wantIDs, id)
	}
	if len(wantIDs) != 0 {
		t.Fatalf("missing ids: %v", wantIDs)
	}

	// 2. Parameterized OR + Rebind + Explain + zero-leak Close + early Close.
	cp, physParam := compileAndBuild(
		t,
		db.cat,
		`from users | filter (org_id == $1 && age >= 50) || email == $2 | sort id | select { id, email }`,
	)
	if !strings.Contains(physParam.Explain(), "IndexUnion(") {
		t.Fatalf("expected IndexUnion for parameterized OR, got:\n%s", physParam.Explain())
	}
	mem := eval.NewMemoryAccount(1<<20, nil)
	if err := db.pager.View(ctx, func(rtx *pager.ReadTx) error {
		op, err := cp.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db.cat,
			Mem:        mem,
			Params:     eval.Params{record.IntValue(2), record.TextValue("user0005@example.com")},
		})
		if err != nil {
			return err
		}
		r1 := collectAllRows(t, op)
		if len(r1) == 0 {
			_ = op.Close()
			return errors.New("expected non-empty parameterized IndexUnion result")
		}
		exp := op.Explain()
		if exp.Name != "Project" && !strings.Contains(exp.String(), "IndexUnion") {
			_ = op.Close()
			return fmt.Errorf("expected IndexUnion in exec Explain, got:\n%s", exp.String())
		}
		// Rebind with new parameters.
		if err := op.Rebind(eval.Params{record.IntValue(3), record.TextValue("user0001@example.com")}); err != nil {
			_ = op.Close()
			return err
		}
		if err := op.Open(ctx); err != nil {
			_ = op.Close()
			return err
		}
		// Early Close after 1 Next() call must leak 0 bytes and 0 pins.
		if _, err := op.Next(ctx); err != nil {
			_ = op.Close()
			return err
		}
		if err := op.Close(); err != nil {
			return err
		}
		if mem.Used() != 0 {
			return fmt.Errorf("WorkMem leak after Close: %d bytes", mem.Used())
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak after Close: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. WorkMem exhaustion during IndexUnion RowKey dedup returns ErrMemoryLimitExceeded.
	cpBig, _ := compileAndBuild(t, db.cat, `from users | filter id <= 50 || org_id == 1 | select { id }`)
	var openMemBytes int64
	if err := db.pager.View(ctx, func(rtx *pager.ReadTx) error {
		probeMem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		op, err := cpBig.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Mem: probeMem})
		if err != nil {
			return err
		}
		defer func() { _ = op.Close() }()
		if err := op.Open(ctx); err != nil {
			return err
		}
		openMemBytes = probeMem.Used()
		return op.Close()
	}); err != nil {
		t.Fatal(err)
	}
	// Budget just above Open()'s allocation so Open succeeds and Next triggers dedup OOM.
	tinyMem := eval.NewMemoryAccount(openMemBytes+8, nil)
	if err := db.pager.View(ctx, func(rtx *pager.ReadTx) error {
		op, err := cpBig.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    db.cat,
			Mem:        tinyMem,
		})
		if err != nil {
			return err
		}
		defer func() { _ = op.Close() }()
		if err = op.Open(ctx); err != nil {
			return fmt.Errorf("expected Open to succeed before dedup OOM, got %w", err)
		}
		for {
			var ch *eval.Chunk
			ch, err = op.Next(ctx)
			if err != nil || ch == nil {
				break
			}
		}
		if !errors.Is(err, eval.ErrMemoryLimitExceeded) {
			return fmt.Errorf("got err = %w, want ErrMemoryLimitExceeded", err)
		}
		if err := op.Close(); err != nil {
			return err
		}
		if tinyMem.Used() != 0 {
			return fmt.Errorf("WorkMem leak after OOM Close: %d", tinyMem.Used())
		}
		if rtx.PinnedCount() != 0 {
			return fmt.Errorf("pin leak after OOM: %d", rtx.PinnedCount())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDynamicJSONIndexAndParityExecution(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, int64(pager.MinCacheFrames)*page.PageSize)

	var tblRoot, idxKindRoot, idxNameKindRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		bt, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = bt.Root
		for _, dst := range []*page.ID{&idxKindRoot, &idxNameKindRoot} {
			idx, err := btree.CreateIndex(ctx, rw, false)
			if err != nil {
				return err
			}
			*dst = idx.Root
		}
		return nil
	}); err != nil {
		t.Fatalf("create btrees: %v", err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "items",
		RootPageID:  tblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: ir.TypeText, Nullable: false},
			{Name: "meta", Type: ir.TypeJSON, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	preCat, err := b.Build()
	if err != nil {
		t.Fatalf("preBuild: %v", err)
	}
	roots := []page.ID{idxKindRoot, idxNameKindRoot}
	for i, ddl := range []string{
		`create index idx_items_kind on items { (json.get "$.kind" meta) }`,
		`create index idx_items_name_kind on items { name, (json.get "$.kind" meta) }`,
	} {
		stmts, err := prql.Compile(ddl, preCat)
		if err != nil {
			t.Fatalf("Compile %q: %v", ddl, err)
		}
		ci := stmts[0].(*ir.CreateIndexStmt)
		keys := make([]catalog.IndexKeyDef, len(ci.Keys))
		for j, k := range ci.Keys {
			colName := k.Column
			if colName == "" && len(k.Segments) > 0 {
				colName = strings.Join(k.Segments, ".")
			}
			keys[j] = catalog.IndexKeyDef{
				ColumnName: colName,
				Segments:   slices.Clone(k.Segments),
				Expr:       k.Expr,
				ExprText:   k.ExprText,
			}
		}
		if err := b.AddIndex(catalog.IndexDef{
			Name:       ci.Name,
			TableName:  "items",
			RootPageID: roots[i],
			Unique:     ci.Unique,
			Keys:       keys,
		}); err != nil {
			t.Fatalf("AddIndex %s: %v", ci.Name, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build catalog: %v", err)
	}

	tbl, _ := cat.Table("items")
	recSchema := tbl.RecordSchema()
	idxKind, _, _ := cat.Index("idx_items_kind")
	idxNameKind, _, _ := cat.Index("idx_items_name_kind")

	longStr := "a" + strings.Repeat("x", 1880)
	bound2000 := "a" + strings.Repeat("x", 2000)
	type seedRow struct {
		id      int64
		name    string
		rawJSON string
		kindVal record.Value
	}
	seeds := []seedRow{
		{1, "n1", `{"kind":1}`, record.IntValue(1)},
		{2, "n2", `{"kind":1.0}`, record.FloatValue(1.0)},
		{3, "n3", `{"kind":0.5}`, record.FloatValue(0.5)},
		{4, "n4", `{"kind":2}`, record.IntValue(2)},
		{5, "n5", `{"kind":-1.5}`, record.FloatValue(-1.5)},
		{6, "n6", `{"kind":9007199254740993}`, record.IntValue((1 << 53) + 1)},
		{7, "n7", fmt.Sprintf(`{"kind":%d}`, int64(math.MaxInt64)), record.IntValue(math.MaxInt64)},
		{8, "n8", `{"kind":true}`, record.BoolValue(true)},
		{9, "n9", `{"kind":"book"}`, record.TextValue("book")},
		{10, "same", fmt.Sprintf(`{"kind":%q}`, longStr), record.TextValue(longStr)},
		{11, "same", `{"kind":123}`, record.IntValue(123)},
		{12, "n12", `{}`, record.NullValue()},
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		btTbl := btree.Table{Root: tbl.RootPageID, MaxValueBytes: record.DefaultMaxValueBytes}
		btKind := btree.Index{Root: idxKind.RootPageID, MaxValueBytes: record.DefaultMaxValueBytes}
		btNameKind := btree.Index{Root: idxNameKind.RootPageID, MaxValueBytes: record.DefaultMaxValueBytes}
		for _, s := range seeds {
			jv, err := record.JSONTextValue([]byte(s.rawJSON))
			if err != nil {
				return err
			}
			vals := []record.Value{record.IntValue(s.id), record.TextValue(s.name), jv}
			rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, recSchema, vals, record.DefaultInlineTargetBytes, nil)
			if err != nil {
				return err
			}
			if err := btTbl.Insert(ctx, rw, s.id, rb); err != nil {
				return err
			}
			kKind, err := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Dynamic: true}},
				[]record.Value{s.kindVal},
			)
			if err != nil {
				return err
			}
			if err := btKind.Insert(ctx, rw, kKind, s.kindVal.IsNull(), s.id, nil); err != nil {
				return err
			}
			kNK, err := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeText}, {Dynamic: true}},
				[]record.Value{record.TextValue(s.name), s.kindVal},
			)
			if err != nil {
				return err
			}
			if err := btNameKind.Insert(ctx, rw, kNK, s.kindVal.IsNull(), s.id, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed items: %v", err)
	}

	db := &testDB{pager: p, cat: cat}
	collectIDs := func(rows [][]record.Value) []int64 {
		ids := make([]int64, len(rows))
		for i, r := range rows {
			ids[i] = r[0].Int64()
		}
		return ids
	}

	// Compare IndexScan queries vs forced TableScan (+ derive k = json.get) parity.
	cases := []struct {
		name      string
		idxQuery  string
		tblQuery  string
		wantIDs   []int64
		wantIndex string
	}{
		{
			name:      "eq_float_1_0_matches_int_1_and_float_1",
			idxQuery:  `from items | filter (json.get "$.kind" meta) == 1.0 | sort id | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k == 1.0 | sort id | select { id }`,
			wantIDs:   []int64{1, 2},
			wantIndex: "idx_items_kind",
		},
		{
			name:      "open_lower_gte_0_5_excludes_text_and_bool",
			idxQuery:  `from items | filter (json.get "$.kind" meta) >= 0.5 | sort id | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k >= 0.5 | sort id | select { id }`,
			wantIDs:   []int64{1, 2, 3, 4, 6, 7, 11},
			wantIndex: "idx_items_kind",
		},
		{
			name:      "open_upper_lte_10_excludes_bool_and_null",
			idxQuery:  `from items | filter (json.get "$.kind" meta) <= 10 | sort id | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k <= 10 | sort id | select { id }`,
			wantIDs:   []int64{1, 2, 3, 4, 5},
			wantIndex: "idx_items_kind",
		},
		{
			name:      "mixed_float_int_range",
			idxQuery:  `from items | filter (json.get "$.kind" meta) >= 0.5 && (json.get "$.kind" meta) <= 2 | sort id | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k >= 0.5 && k <= 2 | sort id | select { id }`,
			wantIDs:   []int64{1, 2, 3, 4},
			wantIndex: "idx_items_kind",
		},
		{
			name:      "neg_int_matches_neg_float",
			idxQuery:  `from items | filter (json.get "$.kind" meta) >= -5 && (json.get "$.kind" meta) < 0 | sort id | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k >= -5 && k < 0 | sort id | select { id }`,
			wantIDs:   []int64{5},
			wantIndex: "idx_items_kind",
		},
		{
			name:      "exact_2pow53_plus_1",
			idxQuery:  `from items | filter (json.get "$.kind" meta) == 9007199254740993 | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k == 9007199254740993 | select { id }`,
			wantIDs:   []int64{6},
			wantIndex: "idx_items_kind",
		},
		{
			name: "exact_max_int64",
			idxQuery: fmt.Sprintf(
				`from items | filter (json.get "$.kind" meta) == %d | select { id }`,
				int64(math.MaxInt64),
			),
			tblQuery: fmt.Sprintf(
				`from items | derive { k = json.get "$.kind" meta } | filter k == %d | select { id }`,
				int64(math.MaxInt64),
			),
			wantIDs:   []int64{7},
			wantIndex: "idx_items_kind",
		},
		{
			name:      "heterogeneous_text_eq_book",
			idxQuery:  `from items | filter (json.get "$.kind" meta) == "book" | sort id | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k == "book" | sort id | select { id }`,
			wantIDs:   []int64{9},
			wantIndex: "idx_items_kind",
		},
		{
			name:      "heterogeneous_text_neq_book_parity",
			idxQuery:  `from items | filter (json.get "$.kind" meta) != "book" | sort id | select { id }`,
			tblQuery:  `from items | derive { k = json.get "$.kind" meta } | filter k != "book" | sort id | select { id }`,
			wantIDs:   []int64{1, 2, 3, 4, 5, 6, 7, 8, 10, 11},
			wantIndex: "",
		},
		{
			name: "composite_name_and_oversized_dynamic_json_trunc_check_lte",
			idxQuery: fmt.Sprintf(
				`from items | filter name == "same" && (json.get "$.kind" meta) <= %q | sort id | select { id }`,
				bound2000,
			),
			tblQuery: fmt.Sprintf(
				`from items | derive { k = json.get "$.kind" meta } | filter name == "same" && k <= %q | sort id | select { id }`,
				bound2000,
			),
			wantIDs:   []int64{10},
			wantIndex: "idx_items_name_kind",
		},
		{
			name: "composite_name_and_oversized_dynamic_json_trunc_check_gte",
			idxQuery: fmt.Sprintf(
				`from items | filter name == "same" && (json.get "$.kind" meta) >= %q | sort id | select { id }`,
				bound2000,
			),
			tblQuery: fmt.Sprintf(
				`from items | derive { k = json.get "$.kind" meta } | filter name == "same" && k >= %q | sort id | select { id }`,
				bound2000,
			),
			wantIDs:   []int64{},
			wantIndex: "idx_items_name_kind",
		},
		{
			name: "index_union_with_oversized_dynamic_json_trunc_check",
			idxQuery: fmt.Sprintf(
				`from items | filter (json.get "$.kind" meta) <= %q || id == 1 | sort id | select { id }`,
				bound2000,
			),
			tblQuery: fmt.Sprintf(
				`from items | derive { k = json.get "$.kind" meta } | filter k <= %q || id == 1 | sort id | select { id }`,
				bound2000,
			),
			wantIDs:   []int64{1, 10},
			wantIndex: "IndexUnion(",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idxRows, _, idxPhys := runQuery(t, db, tc.idxQuery, nil)
			if tc.wantIndex != "" && !strings.Contains(idxPhys.Explain(), tc.wantIndex) {
				t.Fatalf("expected %s in plan:\n%s", tc.wantIndex, idxPhys.Explain())
			}
			gotIdx := collectIDs(idxRows)
			if !slices.Equal(gotIdx, tc.wantIDs) {
				t.Fatalf("idxQuery = %v, want %v\nplan:\n%s", gotIdx, tc.wantIDs, idxPhys.Explain())
			}

			tblRows, _, tblPhys := runQuery(t, db, tc.tblQuery, nil)
			gotTbl := collectIDs(tblRows)
			if !slices.Equal(gotTbl, tc.wantIDs) {
				t.Fatalf("tblQuery parity = %v, want %v\nplan:\n%s", gotTbl, tc.wantIDs, tblPhys.Explain())
			}
		})
	}
}
