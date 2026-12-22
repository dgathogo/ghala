package stmt

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

func TestExecStatePool_ClearsReferencesAndDropsOversizedScratch(t *testing.T) {
	st := acquireExecState()
	st.ctx = t.Context()
	st.sctx = &StmtContext{}
	st.mem = eval.NewMemoryAccount(1024, nil)
	st.now = time.Now().UTC()
	st.maxValueBytes = 1234
	st.checkCache = map[string]cachedTableChecks{}
	st.fts = &ftsStmtBuffer{}
	st.evalCtx = eval.EvalContext{Params: eval.Params{record.IntValue(7)}, HasNow: true}
	st.rowScratch = make([]byte, 16, maxStmtScratchCap+1)
	st.encScratch = make([]byte, 16, 128)
	st.plainValsScratch = make([]record.Value, maxStmtScratchSliceCap+1)
	st.oldValsScratch = []record.Value{record.TextValue("old")}
	st.assignedScratch = make([]bool, 8)
	st.assignedScratch[0] = true

	releaseExecState(st)

	if st.ctx != nil || st.sctx != nil || st.mem != nil || !st.now.IsZero() ||
		st.maxValueBytes != 0 || st.checkCache != nil || st.fts != nil ||
		st.evalCtx.HasNow || st.evalCtx.Params != nil {
		t.Fatalf("releaseExecState left non-zero references: %+v", st)
	}
	if st.rowScratch != nil {
		t.Fatalf("expected oversized rowScratch to be dropped, got cap=%d", cap(st.rowScratch))
	}
	if cap(st.encScratch) != 128 || len(st.encScratch) != 0 {
		t.Fatalf("expected normal encScratch retained with len 0, got len=%d cap=%d",
			len(st.encScratch), cap(st.encScratch))
	}
	if st.plainValsScratch != nil {
		t.Fatalf("expected oversized plainValsScratch to be dropped, got cap=%d", cap(st.plainValsScratch))
	}
	if len(st.oldValsScratch) != 0 || cap(st.oldValsScratch) == 0 {
		t.Fatalf("expected normal oldValsScratch retained at len 0, got len=%d cap=%d",
			len(st.oldValsScratch), cap(st.oldValsScratch))
	}
	for i, v := range st.oldValsScratch[:cap(st.oldValsScratch)] {
		if !reflect.DeepEqual(v, record.Value{}) {
			t.Fatalf("oldValsScratch backing slot %d not cleared: %#v", i, v)
		}
	}
	if len(st.assignedScratch) != 0 || cap(st.assignedScratch) == 0 {
		t.Fatalf("expected normal assignedScratch retained at len 0, got len=%d cap=%d",
			len(st.assignedScratch), cap(st.assignedScratch))
	}

	// Simulate pooled reuse where callers subslice [:n] without growing len(st.plainValsScratch).
	st.plainValsScratch = make([]record.Value, 0, 4)
	pv := st.plainValsScratch[:2]
	pv[0] = record.TextValue("pinned-plain")
	pv[1] = record.BlobValue([]byte("bytes"))
	ov := st.oldValsScratch[:1]
	ov[0] = record.TextValue("pinned-old")
	releaseExecState(st)
	for i, v := range st.plainValsScratch[:cap(st.plainValsScratch)] {
		if !reflect.DeepEqual(v, record.Value{}) {
			t.Fatalf("plainValsScratch backing slot %d not cleared after subslice reuse: %#v", i, v)
		}
	}
	for i, v := range st.oldValsScratch[:cap(st.oldValsScratch)] {
		if !reflect.DeepEqual(v, record.Value{}) {
			t.Fatalf("oldValsScratch backing slot %d not cleared after subslice reuse: %#v", i, v)
		}
	}
}

func TestUpsertClusteredPKWithTOASTAndExprIndex(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	defer func() { _ = p.Close() }()

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		return runWhiteboxScript(ctx, &StmtContext{RW: rw, WCat: wcat, Now: time.Unix(100, 0).UTC()}, `
create table articles {
  id = int primary_key,
  slug = text unique not_null,
  body = text not_null,
  tag = text not_null,
}
create index idx_articles_lower_tag on articles { (text.lower tag) } include { slug }
`)
	}); err != nil {
		t.Fatalf("schema setup: %v", err)
	}

	cat := mgr.Latest()
	parsed, err := prql.ParseStatements(
		`insert articles [{ id = $1, slug = $2, body = $3, tag = $4 }] ` +
			`on conflict id do update { body = excluded.body, tag = excluded.tag }`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	lowered, err := prql.NewCompiler().Lower(parsed[0], cat)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	cd, err := CompileDML(cat, lowered)
	if err != nil {
		t.Fatalf("CompileDML: %v", err)
	}
	if len(cd.insert.conflictRefExprs) != 2 {
		t.Fatalf("conflictRefExprs len = %d, want 2", len(cd.insert.conflictRefExprs))
	}

	execUpsert := func(id int64, slug, body, tag string) error {
		return p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			_, _, err = ExecuteCompiledDML(ctx, &StmtContext{
				RW:   rw,
				WCat: wcat,
				Params: eval.Params{
					record.IntValue(id),
					record.TextValue(slug),
					record.TextValue(body),
					record.TextValue(tag),
				},
			}, cd)
			return err
		})
	}

	bigBody1 := strings.Repeat("alpha-", 600)
	bigBody2 := strings.Repeat("omega-", 600)
	if err := execUpsert(1, "s1", bigBody1, "Go"); err != nil {
		t.Fatalf("initial insert: %v", err)
	}
	if err := execUpsert(2, "s2", "small", "DB"); err != nil {
		t.Fatalf("second insert: %v", err)
	}
	// PK conflict updates TOASTed body and expression index key.
	if err := execUpsert(1, "s1", bigBody2, "RUST"); err != nil {
		t.Fatalf("upsert update: %v", err)
	}
	// Secondary unique conflict against a different row must still fail with ErrUniqueViolation.
	if err := execUpsert(1, "s2", "clash", "X"); !errors.Is(err, ErrUniqueViolation) {
		t.Fatalf("cross-row unique conflict err = %v, want ErrUniqueViolation", err)
	}
}
