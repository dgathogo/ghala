package stmt

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func TestComputeAffectedIndexes_KeysIncludeAndExpr(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		ID:      1,
		Name:    "Role",
		Members: []prql.EnumMember{{Name: "admin", Value: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddType(catalog.CompositeDef{
		Name: "Addr",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 1, Name: "city", Type: prql.TypeText},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "t",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "score", Type: prql.TypeInt, Nullable: false},
			{Name: "dept", Type: prql.TypeText, Nullable: false},
			{Name: "tag", Type: prql.TypeText, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: false},
			{Name: "notes", Type: prql.TypeText, Nullable: false},
			{Name: "addr", Type: prql.TypeComposite, TypeName: "Addr", Nullable: true},
			{Name: "ratio", Type: prql.TypeFloat, Nullable: false},
			{Name: "role", Type: prql.TypeEnum, TypeName: "Role", EnumID: 1, Nullable: false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:       "idx_score",
			TableName:  "t",
			RootPageID: page.ID(3),
			Unique:     true,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
		},
		{
			Name:       "idx_cov",
			TableName:  "t",
			RootPageID: page.ID(4),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "dept"}},
			Include:    []string{"tag"},
		},
		{
			Name:       "idx_lower",
			TableName:  "t",
			RootPageID: page.ID(5),
			Keys: []catalog.IndexKeyDef{{
				Expr: &prql.Call{
					Func: "std.text.lower",
					Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 4, Name: "name", Type: prql.TypeText}}},
					Type: prql.TypeText,
				},
				ExprText: "text.lower name",
			}},
		},
		{
			Name:       "idx_addr_city",
			TableName:  "t",
			RootPageID: page.ID(6),
			Keys:       []catalog.IndexKeyDef{{Segments: []string{"addr", "city"}}},
		},
		{
			Name:       "idx_ratio",
			TableName:  "t",
			RootPageID: page.ID(7),
			Unique:     true,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "ratio"}},
		},
		{
			Name:       "idx_role",
			TableName:  "t",
			RootPageID: page.ID(8),
			Unique:     true,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "role"}},
		},
		{
			Name:       "idx_comp_u",
			TableName:  "t",
			RootPageID: page.ID(9),
			Unique:     true,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "dept"}, {ColumnName: "tag"}},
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
	tbl, _ := cat.Table("t")

	// Non-indexed `notes` (col 5): all false.
	gotNotes := computeAffectedIndexes(tbl, []insertTargetMapping{{colIdx: 5}})
	for i, hit := range gotNotes {
		if hit {
			t.Fatalf("notes update marked idx %d (%s) affected", i, tbl.Indexes[i].Name)
		}
	}
	// `tag` (col 3): affects idx_cov (Include) and idx_comp_u (Keys[1]), not score/lower/addr.
	gotTag := computeAffectedIndexes(tbl, []insertTargetMapping{{colIdx: 3}})
	if gotTag[0] || !gotTag[1] || gotTag[2] || gotTag[3] || !gotTag[6] {
		t.Fatalf("tag update affected = %v, want [F T F F F F T]", gotTag)
	}
	// `name` (col 4): affects only idx_lower (expr).
	gotName := computeAffectedIndexes(tbl, []insertTargetMapping{{colIdx: 4}})
	if gotName[0] || gotName[1] || !gotName[2] || gotName[3] {
		t.Fatalf("name update affected = %v, want [F F T ...]", gotName)
	}
	// `addr.city` (col 6, fieldPath ["city"]): affects only idx_addr_city.
	gotAddr := computeAffectedIndexes(tbl, []insertTargetMapping{{colIdx: 6, fieldPath: []string{"city"}}})
	if !gotAddr[3] || gotAddr[0] || gotAddr[1] || gotAddr[2] {
		t.Fatalf("addr.city update affected = %v", gotAddr)
	}

	// Verify matchPointLookup acceptance & rejection rules.
	pCols := tablePRQLColumns(cat, tbl)
	mkFilter := func(pred prql.Expr) *prql.Pipeline {
		return &prql.Pipeline{
			Source:     "t",
			Columns:    pCols,
			Transforms: []prql.Transform{&prql.Filter{Predicate: pred}},
		}
	}
	if pl := matchPointLookup(tbl, mkFilter(&prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.Param{Index: 1, Type: prql.TypeInt},
	})); pl == nil || !pl.clusteredPK {
		t.Fatalf("expected clusteredPK point lookup, got %+v", pl)
	}
	if pl := matchPointLookup(tbl, mkFilter(&prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.Literal{Type: prql.TypeInt, Value: int64(10)},
		Right: &prql.ColumnRef{Index: 1, Name: "score", Type: prql.TypeInt},
	})); pl == nil || pl.clusteredPK || pl.uniqueIdxPos != 0 {
		t.Fatalf("expected uniqueIdxPos=0 point lookup, got %+v", pl)
	}
	// Reject: float, enum, non-unique (dept), col == col, compound &&, multi-transform (Take).
	for name, pipe := range map[string]*prql.Pipeline{
		"float": mkFilter(&prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 7, Name: "ratio", Type: prql.TypeFloat},
			Right: &prql.Param{Index: 1},
		}),
		"enum": mkFilter(&prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 8, Name: "role", Type: prql.TypeEnum, EnumID: 1},
			Right: &prql.Param{Index: 1},
		}),
		"non_unique": mkFilter(&prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 2, Name: "dept", Type: prql.TypeText},
			Right: &prql.Literal{Type: prql.TypeText, Value: "x"},
		}),
		"col_eq_col": mkFilter(&prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 0, Name: "id"},
			Right: &prql.ColumnRef{Index: 1, Name: "score"},
		}),
		"compound": mkFilter(&prql.Binary{
			Op: token.TokenAnd,
			Left: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 0, Name: "id"},
				Right: &prql.Param{Index: 1},
			},
			Right: &prql.Binary{
				Op:    token.TokenGt,
				Left:  &prql.ColumnRef{Index: 1, Name: "score"},
				Right: &prql.Literal{Type: prql.TypeInt, Value: int64(0)},
			},
		}),
		"multi_transform": {
			Source:  "t",
			Columns: pCols,
			Transforms: []prql.Transform{
				&prql.Filter{Predicate: &prql.Binary{
					Op: token.TokenEq, Left: &prql.ColumnRef{Index: 0, Name: "id"}, Right: &prql.Param{Index: 1},
				}},
				&prql.Take{End: &prql.Literal{Type: prql.TypeInt, Value: int64(1)}},
			},
		},
	} {
		if pl := matchPointLookup(tbl, pipe); pl != nil {
			t.Fatalf("matchPointLookup(%s) = %+v, want nil", name, pl)
		}
	}

	// Defense-in-depth: an unresolved/out-of-range ColumnRef or unknown Expr in an expression index
	// must fail closed (mark affected = true) instead of falsely skipping index maintenance.
	var emptyNeeded [2]bool
	needAll := false
	collectReferencedCols(&prql.ColumnRef{Index: 99, Name: "ghost"}, emptyNeeded[:], &needAll)
	if !needAll {
		t.Fatalf("out-of-range ColumnRef in collectReferencedCols did not set needAll = true")
	}
}

func setupFastpathTestDB(t *testing.T, numRows int) (*pager.Pager, *catalog.Manager) {
	t.Helper()
	ctx := t.Context()
	p, err := pager.Open(ctx, "dml_fastpath.db", pager.Options{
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

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		ddl := []string{
			`create table items {
				id = int primary_key,
				dept = text not_null,
				tag = text not_null,
				score = int not_null check (score >= 0),
				name = text not_null,
				code = text unique,
				notes = text not_null default ""
			}`,
			`create index idx_items_score on items { score }`,
			`create index idx_items_cov on items { dept } include { tag }`,
			`create index idx_items_lower on items { (text.lower name) }`,
			`create table item_refs {
				rid = int primary_key autoincrement,
				item_id = int not_null references items(id) on delete cascade
			}`,
			`create table item_setnull {
				sid = int primary_key autoincrement,
				item_id = int references items(id) on delete set null,
				tag = text not_null
			}`,
			`create index idx_item_setnull_fk on item_setnull { item_id }`,
			`create index idx_item_setnull_tag on item_setnull { tag }`,
			`create table items_u {
				uid = text primary_key,
				uk_uuid = uuid unique,
				val = int not_null,
				notes = text not_null default ""
			}`,
		}
		for _, q := range ddl {
			stmts, cerr := prql.Compile(q, wcat.Current())
			if cerr != nil {
				return cerr
			}
			for _, stNode := range stmts {
				if derr := ExecuteDDL(ctx, &StmtContext{RW: rw, WCat: wcat}, stNode); derr != nil {
					return derr
				}
			}
		}

		pad := strings.Repeat("n", 120)
		var rows []string
		var uRows []string
		for i := 1; i <= numRows; i++ {
			var codeLit string
			if i%50 == 0 {
				codeLit = "null"
			} else {
				codeLit = fmt.Sprintf("%q", fmt.Sprintf("CODE-%04d", i))
			}
			rows = append(rows, fmt.Sprintf(
				`{ id = %d, dept = %q, tag = %q, score = %d, name = %q, code = %s, notes = %q }`,
				i,
				fmt.Sprintf("D%02d", i%10),
				fmt.Sprintf("T%02d", i%5),
				i*10,
				fmt.Sprintf("Item_%04d", i),
				codeLit,
				pad,
			))
			uStr := fmt.Sprintf("00000000-0000-4000-8000-%012x", uint64(i))
			uRows = append(uRows, fmt.Sprintf(
				`{ uid = %q, uk_uuid = %q, val = %d, notes = %q }`,
				fmt.Sprintf("u-%04d", i), uStr, i, pad,
			))
		}
		runStmtDML(t, ctx, rw, wcat, `insert items [`+strings.Join(rows, ",")+`]`)
		runStmtDML(t, ctx, rw, wcat, `insert items_u [`+strings.Join(uRows, ",")+`]`)
		runStmtDML(t, ctx, rw, wcat, `insert item_refs [{ item_id = 10 }, { item_id = 11 }]`)
		runStmtDML(
			t, ctx, rw, wcat,
			`insert item_setnull [{ item_id = 10, tag = "k10" }, { item_id = 11, tag = "k11" }]`,
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return p, mgr
}

func TestUpdateAffectedIndexSkip_EndToEndAndPageReads(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupFastpathTestDB(t, 350)

	// Measure page reads & writes when updating ONLY non-indexed column `notes`.
	// Must touch ONLY table B+Tree (skipping score, cov, lower, code, and item_refs),
	// whereas today extractIndexKeyAndInclude reads/builds all 4 secondary indexes.
	var nonIndexedReads int
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		cat := wcat.Current()
		stmts, err := prql.Compile(`from items | filter id == $1 | update { notes = $2 }`, cat)
		if err != nil {
			t.Fatal(err)
		}
		cdml, err := CompileDML(cat, stmts[0])
		if err != nil {
			t.Fatal(err)
		}
		crw := &countingRW{PageReadWriter: rw}
		op, res, err := ExecuteCompiledDML(ctx, &StmtContext{
			RW:     crw,
			WCat:   wcat,
			Params: exec.Params{record.IntValue(42), record.TextValue("updated-notes")},
			Now:    time.Unix(0, 0).UTC(),
		}, cdml)
		if err != nil {
			t.Fatal(err)
		}
		if op != nil {
			_ = op.Close()
		}
		if res.RowsAffected != 1 {
			t.Fatalf("RowsAffected = %d, want 1", res.RowsAffected)
		}
		nonIndexedReads = crw.reads
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Table B+Tree point update alone uses <= 8 page reads (Get + Put root/leaf).
	// Scanning/extracting/checking secondary indexes adds extra index tree reads.
	if nonIndexedReads > 10 {
		t.Fatalf("non-indexed point UPDATE read %d pages, want <= 10 (indexes + spool should be skipped)",
			nonIndexedReads)
	}

	// Verify updating INCLUDE-only column `tag` updates covering index `idx_items_cov`,
	// updating `name` updates expression index `idx_items_lower`, and updating clustered PK `id`
	// updates ALL secondary indexes cleanly.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		runStmtDML(t, ctx, rw, wcat, `from items | filter id == 42 | update { tag = "NEW_TAG" }`)
		runStmtDML(t, ctx, rw, wcat, `from items | filter id == 42 | update { name = "RENAMED_42" }`)
		runStmtDML(t, ctx, rw, wcat, `from items | filter id == 42 | update { id = 942 }`)
		runStmtDML(
			t, ctx, rw, wcat,
			`insert items [{ id = 42, dept = "D02", tag = "T02", score = 420, `+
				`name = "orig", code = "CODE-0042-NEW", notes = "x" }] `+
				`on conflict id do update { notes = "upserted-notes" }`,
		)
		runStmtDML(
			t, ctx, rw, wcat,
			`insert items [{ id = 942, dept = "D02", tag = "T02", score = 420, `+
				`name = "orig", code = "CODE-0042-OTHER", notes = "x" }] `+
				`on conflict id do update { notes = "upserted-existing-942" }`,
		)
		// Also test compiled INSERT ... ON CONFLICT DO UPDATE (ci.conflictAffectedIndexes).
		insStmts, cerr := prql.Compile(
			`insert items [{ id = $1, dept = "D02", tag = "T02", score = 420, `+
				`name = "orig", code = $2, notes = "x" }] `+
				`on conflict id do update { notes = $3 }`,
			wcat.Current(),
		)
		if cerr != nil {
			t.Fatal(cerr)
		}
		cdIns, cerr := CompileDML(wcat.Current(), insStmts[0])
		if cerr != nil {
			t.Fatal(cerr)
		}
		if _, _, cerr := ExecuteCompiledDML(ctx, &StmtContext{
			RW:   rw,
			WCat: wcat,
			Params: exec.Params{
				record.IntValue(942),
				record.TextValue("CODE-0042-OTHER2"),
				record.TextValue("compiled-upserted-942"),
			},
			Now: time.Unix(0, 0).UTC(),
		}, cdIns); cerr != nil {
			t.Fatal(cerr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()
	cat, err := mgr.CatalogForReadTx(ctx, rtx)
	if err != nil {
		t.Fatal(err)
	}

	mustQuery := func(q string) [][]record.Value {
		t.Helper()
		pipe, err := prql.CompileQuery(q, cat)
		if err != nil {
			t.Fatal(err)
		}
		phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{Catalog: cat, Folder: stmtFolder{}})
		if err != nil {
			t.Fatal(err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatal(err)
		}
		op, err := cp.NewExecution(&exec.ExecContext{
			PageReader: rtx, Catalog: cat, Mem: exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = op.Close() }()
		if err := op.Open(ctx); err != nil {
			t.Fatal(err)
		}
		var all [][]record.Value
		for {
			ch, err := op.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ch == nil {
				break
			}
			for i := range ch.LogicalLen() {
				row := make([]record.Value, len(ch.Cols))
				if err := ch.GetRow(i, row); err != nil {
					t.Fatal(err)
				}
				all = append(all, row)
			}
		}
		return all
	}

	covRows := mustQuery(`from items | filter dept == "D02" && tag == "NEW_TAG" | select { id, tag }`)
	if len(covRows) != 1 || covRows[0][0].Int64() != 942 || covRows[0][1].Text() != "NEW_TAG" {
		t.Fatalf("covering index tag after Include+PK update = %v, want [[942 NEW_TAG]]", covRows)
	}
	lowRows := mustQuery(`from items | filter (text.lower name) == "renamed_42" | select { id }`)
	if len(lowRows) != 1 || lowRows[0][0].Int64() != 942 {
		t.Fatalf("expression index after name+PK update = %v, want [[942]]", lowRows)
	}
	upsRows := mustQuery(`from items | filter id == 942 | select { notes }`)
	if len(upsRows) != 1 || upsRows[0][0].Text() != "compiled-upserted-942" {
		t.Fatalf("upsert non-indexed notes = %v", upsRows)
	}
}

func TestDirectPointDML_ClusteredAndUniqueFastPath(t *testing.T) {
	ctx := t.Context()
	p, mgr := setupFastpathTestDB(t, 120)

	// Compiled point UPDATE allocation budget on non-indexed column:
	// Without fast path & index skip, spool + Chunk + Vector + seenRK + 4 index extracts allocate >> 150 objects.
	var compiledUpd *CompiledDML
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		stmts, err := prql.Compile(`from items | filter id == $1 | update { notes = $2 }`, wcat.Current())
		if err != nil {
			t.Fatal(err)
		}
		compiledUpd, err = CompileDML(wcat.Current(), stmts[0])
		if err != nil {
			t.Fatal(err)
		}
		allocs := testing.AllocsPerRun(20, func() {
			sp := fmt.Sprintf("sp_%p", wcat)
			_ = rw.Savepoint(ctx, sp)
			op, res, err := ExecuteCompiledDML(ctx, &StmtContext{
				RW:     rw,
				WCat:   wcat,
				Params: exec.Params{record.IntValue(5), record.TextValue("new-notes")},
				Now:    time.Unix(0, 0).UTC(),
			}, compiledUpd)
			if err != nil || res.RowsAffected != 1 {
				t.Fatalf("ExecuteCompiledDML failed: res=%+v err=%v", res, err)
			}
			if op != nil {
				_ = op.Close()
			}
			_ = rw.RollbackTo(ctx, sp)
			_ = rw.ReleaseSavepoint(sp)
		})
		if allocs > 95 {
			t.Fatalf("compiled point non-indexed UPDATE allocs/run = %.1f, want <= 95", allocs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Semantic edge-case matrix for clustered PK (`items`), unique text PK (`items_u`), and nullable unique.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		cat := wcat.Current()
		execOne := func(q string, params ...record.Value) (ExecResult, [][]record.Value, error) {
			stmts, cerr := prql.Compile(q, cat)
			if cerr != nil {
				return ExecResult{}, nil, cerr
			}
			op, res, derr := ExecuteDML(ctx, &StmtContext{
				RW:     rw,
				WCat:   wcat,
				Params: params,
				Now:    time.Unix(0, 0).UTC(),
			}, stmts[0])
			if derr != nil {
				return ExecResult{}, nil, derr
			}
			if op == nil {
				return res, nil, nil
			}
			if err := op.Open(ctx); err != nil {
				_ = op.Close()
				return ExecResult{}, nil, err
			}
			var rows [][]record.Value
			for {
				ch, oerr := op.Next(ctx)
				if oerr != nil {
					_ = op.Close()
					return ExecResult{}, nil, oerr
				}
				if ch == nil {
					break
				}
				for r := range ch.LogicalLen() {
					row := make([]record.Value, len(ch.Cols))
					if gerr := ch.GetRow(r, row); gerr != nil {
						_ = op.Close()
						return ExecResult{}, nil, gerr
					}
					rows = append(rows, row)
				}
			}
			_ = op.Close()
			return res, rows, nil
		}

		// Repeated rebinds across mixed values/types on the same compiled point UPDATE.
		for _, tc := range []struct {
			name    string
			param   record.Value
			wantRow int64
			wantErr error
		}{
			{"compiled_null", record.NullValue(), 0, nil},
			{"compiled_frac", record.FloatValue(5.5), 0, nil},
			{"compiled_hit", record.IntValue(5), 1, nil},
			{"compiled_bad_type", record.TextValue("bad"), 0, record.ErrTypeMismatch},
		} {
			op, res, uerr := ExecuteCompiledDML(ctx, &StmtContext{
				RW:     rw,
				WCat:   wcat,
				Params: exec.Params{tc.param, record.TextValue("rebound")},
				Now:    time.Unix(0, 0).UTC(),
			}, compiledUpd)
			if !errors.Is(uerr, tc.wantErr) {
				t.Fatalf("%s err=%v, want %v", tc.name, uerr, tc.wantErr)
			}
			if op != nil {
				_ = op.Close()
			}
			if tc.wantErr == nil && res.RowsAffected != tc.wantRow {
				t.Fatalf("%s rows=%d, want %d", tc.name, res.RowsAffected, tc.wantRow)
			}
		}

		// 1. Null, float narrowing, exact float 5.0, missing row, wrong type, reversed/lit/invalid UTF-8/TOAST.
		for _, tc := range []struct {
			name    string
			param   record.Value
			wantRow int64
			wantErr error
		}{
			{"null_param", record.NullValue(), 0, nil},
			{"frac_float", record.FloatValue(5.5), 0, nil},
			{"nan_float", record.FloatValue(math.NaN()), 0, nil},
			{"pos_inf", record.FloatValue(math.Inf(1)), 0, nil},
			{"neg_inf", record.FloatValue(math.Inf(-1)), 0, nil},
			{"oob_float", record.FloatValue(0x1p63), 0, nil},
			{"exact_float", record.FloatValue(5.0), 1, nil},
			{"missing_id", record.IntValue(999999), 0, nil},
			{"wrong_type", record.TextValue("bad"), 0, record.ErrTypeMismatch},
		} {
			res, _, uerr := execOne(`from items | filter id == $1 | update { notes = "edge" }`, tc.param)
			if !errors.Is(uerr, tc.wantErr) {
				t.Fatalf("%s err=%v, want %v", tc.name, uerr, tc.wantErr)
			}
			if tc.wantErr == nil && res.RowsAffected != tc.wantRow {
				t.Fatalf("%s rows=%d, want %d", tc.name, res.RowsAffected, tc.wantRow)
			}
		}
		if resRev, _, err := execOne(`from items | filter $1 == id | update { notes = "rev" }`,
			record.IntValue(5)); err != nil || resRev.RowsAffected != 1 {
			t.Fatalf("reversed $1 == id: (%+v, %v)", resRev, err)
		}
		if resNullLit, _, err := execOne(`from items | filter id == null | delete`); err != nil ||
			resNullLit.RowsAffected != 0 {
			t.Fatalf("id == null delete = (%+v, %v), want 0", resNullLit, err)
		}
		toastVal, err := record.ToastValue(record.TypeText, record.ToastPointer{
			FirstPageID:  page.ID(99),
			TotalByteLen: 2048,
			ChunkCount:   1,
			PlainCRC32C:  1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := execOne(`from items_u | filter uid == $1 | delete`, toastVal); !errors.Is(
			err, record.ErrInvalidArgument,
		) {
			t.Fatalf("toast param err = %v, want ErrInvalidArgument", err)
		}
		if _, _, err := execOne(`from items_u | filter uid == $1 | delete`,
			record.TextValue("bad\xffutf8")); !errors.Is(err, record.ErrInvalidUTF8) {
			t.Fatalf("invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
		}
		// Non-int/non-text TypeUUID unique index point lookup.
		var u11 [16]byte
		u11[0], u11[15] = 0, 11
		u11[6], u11[8] = 0x40, 0x80
		if resUUID, _, err := execOne(`from items_u | filter uk_uuid == $1 | update { val = 111 }`,
			record.UUIDValue(u11)); err != nil || resUUID.RowsAffected != 1 {
			t.Fatalf("UUID point update = (%+v, %v), want 1", resUUID, err)
		}

		// 2. RETURNING on point UPDATE & DELETE, CHECK rollback.
		resRet, rowsRet, err := execOne(
			`from items | filter id == $1 | update { score = 777 } | returning { id, score }`,
			record.IntValue(6),
		)
		if err != nil || resRet.RowsAffected != 1 || len(rowsRet) != 1 || rowsRet[0][1].Int64() != 777 {
			t.Fatalf("point update returning = (%+v, %v, %v)", resRet, rowsRet, err)
		}
		if _, _, cerr := execOne(
			`from items | filter id == $1 | update { score = -5 }`,
			record.IntValue(6),
		); !errors.Is(cerr, ErrCheckViolation) {
			t.Fatalf("expected ErrCheckViolation, got %v", cerr)
		}

		// 3. Single-column UNIQUE text PK (`items_u`) and nullable unique secondary (`items.code`):
		// NULL param must NOT match nullable unique NULL rows; >1900B text returns 0 rows cleanly.
		resUNull, _, err := execOne(`from items | filter code == $1 | delete`, record.NullValue())
		if err != nil || resUNull.RowsAffected != 0 {
			t.Fatalf("nullable unique NULL delete = (%+v, %v), want 0", resUNull, err)
		}
		resLong, _, err := execOne(`from items_u | filter uid == $1 | delete`,
			record.TextValue(strings.Repeat("x", 1905)))
		if err != nil || resLong.RowsAffected != 0 {
			t.Fatalf(">1900B unique delete = (%+v, %v), want 0", resLong, err)
		}
		if _, _, terr := execOne(`from items_u | filter uid == $1 | delete`, record.IntValue(1)); !errors.Is(
			terr, record.ErrTypeMismatch,
		) {
			t.Fatalf("unique wrong-type err = %v, want ErrTypeMismatch", terr)
		}
		resUHit, rowsU, err := execOne(
			`from items_u | filter uid == $1 | update { val = 99 } | returning { uid, val }`,
			record.TextValue("u-0010"),
		)
		if err != nil || resUHit.RowsAffected != 1 || len(rowsU) != 1 || rowsU[0][1].Int64() != 99 {
			t.Fatalf("unique point update returning = (%+v, %v, %v)", resUHit, rowsU, err)
		}
		resUDel, rowsDel, err := execOne(
			`from items_u | filter uid == $1 | delete | returning { uid }`,
			record.TextValue("u-0010"),
		)
		if err != nil || resUDel.RowsAffected != 1 || len(rowsDel) != 1 || rowsDel[0][0].Text() != "u-0010" {
			t.Fatalf("unique point delete returning = (%+v, %v, %v)", resUDel, rowsDel, err)
		}

		// 4. Compiled DELETE point lookup (clustered PK & unique index) + FK CASCADE + ON DELETE SET NULL.
		delPKStmts, cerr := prql.Compile(`from items | filter id == $1 | delete`, cat)
		if cerr != nil {
			t.Fatal(cerr)
		}
		cdDelPK, cerr := CompileDML(cat, delPKStmts[0])
		if cerr != nil {
			t.Fatal(cerr)
		}
		opCas, resCas, err := ExecuteCompiledDML(ctx, &StmtContext{
			RW: rw, WCat: wcat, Params: exec.Params{record.IntValue(10)}, Now: time.Unix(0, 0).UTC(),
		}, cdDelPK)
		if err != nil || resCas.RowsAffected != 1 {
			t.Fatalf("compiled cascade point delete = (%+v, %v)", resCas, err)
		}
		if opCas != nil {
			_ = opCas.Close()
		}

		delUStmts, cerr := prql.Compile(`from items_u | filter uid == $1 | delete`, cat)
		if cerr != nil {
			t.Fatal(cerr)
		}
		cdDelU, cerr := CompileDML(cat, delUStmts[0])
		if cerr != nil {
			t.Fatal(cerr)
		}
		opU, resCU, err := ExecuteCompiledDML(ctx, &StmtContext{
			RW: rw, WCat: wcat, Params: exec.Params{record.TextValue("u-0011")}, Now: time.Unix(0, 0).UTC(),
		}, cdDelU)
		if err != nil || resCU.RowsAffected != 1 {
			t.Fatalf("compiled unique point delete = (%+v, %v)", resCU, err)
		}
		if opU != nil {
			_ = opU.Close()
		}
		// Check set-null worked properly: count null item_id via index while tag index remains intact.
		checkStmts, cerr := prql.CompileQuery(
			`from item_setnull | filter item_id == null && tag == "k10" | select { sid }`,
			wcat.Current(),
		)
		if cerr != nil {
			t.Fatal(cerr)
		}
		pSN, cerr := plan.OptimizeQuery(checkStmts, plan.OptimizeOptions{Catalog: wcat.Current(), Folder: stmtFolder{}})
		if cerr != nil {
			t.Fatal(cerr)
		}
		cpSN, cerr := exec.Build(pSN)
		if cerr != nil {
			t.Fatal(cerr)
		}
		opSN, cerr := cpSN.NewExecution(&exec.ExecContext{
			PageReader: rw, Catalog: wcat.Current(), Mem: exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil),
		})
		if cerr != nil {
			t.Fatal(cerr)
		}
		if oerr := opSN.Open(ctx); oerr != nil {
			_ = opSN.Close()
			t.Fatal(oerr)
		}
		chSN, oerr := opSN.Next(ctx)
		_ = opSN.Close()
		if oerr != nil || chSN == nil || chSN.Len != 1 {
			t.Fatalf("ON DELETE SET NULL check via index got (%v, %v), want 1 row", chSN, oerr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
