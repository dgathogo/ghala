package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/composite"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/table"
)

func buildAntiJoinTables(t *testing.T) (left, right *table.Table, prov *MockTableProvider) {
	t.Helper()
	left = newSeededTable(t,
		[]string{"id", "cat", "flag"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "cat", TypeID: encoding.TypeVarchar, IsNullable: false},
			{Name: "flag", TypeID: encoding.TypeBoolean, IsNullable: false},
		},
		[][]any{
			{int64(1), "a", true},
			{int64(2), "a", false},
			{int64(3), "b", true},
			{nil, "b", true},
			{int64(4), "c", false},
		},
	)
	registerIndex(t, left, 1, "idx_left_cat")

	right = newSeededTable(t,
		[]string{"id", "note", "notnull_code", "score"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "note", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "notnull_code", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "score", TypeID: encoding.TypeInt, IsNullable: false},
		},
		[][]any{
			{int64(1), "ok", int64(10), int64(50)},
			{int64(1), "dup", int64(11), int64(60)},
			{int64(3), nil, int64(30), int64(5)},
			{nil, "null-key", int64(99), int64(100)},
		},
	)
	prov = &MockTableProvider{tables: map[string]*table.Table{
		"l": left,
		"r": right,
	}}
	return left, right, prov
}

func naiveLeftAntiRows(t *testing.T, left, right *table.Table, on, filter prql.Expr) [][]any {
	t.Helper()
	lScan := NewTableScanOperator("l", left)
	rScan := NewTableScanOperator("r", right)
	var joinOp Operator
	var err error
	if on != nil {
		joinOp, err = NewNestedLoopJoinOperator(lScan, rScan, "r", on, "left", nil)
	} else {
		joinOp, err = NewHashJoinOperator(lScan, rScan, "r", []joinKey{{outerIdx: 0, innerIdx: 0}}, nil, "left", nil)
	}
	if err != nil {
		t.Fatalf("naive join build: %v", err)
	}
	root := joinOp
	if filter != nil {
		root = NewFilterOperator(joinOp, filter, nil)
	}
	return drainPlanRows(t, root)
}

func TestHashAntiJoin_PlanRewriteAndParity(t *testing.T) {
	left, right, prov := buildAntiJoinTables(t)

	// 1. Standard LEFT JOIN + R.id == null -> HashAntiJoinOperator.
	plan := mustPlan(
		t,
		`from l | join side:left r (l.id == r.id) | filter r.id == null`,
		prov, nil, nil,
	)
	anti, ok := plan.(*HashAntiJoinOperator)
	if !ok {
		t.Fatalf("plan = %T, want *HashAntiJoinOperator", plan)
	}
	if !slices.Equal(anti.Schema(), []string{"id", "cat", "flag", "r.id", "r.note", "r.notnull_code", "r.score"}) {
		t.Fatalf("unexpected schema: %v", anti.Schema())
	}
	got := drainPlanRows(t, anti)
	// Row 1 and 3 match (id 1 and id 3), so id 2, nil, 4 survive with NULL right columns.
	want := [][]any{
		{int64(2), "a", false, nil, nil, nil, nil},
		{nil, "b", true, nil, nil, nil, nil},
		{int64(4), "c", false, nil, nil, nil, nil},
	}
	if !sameMultiset(got, want) {
		t.Fatalf("anti-join rows = %v, want %v", got, want)
	}

	// 2. Non-nullable non-key column `r.notnull_code == null` also rewrites safely.
	planNN := mustPlan(
		t,
		`from l | join side:left r (==id) | filter r.notnull_code == null`,
		prov, nil, nil,
	)
	if _, ok := planNN.(*HashAntiJoinOperator); !ok {
		t.Fatalf("non-nullable filter plan = %T, want *HashAntiJoinOperator", planNN)
	}
	if gotNN := drainPlanRows(t, planNN); !sameMultiset(gotNN, want) {
		t.Fatalf("non-nullable anti-join rows = %v, want %v", gotNN, want)
	}

	// 3. Compound filter splits outer-only conjunct below HashAntiJoinOperator.
	planSplit := mustPlan(
		t,
		`from l | join side:left r (==id) | filter (l.flag == true && r.id == null)`,
		prov, nil, nil,
	)
	splitAnti, ok := planSplit.(*HashAntiJoinOperator)
	if !ok {
		t.Fatalf("compound plan = %T, want *HashAntiJoinOperator", planSplit)
	}
	if _, isFilter := splitAnti.Outer.(*FilterOperator); !isFilter {
		t.Fatalf("expected outer-only filter pushed onto AntiJoin.Outer, got %T", splitAnti.Outer)
	}
	wantFlagTrue := [][]any{
		{nil, "b", true, nil, nil, nil, nil},
	}
	if gotSplit := drainPlanRows(t, splitAnti); !sameMultiset(gotSplit, wantFlagTrue) {
		t.Fatalf("split anti-join rows = %v, want %v", gotSplit, wantFlagTrue)
	}

	// 4. Join with residual predicate (`r.score > 10`) keeps id=3 (score=5 fails residual).
	planRes := mustPlan(
		t,
		`from l | join side:left r (l.id == r.id && r.score > 10) | filter r.id == null`,
		prov, nil, nil,
	)
	resAnti, ok := planRes.(*HashAntiJoinOperator)
	if !ok {
		t.Fatalf("residual plan = %T, want *HashAntiJoinOperator", planRes)
	}
	if resAnti.residual == nil {
		t.Fatal("expected non-nil residual on HashAntiJoinOperator")
	}
	wantRes := [][]any{
		{int64(2), "a", false, nil, nil, nil, nil},
		{int64(3), "b", true, nil, nil, nil, nil},
		{nil, "b", true, nil, nil, nil, nil},
		{int64(4), "c", false, nil, nil, nil, nil},
	}
	if gotRes := drainPlanRows(t, resAnti); !sameMultiset(gotRes, wantRes) {
		t.Fatalf("residual anti-join rows = %v, want %v", gotRes, wantRes)
	}

	// 5. Parity check vs naive LEFT JOIN + filter when residual on right is checked.
	_ = left
	_ = right
	naive := naiveLeftAntiRows(t, left, right,
		&prql.Binary{
			Op: token.TokenAnd,
			Left: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 0},
				Right: &prql.ColumnRef{Index: 3},
			},
			Right: &prql.Binary{
				Op:    token.TokenGt,
				Left:  &prql.ColumnRef{Index: 6},
				Right: &prql.Literal{Value: int64(10)},
			},
		},
		&prql.IsNull{Expr: &prql.ColumnRef{Index: 3}},
	)
	if !sameMultiset(wantRes, naive) {
		t.Fatalf("parity check mismatch vs naive LEFT JOIN: naive=%v", naive)
	}
}

// A filter on a nullable non-key right column (`r.note == null`) MUST NOT
// rewrite to HashAntiJoinOperator because matched rows with r.note IS NULL
// must also be emitted.
func TestHashAntiJoin_NullableNonKeyGuardDoesNotRewrite(t *testing.T) {
	_, _, prov := buildAntiJoinTables(t)
	plan := mustPlan(
		t,
		`from l | join side:left r (==id) | filter r.note == null`,
		prov, nil, nil,
	)
	fop, ok := plan.(*FilterOperator)
	if !ok {
		t.Fatalf("plan = %T, want *FilterOperator above join", plan)
	}
	if _, isAnti := fop.Child.(*HashAntiJoinOperator); isAnti {
		t.Fatal("nullable non-key R.note == null must NOT rewrite to HashAntiJoinOperator")
	}
	got := drainPlanRows(t, plan)
	// Row 3 matched r(id=3, note=nil), PLUS unmatched rows (2, nil, 4).
	want := [][]any{
		{int64(2), "a", false, nil, nil, nil, nil},
		{int64(3), "b", true, int64(3), nil, int64(30), int64(5)},
		{nil, "b", true, nil, nil, nil, nil},
		{int64(4), "c", false, nil, nil, nil, nil},
	}
	if !sameMultiset(got, want) {
		t.Fatalf("nullable non-key filter rows = %v, want %v", got, want)
	}
}

func TestHashAntiJoin_IndexGroupCountEmptyRightFastPathAndToggle(t *testing.T) {
	left := newSeededTable(t,
		[]string{"id", "cat"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "cat", TypeID: encoding.TypeVarchar, IsNullable: false},
		},
		[][]any{
			{int64(1), "jazz"},
			{int64(2), "jazz"},
			{int64(3), "rock"},
			{int64(4), "pop"},
		},
	)
	registerIndex(t, left, 1, "idx_cat")

	right := newSeededTable(t,
		[]string{"id", "flag"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "flag", TypeID: encoding.TypeBoolean, IsNullable: false},
		},
		// Initially only NULL-keyed row (matchable count == 0).
		[][]any{
			{nil, true},
		},
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"l": left, "r": right}}

	q := `from l | join side:left r (==id) | filter r.id == null | group {l.cat} (aggregate {n = count})`
	plan := mustPlan(t, q, prov, nil, nil)
	igc, ok := plan.(*IndexGroupCountOperator)
	if !ok {
		t.Fatalf("plan = %T, want *IndexGroupCountOperator", plan)
	}
	if igc.AntiJoin == nil {
		t.Fatal("expected IndexGroupCountOperator.AntiJoin to be set")
	}
	// Anti-join IndexGroupCount is not rebindable in place.
	if IsRebindable(igc) || RebindParams(igc, nil) {
		t.Fatal("expected IndexGroupCountOperator with AntiJoin to be non-rebindable")
	}

	// 1. Right has 0 matchable rows -> B+Tree CountByKey fast path (heap scan rows=0).
	gotEmpty := drainPlanRows(t, igc)
	wantFull := [][]any{{"jazz", int64(2)}, {"pop", int64(1)}, {"rock", int64(1)}}
	if !sameMultiset(gotEmpty, wantFull) {
		t.Fatalf("empty-R counts = %v, want %v", gotEmpty, wantFull)
	}
	if igc.probes != 1 {
		t.Fatalf("expected probes=1 on empty-R B+Tree fast path, got %d", igc.probes)
	}

	analyzeEmpty, err := ExplainAnalyze(context.Background(), mustResolve(t, q, prov, nil), prov, nil)
	if err != nil {
		t.Fatalf("ExplainAnalyze empty: %v", err)
	}
	if !strings.Contains(analyzeEmpty, "IndexGroupCount(l.idx_cat) [anti-join on r]") {
		t.Fatalf("missing IndexGroupCount anti-join label in explain analyze:\n%s", analyzeEmpty)
	}
	if !strings.Contains(analyzeEmpty, "SeqScan(l)  (est=4 rows=0") {
		t.Fatalf("expected SeqScan(l) rows=0 when R is empty in explain analyze:\n%s", analyzeEmpty)
	}

	// 2. Insert a matching row into R -> re-initing the SAME operator falls back cleanly.
	rids, _, _, err := right.InsertRows([][]any{{int64(1), true}}, nil)
	if err != nil {
		t.Fatalf("insert right: %v", err)
	}
	gotNonEmpty := drainPlanRows(t, igc)
	wantReduced := [][]any{{"jazz", int64(1)}, {"pop", int64(1)}, {"rock", int64(1)}}
	if !sameMultiset(gotNonEmpty, wantReduced) {
		t.Fatalf("non-empty-R counts = %v, want %v", gotNonEmpty, wantReduced)
	}
	if igc.probes != 0 {
		t.Fatalf("expected probes=0 on fallback path, got %d", igc.probes)
	}

	// 3. Delete inserted row from R -> same operator flips back to B+Tree fast path!
	if _, _, err := right.DeleteRows(rids, nil); err != nil {
		t.Fatalf("delete right: %v", err)
	}
	gotReEmptied := drainPlanRows(t, igc)
	if !sameMultiset(gotReEmptied, wantFull) || igc.probes != 1 {
		t.Fatalf("re-emptied counts = %v probes=%d, want %v probes=1", gotReEmptied, igc.probes, wantFull)
	}

	// 4. ExplainPlan (cost-only) and ExplainAnalyze (non-empty) run cleanly.
	exCost, err := ExplainPlan(mustResolve(t, q, prov, nil), prov, nil)
	if err != nil || !strings.Contains(exCost, "IndexGroupCount(l.idx_cat) [anti-join on r]") {
		t.Fatalf("ExplainPlan = %q err=%v", exCost, err)
	}

	// 5. Workspace overlay must disable B+Tree CountByKey and see staged rows in R.
	ws := table.NewWorkspace(nil)
	ovLeft := ws.ViewFor("l", left)
	ovRight := ws.ViewFor("r", right)
	if _, _, _, err := ovRight.InsertRows([][]any{{int64(3), true}}, nil); err != nil {
		t.Fatalf("stage insert r: %v", err)
	}
	ovProv := overlayTableProvider{
		views: map[string]table.View{"l": ovLeft, "r": ovRight},
		phys:  map[string]*table.Table{"l": left, "r": right},
	}
	ovPlan := mustPlan(t, q, ovProv, nil, nil)
	gotOv := drainPlanRows(t, ovPlan)
	wantOv := [][]any{{"jazz", int64(2)}, {"pop", int64(1)}}
	if !sameMultiset(gotOv, wantOv) {
		t.Fatalf("overlay counts = %v, want %v", gotOv, wantOv)
	}
}

type overlayTableProvider struct {
	views map[string]table.View
	phys  map[string]*table.Table
}

func (p overlayTableProvider) GetTable(name string) (table.View, error) {
	v, ok := p.views[name]
	if !ok {
		return nil, fmt.Errorf("table %q not found", name)
	}
	return v, nil
}

func (p overlayTableProvider) GetPhysical(name string) (*table.Table, error) {
	t, ok := p.phys[name]
	if !ok {
		return nil, fmt.Errorf("physical table %q not found", name)
	}
	return t, nil
}

func TestHashAntiJoin_BuildLimitAndExplainAndJSONB(t *testing.T) {
	left := newSeededTable(t,
		[]string{"id", "doc"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "doc", TypeID: encoding.TypeJSONB},
		},
		[][]any{
			{int64(1), []byte(`{"a":1}`)},
			{int64(2), []byte(`{"b":2}`)},
		},
	)
	right := newSeededTable(t,
		[]string{"id", "x"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "x", TypeID: encoding.TypeInt},
		},
		[][]any{
			{int64(1), int64(10)},
			{int64(3), int64(30)},
		},
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"l": left, "r": right}}

	q := `from l | join side:left r (==id) | filter r.id == null`
	plan := mustPlan(t, q, prov, nil, nil)
	anti, ok := plan.(*HashAntiJoinOperator)
	if !ok {
		t.Fatalf("plan = %T, want *HashAntiJoinOperator", plan)
	}

	// JSONBColumns detects doc at column index 1 through HashAntiJoinOperator.
	jsonCols := JSONBColumns(anti)
	if !jsonCols[1] || len(jsonCols) != 1 {
		t.Fatalf("JSONBColumns = %v, want {1: true}", jsonCols)
	}

	// ExplainPlan and ExplainAnalyze render HashAntiJoin cleanly.
	ex, err := ExplainPlan(mustResolve(t, q, prov, nil), prov, nil)
	if err != nil || !strings.Contains(ex, "HashAntiJoin on r") {
		t.Fatalf("ExplainPlan = %q err=%v", ex, err)
	}
	ea, err := ExplainAnalyze(context.Background(), mustResolve(t, q, prov, nil), prov, nil)
	if err != nil || !strings.Contains(ea, "HashAntiJoin on r") || !strings.Contains(ea, "build=2") {
		t.Fatalf("ExplainAnalyze = %q err=%v", ea, err)
	}

	// MaxBuildRows enforces ErrHashJoinMemoryLimit.
	anti.MaxBuildRows = 1
	if err := anti.Init(context.Background()); !errors.Is(err, ErrHashJoinMemoryLimit) {
		t.Fatalf("expected ErrHashJoinMemoryLimit, got %v", err)
	}
	_ = anti.Close()
}

type closeTrackingOperator struct {
	schema []string
	rows   []*Tuple
	idx    int
	closed int
}

func (o *closeTrackingOperator) Init(context.Context) error {
	o.idx = 0
	return nil
}

func (o *closeTrackingOperator) Next(context.Context) (*Tuple, error) {
	if o.idx >= len(o.rows) {
		return nil, io.EOF
	}
	t := o.rows[o.idx]
	o.idx++
	return t, nil
}

func (o *closeTrackingOperator) Close() error {
	o.closed++
	return nil
}

func (o *closeTrackingOperator) Schema() []string { return o.schema }

func TestHashAntiJoin_InnerClosedAndBuildLimitExactAndStaleProbeRows(t *testing.T) {
	// 1. Inner closed both on ErrHashJoinMemoryLimit and when wrapped in LimitOperator.
	left := newSeededTable(t,
		[]string{"id", "cat"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
			{Name: "cat", TypeID: encoding.TypeVarchar, IsNullable: false},
		},
		[][]any{{int64(1), "a"}, {int64(2), "a"}, {int64(3), "b"}},
	)
	registerIndex(t, left, 1, "idx_cat")

	tracker := &closeTrackingOperator{
		schema: []string{"id"},
		rows: []*Tuple{
			{Values: []any{nil}},      // NULL key does not count against MaxBuildRows
			{Values: []any{int64(1)}}, // nonNull = 1
			{Values: []any{int64(2)}}, // nonNull = 2
		},
	}
	limInner := NewLimitOperator(tracker, 1, 0)
	antiLim, err := NewHashAntiJoinOperator(
		NewTableScanOperator("l", left), limInner, "r", []joinKey{{outerIdx: 0, innerIdx: 0}}, nil, nil,
	)
	if err != nil {
		t.Fatalf("NewHashAntiJoinOperator: %v", err)
	}
	if err := antiLim.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if tracker.closed == 0 {
		t.Fatal("expected LimitOperator child to be closed immediately after initBuild")
	}
	_ = antiLim.Close()

	// Exceeding MaxBuildRows on non-NULL rows still closes Inner.
	tracker.closed = 0
	antiLim2, err := NewHashAntiJoinOperator(
		NewTableScanOperator("l", left), tracker, "r", []joinKey{{outerIdx: 0, innerIdx: 0}}, nil, nil,
	)
	if err != nil {
		t.Fatalf("NewHashAntiJoinOperator2: %v", err)
	}
	antiLim2.MaxBuildRows = 1
	if err := antiLim2.Init(context.Background()); !errors.Is(err, ErrHashJoinMemoryLimit) {
		t.Fatalf("expected ErrHashJoinMemoryLimit, got %v", err)
	}
	if tracker.closed == 0 {
		t.Fatal("expected Inner to be closed on ErrHashJoinMemoryLimit")
	}

	// Exact boundary: 1 NULL row + 1 non-NULL row succeeds with MaxBuildRows == 1.
	tracker.rows = []*Tuple{{Values: []any{nil}}, {Values: []any{int64(1)}}}
	if err := antiLim2.Init(context.Background()); err != nil {
		t.Fatalf("exact boundary with NULL row: %v", err)
	}
	rowsExact := drainPlanRows(t, antiLim2)
	if len(rowsExact) != 2 {
		t.Fatalf("exact boundary rows = %d, want 2", len(rowsExact))
	}

	// 2. Non-empty -> all-NULL-key empty toggle resets ProbeRows and clears buildPrepared.
	right := newSeededTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsNullable: true}},
		[][]any{{int64(1)}},
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"l": left, "r": right}}
	plan := mustPlan(
		t,
		`from l | join side:left r (==id) | filter r.id == null | group {l.cat} (aggregate {n = count})`,
		prov, nil, nil,
	)
	igc := plan.(*IndexGroupCountOperator)
	_ = drainPlanRows(t, igc)
	if igc.Counters().ProbeRows != 3 {
		t.Fatalf("fallback ProbeRows = %d, want 3", igc.Counters().ProbeRows)
	}
	// Replace R's row key with NULL (keeping RowCount() == 1).
	rRows, _ := table.ScanAll(right)
	if _, _, err := right.UpdateRows(
		[]table.CellUpdate{{RowID: rRows[0].RowID, ColIdx: 0, NewVal: nil}},
		nil,
	); err != nil {
		t.Fatalf("update R to NULL: %v", err)
	}
	_ = drainPlanRows(t, igc)
	if c := igc.Counters(); c.ProbeRows != 0 || c.IndexProbes != 1 {
		t.Fatalf("expected ProbeRows=0 and IndexProbes=1 after empty toggle, got %+v", c)
	}
	if igc.AntiJoin.buildPrepared {
		t.Fatal("expected buildPrepared=false after fast-path Init")
	}
}

func TestHashAntiJoin_EnumsAndReshapedSelectAndIRBinaryNil(t *testing.T) {
	cat := catalog.NewCatalog()
	et, err := cat.AddEnumType("tier", []string{"bronze", "silver", "gold"})
	if err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}
	users := newSeededTable(t,
		[]string{"id", "level", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{
				Name:             "level",
				TypeID:           et.TypeID,
				EnumValues:       et.Values(),
				EnumMemberValues: []int16{1, 2, 3},
			},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
		},
		[][]any{
			{int64(1), encoding.EnumValue{TypeID: et.TypeID, Value: 2}, "alice"},
			{int64(2), encoding.EnumValue{TypeID: et.TypeID, Value: 3}, "bob"},
		},
	)
	right := newSeededTable(t,
		[]string{"id", "note"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "note", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
		[][]any{{int64(2), "x"}},
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"users": users, "r": right}}

	// 1. Enum predicate in postExtra succeeds cleanly (valid label) and rejects invalid label with ErrInvalidEnumLabel.
	planPost, err := resolveAndBuild(
		`from users | join side:left r (==id) | filter (r.id == null && (level == "silver" || r.note == "x"))`,
		prov, cat, nil,
	)
	if err != nil {
		t.Fatalf("postExtra valid enum failed: %v", err)
	}
	if rows := drainPlanRows(t, planPost); len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("postExtra enum rows = %v, want id=1 only", rows)
	}
	if _, err := resolveAndBuild(
		`from users | join side:left r (==id) | filter (r.id == null && (level == "platinum" || r.note == "x"))`,
		prov, cat, nil,
	); !errors.Is(err, ErrInvalidEnumLabel) {
		t.Fatalf("invalid enum in postExtra = %v, want ErrInvalidEnumLabel", err)
	}

	// 2. Reshaped select aliasing a text column to "level" does NOT mis-rewrite enum literals.
	qReshaped := `from users | select { id, level = name } | join side:left r (==id) | filter (r.id == null && level == "alice")`
	planReshaped, err := resolveAndBuild(qReshaped, prov, cat, nil)
	if err != nil {
		t.Fatalf("reshaped select failed: %v", err)
	}
	if rows := drainPlanRows(t, planReshaped); len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("reshaped select rows = %v, want id=1", rows)
	}

	// 3. Direct IR Binary(TokenEq, r.id, Literal(nil)) MUST NOT rewrite (evaluates 3VL UNKNOWN -> 0 rows).
	pIR := &prql.Pipeline{
		Source: "users",
		Transforms: []prql.Transform{
			&prql.Join{
				Side:  "left",
				Table: "r",
				On: &prql.Binary{
					Op:    token.TokenEq,
					Left:  &prql.ColumnRef{Index: 0},
					Right: &prql.ColumnRef{Index: 3},
				},
			},
			&prql.Filter{
				Predicate: &prql.Binary{
					Op:    token.TokenEq,
					Left:  &prql.ColumnRef{Index: 3},
					Right: &prql.Literal{Value: nil},
				},
			},
		},
	}
	opIR, err := BuildPlan(pIR, prov, nil)
	if err != nil {
		t.Fatalf("BuildPlan IR Binary(==, nil): %v", err)
	}
	if fop, ok := opIR.(*FilterOperator); !ok {
		t.Fatalf("IR Binary(==, nil) root = %T, want *FilterOperator", opIR)
	} else if _, isAnti := fop.Child.(*HashAntiJoinOperator); isAnti {
		t.Fatal("IR Binary(TokenEq, r.id, nil) must NOT rewrite to HashAntiJoinOperator")
	}
	if rows := drainPlanRows(t, opIR); len(rows) != 0 {
		t.Fatalf("IR Binary(==, nil) emitted %d rows, want 0", len(rows))
	}
}

func TestHashAntiJoin_EdgePredicatesMixedNumericCompositeAndValidation(t *testing.T) {
	left := newSeededTable(t,
		[]string{"id", "k"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "k", TypeID: encoding.TypeDouble, IsNullable: true},
		},
		[][]any{
			{int64(1), float64(10.0)},
			{int64(2), float64(20.0)},
			{int64(3), nil},
		},
	)
	right := newSeededTable(t,
		[]string{"id", "k"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "k", TypeID: encoding.TypeInt, IsNullable: true},
		},
		[][]any{
			{int64(1), int64(10)},
		},
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"l": left, "r": right}}

	// 1. Mixed numeric int64/float64 + computed key (l.id + 1) == (r.id + 1).
	// Filtering on bare key r.k == null rewrites to HashAntiJoinOperator with both keys hashed.
	planMixed := mustPlan(
		t,
		`from l | join side:left r (l.k == r.k && (l.id + 1) == (r.id + 1)) | filter r.k == null | sort l.id`,
		prov, nil, nil,
	)
	sortOp, ok := planMixed.(*SortOperator)
	if !ok {
		t.Fatalf("mixed plan root = %T", planMixed)
	}
	if _, ok := sortOp.Child.(*HashAntiJoinOperator); !ok {
		t.Fatalf("mixed plan child = %T, want *HashAntiJoinOperator", sortOp.Child)
	}
	gotMixed := drainPlanRows(t, planMixed)
	if len(gotMixed) != 2 || gotMixed[0][0] != int64(2) || gotMixed[1][0] != int64(3) {
		t.Fatalf("mixed/computed rows = %v, want id=2 and id=3", gotMixed)
	}

	// 2. Non-key computed condition `l.id == (r.id ?? 0)` has computed innerExpr (so r.id is not a bare key,
	// and r.id is nullable): must NOT rewrite to HashAntiJoinOperator.
	planComputedNonKey := mustPlan(
		t,
		`from l | join side:left r (l.id == (r.id ?? 0)) | filter r.id == null`,
		prov, nil, nil,
	)
	if fop, ok := planComputedNonKey.(*FilterOperator); !ok {
		t.Fatalf("expected FilterOperator, got %T", planComputedNonKey)
	} else if _, isAnti := fop.Child.(*HashAntiJoinOperator); isAnti {
		t.Fatal("computed nullable r.id must NOT rewrite")
	}

	// 3. Subquery inner, OR filter, `!= null`, `&& false` in on, non-left joins.
	for _, tc := range []struct {
		name     string
		q        string
		wantAnti bool
	}{
		{
			name:     "subquery inner with key null check",
			q:        `from l | join side:left rs = (from r | select { id }) (l.id == rs.id) | filter rs.id == null`,
			wantAnti: true,
		},
		{
			name:     "subquery inner with non-key null check does not rewrite",
			q:        `from l | join side:left rs = (from r | select { id, k }) (l.id == rs.id) | filter rs.k == null`,
			wantAnti: false,
		},
		{
			name:     "OR predicate does not rewrite",
			q:        `from l | join side:left r (==id) | filter (r.id == null || l.id == 2)`,
			wantAnti: false,
		},
		{
			name:     "is not null does not rewrite",
			q:        `from l | join side:left r (==id) | filter r.id != null`,
			wantAnti: false,
		},
		{
			name:     "inner join does not rewrite",
			q:        `from l | join side:inner r (==id) | filter r.id == null`,
			wantAnti: false,
		},
		{
			name:     "false residual in on keeps all left rows unmatched",
			q:        `from l | join side:left r (l.id == r.id && false) | filter r.id == null`,
			wantAnti: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mustPlan(t, tc.q, prov, nil, nil)
			_, isAnti := p.(*HashAntiJoinOperator)
			if isAnti != tc.wantAnti {
				t.Fatalf("isAnti = %v, want %v (got %T)", isAnti, tc.wantAnti, p)
			}
			_ = drainPlanRows(t, p)
		})
	}

	// 4. Composite key with NULL field inside composite.Record never matches in anti-join.
	recWithNil := &composite.Record{TypeID: 1, Fields: map[catalog.FieldID]any{1: int64(1), 2: nil}}
	recValid := &composite.Record{TypeID: 1, Fields: map[catalog.FieldID]any{1: int64(1), 2: int64(2)}}
	compOp, err := NewHashAntiJoinOperator(
		&closeTrackingOperator{
			schema: []string{"rec"},
			rows:   []*Tuple{{Values: []any{recWithNil}}, {Values: []any{recValid}}},
		},
		&closeTrackingOperator{
			schema: []string{"rec"},
			rows:   []*Tuple{{Values: []any{recWithNil}}, {Values: []any{recValid}}},
		},
		"r", []joinKey{{outerIdx: 0, innerIdx: 0}}, nil, nil,
	)
	if err != nil {
		t.Fatalf("composite anti join: %v", err)
	}
	compRows := drainPlanRows(t, compOp)
	// First row has NULL inside composite, so it cannot match and MUST survive; second matches and is dropped.
	if len(compRows) != 1 {
		t.Fatalf("composite rows = %d, want 1", len(compRows))
	}

	// 5. Validation errors.
	scan := NewTableScanOperator("l", left)
	validKeys := []joinKey{{outerIdx: 0, innerIdx: 0}}
	badKeys := []joinKey{{outerIdx: 99, innerIdx: 0}}
	if _, err := NewHashAntiJoinOperator(nil, scan, "r", validKeys, nil, nil); err == nil {
		t.Fatal("expected error for nil outer")
	}
	if _, err := NewHashAntiJoinOperator(scan, nil, "r", validKeys, nil, nil); err == nil {
		t.Fatal("expected error for nil inner")
	}
	if _, err := NewHashAntiJoinOperator(scan, scan, "r", nil, nil, nil); err == nil {
		t.Fatal("expected error for empty keys")
	}
	if _, err := NewHashAntiJoinOperator(scan, scan, "r", badKeys, nil, nil); err == nil {
		t.Fatal("expected error for out-of-range key")
	}
}
