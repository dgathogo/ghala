package exec_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestTrigramScan_RebindFallbackWorkMemAndExplain(t *testing.T) {
	tdb := buildExecFTSDB(t)
	ctx := t.Context()

	pipe, err := prql.CompileQuery(`from docs | filter body ~ $1 | select { id }`, tdb.cat)
	if err != nil {
		t.Fatalf("CompileQuery trigram param: %v", err)
	}
	phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{
		Catalog: tdb.cat,
		Folder:  execPlanFolder{},
	})
	if err != nil {
		t.Fatalf("OptimizeQuery trigram param: %v", err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("Build trigram param: %v", err)
	}

	rtx, err := tdb.pager.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	op, err := cp.NewExecution(&exec.ExecContext{
		PageReader: rtx,
		Catalog:    tdb.cat,
		Mem:        mem,
		Params:     []record.Value{record.TextValue("channels")},
	})
	if err != nil {
		t.Fatalf("NewExecution: %v", err)
	}
	opClosed := false
	defer func() {
		if !opClosed {
			_ = op.Close()
		}
	}()

	collectIDs := func(pattern string, rebind bool) []int64 {
		t.Helper()
		if rebind {
			if err := op.Rebind([]record.Value{record.TextValue(pattern)}); err != nil {
				t.Fatalf("Rebind(%q): %v", pattern, err)
			}
		}
		if err := op.Open(ctx); err != nil {
			t.Fatalf("Open(%q): %v", pattern, err)
		}
		var ids []int64
		for {
			ch, err := op.Next(ctx)
			if err != nil {
				t.Fatalf("Next(%q): %v", pattern, err)
			}
			if ch == nil {
				break
			}
			for r := range ch.LogicalLen() {
				ids = append(ids, ch.Cols[0].GetValue(ch.RowIndex(r)).Int64())
			}
		}
		slices.Sort(ids)
		return ids
	}

	// Trigram-accelerated binding ("channels" matches docs 12 and 13).
	if got := collectIDs("channels", false); !slices.Equal(got, []int64{12, 13}) {
		t.Fatalf("channels ids = %v, want [12 13]", got)
	}
	// Verify Explain traverses trigram op cleanly.
	if exp := op.Explain(); exp.Name == "" || !explainContainsOp(exp, "TrigramScan") {
		t.Fatalf("expected Explain tree containing TrigramScan, got %+v", exp)
	}

	// Rebind to short (<3 char) pattern -> exercises trigramScanOp.nextFallback.
	if got := collectIDs("go", true); !slices.Equal(got, []int64{13}) {
		t.Fatalf("short pattern 'go' ids = %v, want [13]", got)
	}
	// Rebind to empty pattern -> fallback returns all rows [1..13].
	wantAll := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}
	if got := collectIDs("", true); !slices.Equal(got, wantAll) {
		t.Fatalf("empty pattern ids = %v, want %v", got, wantAll)
	}
	// Rebind to non-matching 3+ char trigram pattern -> empty result.
	if got := collectIDs("zzzznomatch", true); len(got) != 0 {
		t.Fatalf("nomatch pattern ids = %v, want empty", got)
	}
	// Canceled context rejected immediately on Open after Rebind.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := op.Rebind([]record.Value{record.TextValue("go")}); err != nil {
		t.Fatalf("Rebind canceled: %v", err)
	}
	if err := op.Open(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open canceled err = %v, want context.Canceled", err)
	}
	if err := op.Close(); err != nil {
		t.Fatalf("op.Close: %v", err)
	}
	opClosed = true
	if used := mem.Used(); used != 0 {
		t.Fatalf("mem leaked after trigram rebind sequence: used=%d", used)
	}

	// Tight WorkMem (16 B = 1 trigramRowKeyMemBytes) permits the first candidate
	// reservation then fails on the second, exercising trigramScanOp.releaseReserved().
	tight := eval.NewMemoryAccount(16, nil)
	opTight, err := cp.NewExecution(&exec.ExecContext{
		PageReader: rtx,
		Catalog:    tdb.cat,
		Mem:        tight,
		Params:     []record.Value{record.TextValue("jazz")},
	})
	if err != nil {
		t.Fatalf("NewExecution tight: %v", err)
	}
	if err := opTight.Open(ctx); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("tight trigram Open err = %v, want ErrMemoryLimitExceeded", err)
	}
	if err := opTight.Close(); err != nil {
		t.Fatalf("opTight.Close: %v", err)
	}
	if used := tight.Used(); used != 0 {
		t.Fatalf("tight trigram mem leaked: used=%d", used)
	}

	// Tight WorkMem (48 B = 2 * ftsHitMemBytes) permits two FTS hit reservations
	// before failing on the third, exercising ftsSearchOp.releaseReserved() with non-zero bytes.
	ftsPipe, err := prql.CompileQuery(`from docs | search $1 score:score | select { id, score }`, tdb.cat)
	if err != nil {
		t.Fatalf("CompileQuery fts: %v", err)
	}
	ftsPhys, err := plan.OptimizeQuery(ftsPipe, plan.OptimizeOptions{Catalog: tdb.cat, Folder: execPlanFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery fts: %v", err)
	}
	ftsCP, err := exec.Build(ftsPhys)
	if err != nil {
		t.Fatalf("Build fts: %v", err)
	}
	ftsTight := eval.NewMemoryAccount(48, nil)
	ftsOp, err := ftsCP.NewExecution(&exec.ExecContext{
		PageReader: rtx,
		Catalog:    tdb.cat,
		Mem:        ftsTight,
		Params:     []record.Value{record.TextValue("jazz")},
	})
	if err != nil {
		t.Fatalf("NewExecution fts tight: %v", err)
	}
	if exp := ftsOp.Explain(); exp.Name == "" || !explainContainsOp(exp, "FTSSearch") {
		t.Fatalf("expected Explain tree containing FTSSearch, got %+v", exp)
	}
	if err := ftsOp.Open(ctx); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("tight FTS Open err = %v, want ErrMemoryLimitExceeded", err)
	}
	if err := ftsOp.Close(); err != nil {
		t.Fatalf("ftsOp.Close: %v", err)
	}
	if used := ftsTight.Used(); used != 0 {
		t.Fatalf("tight FTS mem leaked: used=%d", used)
	}
}

func explainContainsOp(n exec.ExplainNode, want string) bool {
	if n.Name == want {
		return true
	}
	for _, ch := range n.Children {
		if explainContainsOp(ch, want) {
			return true
		}
	}
	return false
}

func TestSort_ComputedKeysAndUnionSortStability(t *testing.T) {
	tdb := buildExecFTSDB(t)
	ctx := t.Context()

	// Computed sort keys exercise evalComputedSortKeyVectors and closeSortKeyVectors,
	// with a tied primary key so the secondary computed key (`text.lower title`) breaks ties.
	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	_, rows := runExecFTSQuery(
		t,
		tdb,
		`from docs | sort { -(id % 2), text.lower title } | select { id }`,
		mem,
		nil,
	)
	if len(rows) != 13 {
		t.Fatalf("computed sort len = %d, want 13", len(rows))
	}
	gotIDs := make([]int64, len(rows))
	for i, r := range rows {
		gotIDs[i] = r[0].Int64()
	}
	// Odd IDs (-(id%2) == -1) come first sorted by lower(title), then even IDs (0).
	// Even titles: "jazz capital"(12), "jazz jazz"(2), "jazz published four"(10),
	// "jazz published two"(8), "jazz radio"(6), "midnight jazz"(4).
	wantIDs := []int64{13, 5, 1, 3, 7, 9, 11, 12, 2, 10, 8, 6, 4}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("computed sort ids = %v, want %v", gotIDs, wantIDs)
	}
	if used := mem.Used(); used != 0 {
		t.Fatalf("computed sort mem leak: used=%d", used)
	}

	// Union of float branch followed by int/null branch widened by appendOp before sortOp:
	// verify widened types and stable null tie-breaking order (id=2 before id=4).
	makeColRel := func(vals ...ir.Expr) *ir.Pipeline {
		relRows := make([][]ir.Expr, len(vals))
		for i, v := range vals {
			relRows[i] = []ir.Expr{&ir.Literal{Value: int64(i + 1), Type: ir.TypeInt}, v}
		}
		return &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{
					{Name: "id", Type: ir.TypeInt},
					{Name: "v", Type: ir.TypeFloat},
				},
				Rows: relRows,
			},
			Columns: []ir.Column{
				{Name: "id", Type: ir.TypeInt},
				{Name: "v", Type: ir.TypeFloat},
			},
		}
	}
	unionPipe := &ir.Pipeline{
		Subquery: makeColRel(
			&ir.Literal{Value: 2.5, Type: ir.TypeFloat},
			&ir.Literal{Value: nil, Type: ir.TypeNull},
		),
		Columns: []ir.Column{
			{Name: "id", Type: ir.TypeInt},
			{Name: "v", Type: ir.TypeFloat},
		},
		Transforms: []ir.Transform{
			&ir.SetOp{
				Kind: "append",
				Relation: &ir.Pipeline{
					Relation: &ir.Relation{
						Columns: []ir.Column{
							{Name: "id", Type: ir.TypeInt},
							{Name: "v", Type: ir.TypeInt},
						},
						Rows: [][]ir.Expr{
							{
								&ir.Literal{Value: int64(3), Type: ir.TypeInt},
								&ir.Literal{Value: int64(1), Type: ir.TypeInt},
							},
							{
								&ir.Literal{Value: int64(4), Type: ir.TypeInt},
								&ir.Literal{Value: nil, Type: ir.TypeNull},
							},
						},
					},
					Columns: []ir.Column{
						{Name: "id", Type: ir.TypeInt},
						{Name: "v", Type: ir.TypeInt},
					},
				},
			},
			&ir.Sort{
				Fields: []ir.SortField{{
					Expr: &ir.ColumnRef{Index: 1, Name: "v", Segments: []string{"v"}, Type: ir.TypeFloat},
				}},
			},
		},
	}

	phys, err := plan.OptimizeQuery(unionPipe, plan.OptimizeOptions{Catalog: tdb.cat, Folder: execPlanFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery union+sort: %v", err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("Build union+sort: %v", err)
	}
	mem2 := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	op, err := cp.NewExecution(&exec.ExecContext{Catalog: tdb.cat, Mem: mem2})
	if err != nil {
		t.Fatalf("NewExecution union+sort: %v", err)
	}
	if err := op.Open(ctx); err != nil {
		_ = op.Close()
		t.Fatalf("Open union+sort: %v", err)
	}
	var gotIDsU []int64
	var gotVals []record.Value
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			_ = op.Close()
			t.Fatalf("Next union+sort: %v", err)
		}
		if ch == nil {
			break
		}
		for r := range ch.LogicalLen() {
			physIdx := ch.RowIndex(r)
			gotIDsU = append(gotIDsU, ch.Cols[0].GetValue(physIdx).Int64())
			gotVals = append(gotVals, ch.Cols[1].GetValue(physIdx))
		}
	}
	if err := op.Close(); err != nil {
		t.Fatalf("union+sort op.Close: %v", err)
	}
	if used := mem2.Used(); used != 0 {
		t.Fatalf("union+sort mem leak: used=%d", used)
	}
	if !slices.Equal(gotIDsU, []int64{3, 1, 2, 4}) ||
		len(gotVals) != 4 ||
		gotVals[0].Type() != record.TypeFloat || gotVals[0].Float64() != 1.0 ||
		gotVals[1].Type() != record.TypeFloat || gotVals[1].Float64() != 2.5 ||
		!gotVals[2].IsNull() || !gotVals[3].IsNull() {
		t.Fatalf("widened sort rows = ids=%v vals=%+v, want ids=[3 1 2 4] vals=[1.0 2.5 null null]", gotIDsU, gotVals)
	}
}

func TestWindow_RangeFrameAllTypesAndBoundaries(t *testing.T) {
	cat := buildExecTestDB(t, 64*4096, 0, false).cat

	runRange := func(name string, ordType ir.Type, vals []ir.Expr, start, end float64, desc bool) []int64 {
		t.Helper()
		rows := make([][]ir.Expr, len(vals))
		for i, v := range vals {
			rows[i] = []ir.Expr{&ir.Literal{Value: int64(i + 1), Type: ir.TypeInt}, v}
		}
		cols := []ir.Column{
			{Name: "id", Type: ir.TypeInt},
			{Name: "ord", Type: ordType},
		}
		p := &ir.Pipeline{
			Relation: &ir.Relation{Columns: cols, Rows: rows},
			Columns:  append(append([]ir.Column(nil), cols...), ir.Column{Name: "cnt", Type: ir.TypeInt}),
			Transforms: []ir.Transform{
				&ir.Sort{
					Fields: []ir.SortField{{
						Expr: &ir.ColumnRef{Index: 1, Name: "ord", Segments: []string{"ord"}, Type: ordType},
						Desc: desc,
					}},
				},
				&ir.Window{
					Frame: &ir.WindowFrame{Kind: ir.FrameRange, Start: &start, End: &end},
					Order: []ir.SortField{{
						Expr: &ir.ColumnRef{Index: 1, Name: "ord", Segments: []string{"ord"}, Type: ordType},
						Desc: desc,
					}},
					Assignments: []ir.Assignment{{
						Name:     "cnt",
						Segments: []string{"cnt"},
						Value:    &ir.Call{Func: "std.count", Type: ir.TypeInt},
					}},
				},
			},
		}
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("%s OptimizeQuery: %v", name, err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("%s Build: %v", name, err)
		}
		mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		op, err := cp.NewExecution(&exec.ExecContext{Catalog: cat, Mem: mem})
		if err != nil {
			t.Fatalf("%s NewExecution: %v", name, err)
		}
		if err := op.Open(t.Context()); err != nil {
			_ = op.Close()
			t.Fatalf("%s Open: %v", name, err)
		}
		var out []int64
		for {
			ch, err := op.Next(t.Context())
			if err != nil {
				_ = op.Close()
				t.Fatalf("%s Next: %v", name, err)
			}
			if ch == nil {
				break
			}
			for r := range ch.LogicalLen() {
				out = append(out, ch.Cols[2].GetValue(ch.RowIndex(r)).Int64())
			}
		}
		if err := op.Close(); err != nil {
			t.Fatalf("%s Close: %v", name, err)
		}
		if used := mem.Used(); used != 0 {
			t.Fatalf("%s mem leak: used=%d", name, used)
		}
		return out
	}

	assertRange := func(name string, got, want []int64) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
	}

	// Int with overflow clamping (MaxInt64, MinInt64) + null order key, asc and desc.
	intVals := []ir.Expr{
		&ir.Literal{Value: int64(math.MinInt64), Type: ir.TypeInt},
		&ir.Literal{Value: int64(10), Type: ir.TypeInt},
		&ir.Literal{Value: int64(12), Type: ir.TypeInt},
		&ir.Literal{Value: int64(math.MaxInt64), Type: ir.TypeInt},
		&ir.Literal{Value: nil, Type: ir.TypeNull},
	}
	assertRange("int_asc", runRange("int_asc", ir.TypeInt, intVals, -3, 3, false), []int64{1, 2, 2, 1, 1})
	assertRange("int_desc", runRange("int_desc", ir.TypeInt, intVals, -3, 3, true), []int64{1, 2, 2, 1, 1})
	assertRange("int_frac", runRange("int_frac", ir.TypeInt, intVals[:3], -2.5, 2.5, false), []int64{1, 2, 2})

	// Float asc & desc.
	floatVals := []ir.Expr{
		&ir.Literal{Value: 1.0, Type: ir.TypeFloat},
		&ir.Literal{Value: 2.5, Type: ir.TypeFloat},
		&ir.Literal{Value: 5.0, Type: ir.TypeFloat},
	}
	assertRange("float_asc", runRange("float_asc", ir.TypeFloat, floatVals, -1.5, 1.5, false), []int64{2, 2, 1})
	assertRange("float_desc", runRange("float_desc", ir.TypeFloat, floatVals, -1.5, 1.5, true), []int64{1, 2, 2})

	// Date asc & desc.
	dateVals := []ir.Expr{
		&ir.Literal{Value: "2026-01-01", Type: ir.TypeDate},
		&ir.Literal{Value: "2026-01-02", Type: ir.TypeDate},
		&ir.Literal{Value: "2026-01-10", Type: ir.TypeDate},
	}
	assertRange("date_asc", runRange("date_asc", ir.TypeDate, dateVals, -2, 2, false), []int64{2, 2, 1})
	assertRange("date_desc", runRange("date_desc", ir.TypeDate, dateVals, -2, 2, true), []int64{1, 2, 2})

	// Time asc & desc.
	timeVals := []ir.Expr{
		&ir.Literal{Value: "10:00:00", Type: ir.TypeTime},
		&ir.Literal{Value: "10:00:02", Type: ir.TypeTime},
		&ir.Literal{Value: "10:00:10", Type: ir.TypeTime},
	}
	assertRange("time_asc", runRange("time_asc", ir.TypeTime, timeVals, -3, 3, false), []int64{2, 2, 1})
	assertRange("time_desc", runRange("time_desc", ir.TypeTime, timeVals, -3, 3, true), []int64{1, 2, 2})

	// Timestamp asc & desc with sub-second offset triggering nanosecond carry/borrow.
	tsVals := []ir.Expr{
		&ir.Literal{Value: "2026-01-01T00:00:00.200Z", Type: ir.TypeTimestamp},
		&ir.Literal{Value: "2026-01-01T00:00:00.900Z", Type: ir.TypeTimestamp},
		&ir.Literal{Value: "2026-01-01T00:00:05.000Z", Type: ir.TypeTimestamp},
	}
	assertRange("ts_asc", runRange("ts_asc", ir.TypeTimestamp, tsVals, -0.5, 0.8, false), []int64{2, 1, 1})
	assertRange("ts_desc", runRange("ts_desc", ir.TypeTimestamp, tsVals, -0.8, 0.5, true), []int64{1, 1, 2})
}
