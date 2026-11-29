package exec

import (
	"slices"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

func newIndexGroupTable(t *testing.T, nullable bool) *table.Table {
	t.Helper()
	tbl := newSeededTable(t,
		[]string{"tag", "score"},
		[]table.ColumnMeta{
			{Name: "tag", TypeID: encoding.TypeVarchar, IsNullable: nullable},
			{Name: "score", TypeID: encoding.TypeInt},
		},
		[][]any{
			{"jazz", int64(10)},
			{"rock", int64(20)},
			{"jazz", int64(30)},
			{"pop", int64(40)},
			{"jazz", int64(50)},
		},
	)
	registerIndex(t, tbl, 0, "idx_tag")
	registerIndex(t, tbl, 1, "idx_score")
	return tbl
}

func TestIndexGroupCountOperator_CommittedOverlayAndReInit(t *testing.T) {
	tbl := newIndexGroupTable(t, false)
	cat := &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}

	plan := mustPlan(
		t,
		`from items | group {tag} (aggregate { a = count, b = count this }) | sort {-a, tag}`,
		cat, nil, nil,
	)
	sortOp, ok := plan.(*SortOperator)
	if !ok {
		t.Fatalf("root = %T, want *SortOperator", plan)
	}
	if _, ok := sortOp.Child.(*IndexGroupCountOperator); !ok {
		t.Fatalf("group child = %T, want *IndexGroupCountOperator", sortOp.Child)
	}
	wantSchema := []string{"tag", "a", "b"}
	if !slices.Equal(plan.Schema(), wantSchema) {
		t.Fatalf("schema = %v, want %v", plan.Schema(), wantSchema)
	}

	want := [][]any{
		{"jazz", int64(3), int64(3)},
		{"pop", int64(1), int64(1)},
		{"rock", int64(1), int64(1)},
	}
	first := drainPlanRows(t, plan)
	second := drainPlanRows(t, plan)
	if !sameMultiset(first, want) || !sameMultiset(second, want) {
		t.Fatalf("rows mismatch: first=%v second=%v want=%v", first, second, want)
	}

	// Workspace overlay must fall back to HashAggregate over merged rows.
	ws := table.NewWorkspace(nil)
	ov := ws.ViewFor("items", tbl)
	if _, _, _, err := ov.InsertRows([][]any{{"pop", int64(60)}}, nil); err != nil {
		t.Fatalf("stage insert: %v", err)
	}
	ovPlan := mustPlan(
		t,
		`from items | group {tag} (aggregate { n = count })`,
		fixedProvider{view: ov, base: tbl}, nil, nil,
	)
	if _, ok := ovPlan.(*IndexGroupCountOperator); !ok {
		t.Fatalf("expected *IndexGroupCountOperator wrapper, got %T", ovPlan)
	}
	gotOv := drainPlanRows(t, ovPlan)
	wantOv := [][]any{
		{"jazz", int64(3)},
		{"pop", int64(2)},
		{"rock", int64(1)},
	}
	if !sameMultiset(gotOv, wantOv) {
		t.Fatalf("overlay rows = %v, want %v", gotOv, wantOv)
	}

	// Nullable column must stay on HashAggregateOperator (B+Tree omits NULLs).
	nullableTbl := newIndexGroupTable(t, true)
	nullablePlan := mustPlan(
		t,
		`from items | group {tag} (aggregate { n = count })`,
		&MockTableProvider{tables: map[string]*table.Table{"items": nullableTbl}},
		nil, nil,
	)
	if _, ok := nullablePlan.(*HashAggregateOperator); !ok {
		t.Fatalf("nullable plan = %T, want *HashAggregateOperator", nullablePlan)
	}

	// Empty table returns zero groups cleanly.
	emptyTbl := newSeededTable(t,
		[]string{"tag"},
		[]table.ColumnMeta{{Name: "tag", TypeID: encoding.TypeVarchar}},
		nil,
	)
	registerIndex(t, emptyTbl, 0, "idx_tag")
	emptyPlan := mustPlan(
		t,
		`from items | group {tag} (aggregate { n = count })`,
		&MockTableProvider{tables: map[string]*table.Table{"items": emptyTbl}},
		nil, nil,
	)
	if rows := drainPlanRows(t, emptyPlan); len(rows) != 0 {
		t.Fatalf("empty table rows = %v, want none", rows)
	}
}

func TestIndexJoin_KeyCoveredRangeAndJoinCount(t *testing.T) {
	outer := newSeededTable(t,
		[]string{"k"},
		[]table.ColumnMeta{{Name: "k", TypeID: encoding.TypeInt, IsNullable: true}},
		[][]any{{int64(10)}, {int64(30)}, {nil}},
	)
	rows := make([][]any, 60)
	for i := range rows {
		rows[i] = []any{int64(i), "payload-" + string(rune('a'+i%26))}
	}
	rows = append(rows, []any{nil, "null-row"})
	inner := newSeededTable(t,
		[]string{"score", "note"},
		[]table.ColumnMeta{
			{Name: "score", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "note", TypeID: encoding.TypeVarchar},
		},
		rows,
	)
	registerIndex(t, inner, 0, "idx_score")

	// Direct key-covered range IndexJoin returning inner values (0 heap decodes).
	innerScan := NewTableScanOperator("inner", inner)
	innerScan.Project = []bool{true, false}
	rngJoin, err := NewRangeIndexJoinOperator(
		NewTableScanOperator("outer", outer),
		innerScan,
		"other", "idx_score",
		joinKey{outerIdx: 0, innerIdx: 0, outerType: prql.TypeInt, innerType: prql.TypeInt},
		token.TokenLt, nil, "inner", nil,
	)
	if err != nil {
		t.Fatalf("NewRangeIndexJoinOperator: %v", err)
	}
	if !rngJoin.keyCoveredRange {
		t.Fatal("expected keyCoveredRange=true for single-column projected range join")
	}
	// outer=10 matches 11..59 (49), outer=30 matches 31..59 (29), outer=nil matches 0 -> 78 rows.
	got := drainPlanRows(t, rngJoin)
	if len(got) != 78 {
		t.Fatalf("keyCoveredRange rows = %d, want 78", len(got))
	}
	if rngJoin.Counters().CandidatesDecoded != 0 {
		t.Fatalf("CandidatesDecoded = %d, want 0 on key-covered range", rngJoin.Counters().CandidatesDecoded)
	}
	for _, r := range got {
		if r[1] == nil || r[2] != nil {
			t.Fatalf("unexpected key-covered range tuple values: %v", r)
		}
	}

	// JoinCountOperator on range join, left join (with NULL unmatched outer), and cross join.
	cat := &MockTableProvider{tables: map[string]*table.Table{"a": outer, "b": inner}}
	rangeCountPlan := mustPlan(
		t,
		`from a | join b (k < b.score) | aggregate { n = count }`,
		cat, nil, nil,
	)
	if _, ok := rangeCountPlan.(*JoinCountOperator); !ok {
		t.Fatalf("range count plan = %T, want *JoinCountOperator", rangeCountPlan)
	}
	// Re-Init check.
	if r1 := drainPlanRows(t, rangeCountPlan); len(r1) != 1 || r1[0][0] != int64(78) {
		t.Fatalf("range count r1 = %v, want [[78]]", r1)
	}
	if r2 := drainPlanRows(t, rangeCountPlan); len(r2) != 1 || r2[0][0] != int64(78) {
		t.Fatalf("range count r2 = %v, want [[78]]", r2)
	}

	leftCountPlan := mustPlan(
		t,
		`from a | join side:left b (k == b.score) | aggregate { n = count }`,
		cat, nil, nil,
	)
	if _, ok := leftCountPlan.(*JoinCountOperator); !ok {
		t.Fatalf("left count plan = %T, want *JoinCountOperator", leftCountPlan)
	}
	// outer={10, 30, nil}: left join keeps nil (1 row) -> total 3.
	if r := drainPlanRows(t, leftCountPlan); len(r) != 1 || r[0][0] != int64(3) {
		t.Fatalf("left count = %v, want [[3]]", r)
	}

	crossPlan := mustPlan(
		t,
		`from a | join b true | aggregate { n = count }`,
		cat, nil, nil,
	)
	if _, ok := crossPlan.(*JoinCountOperator); !ok {
		t.Fatalf("cross count plan = %T, want *JoinCountOperator", crossPlan)
	}
	if r := drainPlanRows(t, crossPlan); len(r) != 1 || r[0][0] != int64(3*61) {
		t.Fatalf("cross count = %v, want [[%d]]", r, 3*61)
	}

	// Overlay fallback must include staged insert on JoinCountOperator.
	ws := table.NewWorkspace(nil)
	ovInner := ws.ViewFor("b", inner)
	if _, _, _, err := ovInner.InsertRows([][]any{{int64(99), "staged"}}, nil); err != nil {
		t.Fatalf("stage insert: %v", err)
	}
	ovJoin, err := NewRangeIndexJoinOperator(
		NewTableScanOperator("outer", outer),
		NewTableScanOperator("inner", ovInner),
		"other", "idx_score",
		joinKey{outerIdx: 0, innerIdx: 0, outerType: prql.TypeInt, innerType: prql.TypeInt},
		token.TokenLt, nil, "inner", nil,
	)
	if err != nil {
		t.Fatalf("ovJoin: %v", err)
	}
	ovCount := &JoinCountOperator{Names: []string{"n"}, indexJoin: ovJoin}
	if r := drainPlanRows(t, ovCount); len(r) != 1 || r[0][0] != int64(80) {
		t.Fatalf("overlay join count = %v, want [[80]]", r)
	}

	// ExplainPlan names both new operators cleanly.
	nonNullTbl := newIndexGroupTable(t, false)
	groupCat := &MockTableProvider{tables: map[string]*table.Table{"items": nonNullTbl}}
	exGroup, err := ExplainPlan(
		mustResolve(t, `from items | group {tag} (aggregate { n = count })`, groupCat, nil),
		groupCat, nil,
	)
	if err != nil || !strings.Contains(exGroup, "IndexGroupCount(items.idx_tag)") {
		t.Fatalf("ExplainPlan group = %q err=%v", exGroup, err)
	}
	exJoin, err := ExplainPlan(
		mustResolve(t, `from a | join b (k < b.score) | aggregate { n = count }`, cat, nil),
		cat, nil,
	)
	if err != nil || !strings.Contains(exJoin, "JoinCount (inner) on b.idx_score [range]") {
		t.Fatalf("ExplainPlan join count = %q err=%v", exJoin, err)
	}
}
