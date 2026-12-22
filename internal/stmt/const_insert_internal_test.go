package stmt

import (
	"errors"
	"testing"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestCompileDML_PreEvalConstInsertLiterals(t *testing.T) {
	ctx := t.Context()
	p, mgr := openWhiteboxPager(t)
	defer func() { _ = p.Close() }()

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		return runWhiteboxScript(ctx, &StmtContext{RW: rw, WCat: wcat, Now: time.Unix(100, 0).UTC()}, `
create enum status { ok = 1, bad = 2 }
create table docs {
  id = int primary_key,
  score = float not_null,
  title = text not_null,
  raw = blob,
  flag = bool default true,
  payload = json not_null,
  day = date not_null,
  st = status not_null,
  ts = timestamp not_null default (date.now),
}
`)
	}); err != nil {
		t.Fatalf("schema setup: %v", err)
	}

	cat := mgr.Latest()
	lowerOne := func(src string) *CompiledDML {
		t.Helper()
		parsed, err := prql.ParseStatements(src)
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		lowered, err := prql.NewCompiler().Lower(parsed[0], cat)
		if err != nil {
			t.Fatalf("lower %q: %v", src, err)
		}
		cd, err := CompileDML(cat, lowered)
		if err != nil {
			t.Fatalf("CompileDML %q: %v", src, err)
		}
		return cd
	}

	// Mixed constant + parameter insert pre-evaluates every constant slot including JSONB.
	cdMix := lowerOne(`insert docs [{
		id = $1,
		score = 20,
		title = "batch",
		raw = x"6162",
		payload = "{\"kind\":\"beta\",\"rank\":2}",
		day = "2026-01-15",
		st = status.ok,
	}]`)
	tblDocs, _ := cat.Table("docs")
	slotFor := func(cd *CompiledDML, colName string) int {
		for j, m := range cd.insert.mappings {
			if tblDocs.Columns[m.colIdx].Name == colName {
				return j
			}
		}
		t.Fatalf("column %q not found in insert mappings", colName)
		return -1
	}

	hasC := cdMix.insert.hasConstRowVals[0]
	valsC := cdMix.insert.constRowVals[0]
	if hasC[slotFor(cdMix, "id")] {
		t.Fatal("expected $1 param slot not to be pre-evaluated")
	}
	for _, name := range []string{"score", "title", "raw", "payload", "day", "st"} {
		idx := slotFor(cdMix, name)
		if !hasC[idx] {
			t.Fatalf("expected constant slot %q (idx %d) to be pre-evaluated", name, idx)
		}
	}
	if v := valsC[slotFor(cdMix, "score")]; v.Type() != record.TypeFloat || v.Float64() != 20 {
		t.Fatalf("score slot = %v, want float 20", v)
	}
	if v := valsC[slotFor(cdMix, "payload")]; v.Type() != record.TypeJSON {
		t.Fatalf("payload slot type = %v, want TypeJSON", v.Type())
	}
	if v := valsC[slotFor(cdMix, "day")]; v.Type() != record.TypeDate {
		t.Fatalf("day slot type = %v, want TypeDate", v.Type())
	}
	if v := valsC[slotFor(cdMix, "st")]; v.Type() != record.TypeEnum {
		t.Fatalf("st slot type = %v, want TypeEnum", v.Type())
	}
	// Constant default `flag = true` is pre-evaluated, volatile `ts = date.now` is not.
	_, flagIdx, _ := tblDocs.Column("flag")
	_, tsIdx, _ := tblDocs.Column("ts")
	if len(cdMix.insert.hasConstDefaults) <= tsIdx || !cdMix.insert.hasConstDefaults[flagIdx] {
		t.Fatalf("expected flag default to be pre-evaluated, got %v", cdMix.insert.hasConstDefaults)
	}
	if cdMix.insert.hasConstDefaults[tsIdx] {
		t.Fatal("expected volatile date.now default not to be pre-evaluated")
	}

	// Execute mixed compiled insert twice with distinct Now timestamps and confirm
	// volatile default tracks Now on each execution.
	t1 := time.Unix(1_700_000_000, 0).UTC()
	t2 := time.Unix(1_700_000_500, 0).UTC()
	execInsert := func(cd *CompiledDML, id int64, now time.Time) (int64, error) {
		var retTS int64
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, err := mgr.BeginWrite(ctx, rw)
			if err != nil {
				return err
			}
			params := eval.Params{record.IntValue(id)}
			op, _, err := ExecuteCompiledDML(ctx, &StmtContext{
				RW: rw, WCat: wcat, Params: params, Now: now,
			}, cd)
			if err != nil {
				return err
			}
			if op != nil {
				defer func() { _ = op.Close() }()
				if oerr := op.Open(ctx); oerr != nil {
					t.Fatalf("op.Open: %v", oerr)
				}
				ch, nerr := op.Next(ctx)
				if nerr != nil || ch == nil || ch.LogicalLen() != 1 {
					t.Fatalf("returning next ch=%v err=%v", ch, nerr)
				}
				row := make([]record.Value, 1)
				if gerr := ch.GetRow(0, row); gerr != nil {
					t.Fatalf("GetRow: %v", gerr)
				}
				retTS, _ = row[0].Timestamp()
			}
			return nil
		})
		return retTS, err
	}

	cdRet := lowerOne(`insert docs [{
		id = $1,
		score = 1.5,
		title = "ts",
		payload = "{\"a\":1}",
		day = "2026-01-16",
		st = status.ok,
	}] | returning { ts }`)
	gotT1, err := execInsert(cdRet, 1, t1)
	if err != nil {
		t.Fatalf("execInsert t1: %v", err)
	}
	gotT2, err := execInsert(cdRet, 2, t2)
	if err != nil {
		t.Fatalf("execInsert t2: %v", err)
	}
	if gotT1 != t1.Unix() || gotT2 != t2.Unix() {
		t.Fatalf("volatile default frozen: gotT1=%d (want %d), gotT2=%d (want %d)",
			gotT1, t1.Unix(), gotT2, t2.Unix())
	}

	// Invalid constant JSON bypassing sema must compile cleanly and fail at Exec time.
	cdBadJSON := lowerOne(`insert docs [{
		id = 99,
		score = 1.0,
		title = "bad",
		payload = "{}",
		day = "2026-01-16",
		st = status.ok,
	}]`)
	badIns := cdBadJSON.Stmt().(*ir.InsertStmt)
	payloadSlot := slotFor(cdBadJSON, "payload")
	badIns.Rows[0][payloadSlot] = &ir.Literal{Value: "{not json", Type: ir.TypeText}
	cdBadJSON, err = CompileDML(cat, badIns)
	if err != nil {
		t.Fatalf("CompileDML with invalid JSON should fall back to runtime, got: %v", err)
	}
	if cdBadJSON.insert.hasConstRowVals[0] != nil &&
		cdBadJSON.insert.hasConstRowVals[0][payloadSlot] {
		t.Fatal("expected invalid JSON literal not to be pre-evaluated")
	}
	if _, err := execInsert(cdBadJSON, 0, t1); err == nil {
		t.Fatal("expected invalid JSON literal to fail at Exec time")
	}

	// Literal null into NOT NULL column must compile cleanly and fail at Exec time.
	cdNull := lowerOne(`insert docs [{
		id = 100,
		score = 1.0,
		title = null,
		payload = "{}",
		day = "2026-01-16",
		st = status.ok,
	}]`)
	if _, err := execInsert(cdNull, 0, t1); !errors.Is(err, ErrNotNullViolation) {
		t.Fatalf("null into NOT NULL err = %v, want ErrNotNullViolation", err)
	}
}
