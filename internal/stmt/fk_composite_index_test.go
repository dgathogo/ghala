package stmt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func TestFindLeadingColIndex_RankingAndFilters(t *testing.T) {
	metaType := catalog.CompositeDef{
		Name: "Meta",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 1, Name: "sub", Type: ir.TypeText},
		},
	}
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddType(metaType); err != nil {
		t.Fatal(err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "child",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "pid", Type: ir.TypeText, Nullable: true},
			{Name: "tag", Type: ir.TypeText, Nullable: true},
			{Name: "seq", Type: ir.TypeInt, Nullable: true},
			{Name: "meta", Type: ir.TypeComposite, TypeName: "Meta", Nullable: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:       "idx_nonleading",
			TableName:  "child",
			RootPageID: page.ID(10),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "tag"}, {ColumnName: "pid"}},
		},
		{
			Name:       "idx_expr",
			TableName:  "child",
			RootPageID: page.ID(11),
			Keys: []catalog.IndexKeyDef{{
				Expr: &ir.Call{
					Func: "std.text.lower",
					Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Name: "pid", Type: ir.TypeText}}},
					Type: ir.TypeText,
				},
				ExprText: "text.lower pid",
			}},
		},
		{
			Name:       "idx_struct_sub",
			TableName:  "child",
			RootPageID: page.ID(12),
			Keys:       []catalog.IndexKeyDef{{Segments: []string{"meta", "sub"}}},
		},
		{
			Name:       "idx_comp_3_nonuniq",
			TableName:  "child",
			RootPageID: page.ID(13),
			Keys: []catalog.IndexKeyDef{
				{ColumnName: "pid"},
				{ColumnName: "tag"},
				{ColumnName: "seq"},
			},
		},
		{
			Name:       "idx_comp_2_nonuniq",
			TableName:  "child",
			RootPageID: page.ID(14),
			Keys: []catalog.IndexKeyDef{
				{ColumnName: "pid"},
				{ColumnName: "tag"},
			},
		},
		{
			Name:       "idx_comp_3_uniq",
			TableName:  "child",
			RootPageID: page.ID(15),
			Unique:     true,
			Keys: []catalog.IndexKeyDef{
				{ColumnName: "pid"},
				{ColumnName: "tag"},
				{ColumnName: "seq"},
			},
		},
		{
			Name:       "idx_comp_2_uniq",
			TableName:  "child",
			RootPageID: page.ID(16),
			Unique:     true,
			Keys: []catalog.IndexKeyDef{
				{ColumnName: "pid"},
				{ColumnName: "tag"},
			},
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
	tbl, _ := cat.Table("child")
	if got := findLeadingColIndex(tbl, "pid"); got == nil || got.Name != "idx_comp_2_uniq" {
		t.Fatalf("findLeadingColIndex(pid) = %v, want idx_comp_2_uniq", got)
	}
	if got := findLeadingColIndex(tbl, "meta"); got != nil {
		t.Fatalf("findLeadingColIndex(meta) = %v, want nil (multi-segment key)", got)
	}

	buildWith := func(extra ...catalog.IndexDef) *catalog.TableDef {
		tb := catalog.NewBuilder(1, page.ID(1))
		if err := tb.AddType(metaType); err != nil {
			t.Fatal(err)
		}
		tc := *tbl
		tc.Indexes = nil
		if err := tb.AddTable(tc); err != nil {
			t.Fatal(err)
		}
		for _, idx := range tbl.Indexes {
			if err := tb.AddIndex(idx); err != nil {
				t.Fatal(err)
			}
		}
		for _, idx := range extra {
			if err := tb.AddIndex(idx); err != nil {
				t.Fatal(err)
			}
		}
		c2, err := tb.Build()
		if err != nil {
			t.Fatal(err)
		}
		out, _ := c2.Table("child")
		return out
	}

	// 1-col non-unique beats composite unique.
	tbl1NonU := buildWith(catalog.IndexDef{
		Name: "idx_single_nonuniq", TableName: "child", RootPageID: page.ID(17),
		Keys: []catalog.IndexKeyDef{{ColumnName: "pid"}},
	})
	if got := findLeadingColIndex(tbl1NonU, "pid"); got == nil || got.Name != "idx_single_nonuniq" {
		t.Fatalf("single non-unique = %v, want idx_single_nonuniq", got)
	}

	// 1-col unique beats all.
	tbl1U := buildWith(
		catalog.IndexDef{
			Name: "idx_single_nonuniq", TableName: "child", RootPageID: page.ID(17),
			Keys: []catalog.IndexKeyDef{{ColumnName: "pid"}},
		},
		catalog.IndexDef{
			Name: "idx_single_uniq", TableName: "child", RootPageID: page.ID(18), Unique: true,
			Keys: []catalog.IndexKeyDef{{ColumnName: "pid"}},
		},
	)
	if got := findLeadingColIndex(tbl1U, "pid"); got == nil || got.Name != "idx_single_uniq" {
		t.Fatalf("single unique = %v, want idx_single_uniq", got)
	}

	// Rank 3 narrowest composite non-unique beats wider non-unique.
	tb4 := catalog.NewBuilder(1, page.ID(1))
	if err := tb4.AddType(metaType); err != nil {
		t.Fatal(err)
	}
	tc := *tbl
	tc.Indexes = nil
	if err := tb4.AddTable(tc); err != nil {
		t.Fatal(err)
	}
	for _, idx := range tbl.Indexes {
		if !idx.Unique {
			if err := tb4.AddIndex(idx); err != nil {
				t.Fatal(err)
			}
		}
	}
	c4, err := tb4.Build()
	if err != nil {
		t.Fatal(err)
	}
	tbl4, _ := c4.Table("child")
	if got := findLeadingColIndex(tbl4, "pid"); got == nil || got.Name != "idx_comp_2_nonuniq" {
		t.Fatalf("composite non-unique = %v, want idx_comp_2_nonuniq", got)
	}
}

type countingRW struct {
	pager.PageReadWriter
	reads int
}

func (c *countingRW) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	c.reads++
	return c.PageReadWriter.ReadPage(ctx, id)
}

func runStmtDML(
	t *testing.T,
	ctx context.Context,
	rw pager.PageReadWriter,
	wcat *catalog.WriteCatalog,
	src string,
	params ...record.Value,
) {
	t.Helper()
	stmts, err := prql.Compile(src, wcat.Current())
	if err != nil {
		t.Fatalf("Compile(%q): %v", src, err)
	}
	for _, stNode := range stmts {
		op, _, err := ExecuteDML(ctx, &StmtContext{
			RW:     rw,
			WCat:   wcat,
			Params: params,
			Now:    time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC),
		}, stNode)
		if err != nil {
			t.Fatalf("ExecuteDML(%q): %v", src, err)
		}
		if op != nil {
			_ = op.Close()
		}
	}
}

func TestFKCompositeLeadingIndex_CascadeSetNullRestrictAndPrefixSafety(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "fk_comp.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: 4 * 1024 * 1024,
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

	// Create schema and seed bulk parents + children spanning dozens of leaf pages.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		ddl := []string{
			`create table parents { id = text primary_key, label = text not_null }`,
			`create table c_cascade {
				pid = text not_null references parents(id) on delete cascade,
				tag = text not_null,
				pad = text not_null,
				primary_key {pid, tag}
			}`,
			`create table c_setnull {
				id = int primary_key autoincrement,
				pid = text references parents(id) on delete set null,
				tag = text not_null
			}`,
			`create index idx_c_setnull_pid_tag on c_setnull { pid, tag }`,
			`create table c_restrict {
				id = int primary_key autoincrement,
				pid = text references parents(id) on delete restrict,
				seq = int not_null
			}`,
			`create unique index idx_c_restrict_pid_seq on c_restrict { pid, seq }`,
			`create table c_cas_nonuniq {
				id = int primary_key autoincrement,
				pid = text not_null references parents(id) on delete cascade,
				tag = text not_null
			}`,
			`create index idx_c_cas_nonuniq_pid_tag on c_cas_nonuniq { pid, tag }`,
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

		// Seed 400 filler parents + 800 filler c_cascade children so leaf page count >> 25.
		var pRows []string
		var cRows []string
		pad := strings.Repeat("x", 220)
		for i := range 400 {
			pid := fmt.Sprintf("bulk-%04d", i)
			pRows = append(pRows, fmt.Sprintf(`{ id = %q, label = "ok" }`, pid))
			cRows = append(
				cRows,
				fmt.Sprintf(`{ pid = %q, tag = "t1", pad = %q }`, pid, pad),
				fmt.Sprintf(`{ pid = %q, tag = "t2", pad = %q }`, pid, pad),
			)
		}
		for _, pid := range []string{"st", "st1", "sta", "st2"} {
			pRows = append(pRows, fmt.Sprintf(`{ id = %q, label = "pfx" }`, pid))
		}

		cRows = append(cRows,
			fmt.Sprintf(`{ pid = "st", tag = "a", pad = %q }`, pad),
			fmt.Sprintf(`{ pid = "st", tag = "b", pad = %q }`, pad),
			fmt.Sprintf(`{ pid = "st1", tag = "a", pad = %q }`, pad),
			fmt.Sprintf(`{ pid = "sta", tag = "a", pad = %q }`, pad),
		)

		runStmtDML(t, ctx, rw, wcat, `insert parents [`+strings.Join(pRows, ",")+`]`)
		runStmtDML(t, ctx, rw, wcat, `insert parents [{ id = $1, label = "pfx" }]`, record.TextValue("st\x00"))
		runStmtDML(t, ctx, rw, wcat, `insert c_cascade [`+strings.Join(cRows, ",")+`]`)
		runStmtDML(
			t, ctx, rw, wcat,
			`insert c_cascade [{ pid = $1, tag = "a", pad = $2 }]`,
			record.TextValue("st\x00"),
			record.TextValue(pad),
		)
		runStmtDML(t, ctx, rw, wcat, `insert c_setnull [
			{ pid = "st", tag = "u1" },
			{ pid = "st1", tag = "u2" },
			{ pid = null, tag = "u3" }
		]`)
		runStmtDML(t, ctx, rw, wcat, `insert c_restrict [
			{ pid = "st", seq = 1 },
			{ pid = "st1", seq = 2 }
		]`)
		runStmtDML(t, ctx, rw, wcat, `insert c_cas_nonuniq [
			{ pid = "st", tag = "dup" },
			{ pid = "st", tag = "dup" },
			{ pid = "st1", tag = "dup" }
		]`)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify bounded index lookup reads on FK cascade/set-null/restrict delete.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		crw := &countingRW{PageReadWriter: rw}
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		cat := wcat.Current()
		mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		st := &execState{
			ctx:           ctx,
			sctx:          &StmtContext{RW: crw, WCat: wcat, Now: time.Unix(0, 0).UTC()},
			mem:           mem,
			maxValueBytes: record.DefaultMaxValueBytes,
		}
		cCasTbl, _ := cat.Table("c_cascade")
		cResTbl, _ := cat.Table("c_restrict")
		casIdx := findLeadingColIndex(cCasTbl, "pid")
		resIdx := findLeadingColIndex(cResTbl, "pid")
		if casIdx == nil || resIdx == nil {
			t.Fatalf("expected composite leading indexes, got cas=%v res=%v", casIdx, resIdx)
		}
		pidCol, _, _ := cCasTbl.Column("pid")

		// Direct indexContainsKey & prefix non-match & NUL-byte separation.
		crw.reads = 0
		exists, err := indexContainsKey(st, casIdx, pidCol, record.TextValue("st"))
		if err != nil || !exists {
			t.Fatalf("indexContainsKey(st) = (%v, %v)", exists, err)
		}
		if crw.reads > 10 {
			t.Fatalf("composite indexContainsKey read %d pages, want <= 10", crw.reads)
		}
		existsMiss, err := indexContainsKey(st, resIdx, pidCol, record.TextValue("s"))
		if err != nil || existsMiss {
			t.Fatalf("prefix miss s vs st = (%v, %v), want false", existsMiss, err)
		}

		crw.reads = 0
		found, rks, rel, err := lookupIndexMatchingRows(st, casIdx, pidCol, record.TextValue("st"), false)
		if err != nil {
			rel()
			t.Fatal(err)
		}
		if !found || len(rks) != 2 {
			rel()
			t.Fatalf("lookup(st) = (found=%v, len=%d), want (true, 2)", found, len(rks))
		}
		rel()
		if crw.reads > 10 {
			t.Fatalf("composite lookupIndexMatchingRows read %d pages, want <= 10", crw.reads)
		}

		// onlyCheckExists returns true without retaining memory.
		beforeUsed := mem.Used()
		foundOnly, keysOnly, relOnly, err := lookupIndexMatchingRows(
			st, resIdx, pidCol, record.TextValue("st"), true,
		)
		relOnly()
		if err != nil || !foundOnly || len(keysOnly) != 0 || mem.Used() != beforeUsed {
			t.Fatalf("onlyCheckExists unexpected: found=%v keys=%v used=%d/%d err=%v",
				foundOnly, keysOnly, mem.Used(), beforeUsed, err)
		}

		// >1900B ErrIndexKeyTooLarge returns (false, nil).
		tooLong := record.TextValue(strings.Repeat("z", 1905))
		if okBig, berr := indexContainsKey(st, resIdx, pidCol, tooLong); berr != nil || okBig {
			t.Fatalf("oversized contains = (%v, %v), want (false, nil)", okBig, berr)
		}
		if fBig, _, rBig, berr := lookupIndexMatchingRows(st, casIdx, pidCol, tooLong, false); berr != nil || fBig {
			rBig()
			t.Fatalf("oversized lookup = (%v, %v), want (false, nil)", fBig, berr)
		} else {
			rBig()
		}

		// MemoryAccount cap error releases already-reserved memory.
		tightMem := eval.NewMemoryAccount(fkSpoolRowBytes, nil)
		tightSt := &execState{
			ctx:           ctx,
			sctx:          &StmtContext{RW: rw, WCat: wcat},
			mem:           tightMem,
			maxValueBytes: record.DefaultMaxValueBytes,
		}
		_, _, relTight, mErr := lookupIndexMatchingRows(tightSt, casIdx, pidCol, record.TextValue("st"), false)
		relTight()
		if !errors.Is(mErr, exec.ErrMemoryLimitExceeded) || tightMem.Used() != 0 {
			t.Fatalf("tight mem lookup err=%v used=%d, want ErrMemoryLimitExceeded & 0", mErr, tightMem.Used())
		}

		// Delete "st" fails on RESTRICT (c_restrict still references "st").
		stmtsRes, cerr := prql.Compile(`from parents | filter id == "st" | delete`, cat)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if _, _, rerr := ExecuteDML(ctx, &StmtContext{RW: rw, WCat: wcat}, stmtsRes[0]); !errors.Is(
			rerr, ErrForeignKeyViolation,
		) {
			t.Fatalf("expected ErrForeignKeyViolation deleting restricted parent, got %v", rerr)
		}

		// Parent-key UPDATE on restricted parent "st1" fails on validateParentKeyUpdateRestrict.
		stmtsUpd, cerr := prql.Compile(`from parents | filter id == "st1" | update { id = "st1_new" }`, cat)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if _, _, uerr := ExecuteDML(ctx, &StmtContext{RW: rw, WCat: wcat}, stmtsUpd[0]); !errors.Is(
			uerr, ErrForeignKeyViolation,
		) {
			t.Fatalf("expected ErrForeignKeyViolation updating restricted parent key, got %v", uerr)
		}

		// Delete unreferenced parent "st2" succeeds.
		runStmtDML(t, ctx, rw, wcat, `from parents | filter id == "st2" | delete`)

		// Remove restrict blocker row, then delete "st" cascades ONLY "st" in c_cascade & c_cas_nonuniq,
		// and nulls ONLY "st" in c_setnull.
		runStmtDML(t, ctx, rw, wcat, `from c_restrict | filter pid == "st" | delete`)
		crw.reads = 0
		runStmtDML(t, ctx, crw, wcat, `from parents | filter id == "st" | delete`)
		if crw.reads > 45 {
			t.Fatalf("parent delete with composite child FKs read %d pages, want <= 45 (full child scan!)", crw.reads)
		}

		// Bidirectional NUL separation after delete: "st" is gone while "st\x00" remains in composite index.
		if hasSt, err := indexContainsKey(st, casIdx, pidCol, record.TextValue("st")); err != nil || hasSt {
			t.Fatalf("post-delete indexContainsKey(st) = (%v, %v), want false", hasSt, err)
		}
		if hasStNul, err := indexContainsKey(st, casIdx, pidCol, record.TextValue("st\x00")); err != nil || !hasStNul {
			t.Fatalf("post-delete indexContainsKey(st\\x00) = (%v, %v), want true", hasStNul, err)
		}

		// Direct parentRowExists check against a composite-indexed parent (synthetic catalog).
		resIdxTbl, _ := cat.Table("c_restrict")
		resCompositeIdx := findLeadingColIndex(resIdxTbl, "pid")
		synthBuilder := catalog.NewBuilder(1, page.ID(1))
		if err := synthBuilder.AddTable(catalog.TableDef{
			Name:        "p_comp",
			RootPageID:  resIdxTbl.RootPageID,
			ClusteredPK: true,
			PKColumns:   []string{"id"},
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
				{Name: "pid", Type: ir.TypeText, Nullable: true},
				{Name: "seq", Type: ir.TypeInt, Nullable: false},
			},
		}); err != nil {
			t.Fatal(err)
		}
		synthIdx := *resCompositeIdx
		synthIdx.TableName = "p_comp"
		if err := synthBuilder.AddIndex(synthIdx); err != nil {
			t.Fatal(err)
		}
		synthCat, err := synthBuilder.Build()
		if err != nil {
			t.Fatal(err)
		}
		fk := catalog.ForeignKeyDef{
			TableName: "dummy", ColumnName: "pid", ReferencedTable: "p_comp", ReferencedColumn: "pid",
		}
		if okHit, err := parentRowExists(st, synthCat, fk, record.TextValue("st1")); err != nil || !okHit {
			t.Fatalf("composite parentRowExists(st1) = (%v, %v), want true", okHit, err)
		}
		if okMiss, err := parentRowExists(st, synthCat, fk, record.TextValue("st")); err != nil || okMiss {
			t.Fatalf("composite parentRowExists(st) = (%v, %v), want false", okMiss, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify prefix-collision rows in c_cascade and c_setnull remained completely untouched.
	checkCount := func(q string, want int64, params ...record.Value) {
		t.Helper()
		rtx, err := p.BeginRead()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rtx.Close() }()
		cat, err := mgr.CatalogForReadTx(ctx, rtx)
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := prql.CompileQuery(q, cat)
		if err != nil {
			t.Fatal(err)
		}
		phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{Catalog: cat, Folder: stmtFolder{}})
		if err != nil {
			t.Fatal(err)
		}
		pNode, err := exec.Build(phys)
		if err != nil {
			t.Fatal(err)
		}
		op, err := pNode.NewExecution(&exec.ExecContext{
			PageReader: rtx,
			Catalog:    cat,
			Params:     params,
			Mem:        eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = op.Close() }()
		if err := op.Open(ctx); err != nil {
			t.Fatal(err)
		}
		ch, err := op.Next(ctx)
		if err != nil || ch == nil || ch.Len == 0 {
			t.Fatalf("%q: next=(%v, %v)", q, ch, err)
		}
		got := ch.Cols[0].GetValue(0).Int64()
		if got != want {
			t.Fatalf("%q = %d, want %d\nplan:\n%s", q, got, want, phys.Explain())
		}
	}
	checkCount(`from c_cascade | filter pid == "st" | aggregate { n = count }`, 0)
	checkCount(`from c_cascade | filter pid == "st1" | aggregate { n = count }`, 1)
	checkCount(`from c_cascade | filter pid == "sta" | aggregate { n = count }`, 1)
	checkCount(`from c_cascade | filter pid == $1 | aggregate { n = count }`, 1, record.TextValue("st\x00"))
	checkCount(`from c_setnull | filter pid == null | aggregate { n = count }`, 2)
	checkCount(`from c_setnull | filter pid == "st1" | aggregate { n = count }`, 1)
	checkCount(`from c_cas_nonuniq | filter pid == "st" | aggregate { n = count }`, 0)
	checkCount(`from c_cas_nonuniq | filter pid == "st1" | aggregate { n = count }`, 1)
}
