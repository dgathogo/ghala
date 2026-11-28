package exec

import (
	"context"
	"io"
	"math"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// stubOperator is an Operator estimateRows does not model, so a cost decision
// over it falls back to the safe strategy.
type stubOperator struct{ schema []string }

func (s stubOperator) Init(context.Context) error           { return nil }
func (s stubOperator) Next(context.Context) (*Tuple, error) { return nil, io.EOF }
func (s stubOperator) Close() error                         { return nil }
func (s stubOperator) Schema() []string                     { return s.schema }

// TestJoinStrategyString pins the strategy names used in labels and failures.
func TestJoinStrategyString(t *testing.T) {
	cases := []struct {
		s    joinStrategy
		want string
	}{
		{joinStrategyNested, "nested"},
		{joinStrategyHash, "hash"},
		{joinStrategyIndex, "index"},
	}
	for _, tc := range cases {
		if got := tc.s.String(); got != tc.want {
			t.Errorf("joinStrategy(%d).String() = %q, want %q", tc.s, got, tc.want)
		}
	}
}

// TestChooseJoinStrategyUnknownEstimate pins the safe fallback: an input with no
// row estimate returns the nested loop, never an index probe priced from a guess.
func TestChooseJoinStrategyUnknownEstimate(t *testing.T) {
	outer := stubOperator{schema: []string{"id"}}
	inner := stubOperator{schema: []string{"k"}}
	if got := chooseJoinStrategy(outer, inner, 1, true, true, false); got != joinStrategyNested {
		t.Errorf("chooseJoinStrategy = %s, want nested", got)
	}
}

// TestJoinCostLabelUnknownEstimate pins that a join label omits the cost when the
// inputs' cardinalities are unknown, and for a non-join operator.
func TestJoinCostLabelUnknownEstimate(t *testing.T) {
	keys := []joinKey{{outerIdx: 0, innerIdx: 0, outerType: prql.TypeInt, innerType: prql.TypeInt}}
	op, err := NewHashJoinOperator(
		stubOperator{schema: []string{"id"}},
		stubOperator{schema: []string{"k"}},
		"k", keys, nil, "inner", nil,
	)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	if got := joinCostLabel(op); got != "" {
		t.Errorf("joinCostLabel = %q, want empty for an unknown estimate", got)
	}
	if got := joinCostLabel(stubOperator{}); got != "" {
		t.Errorf("joinCostLabel(non-join) = %q, want empty", got)
	}
}

// TestEstimateJoinCosts pins the three strategy costs for a table of shapes: the
// index probe is one descent per outer row plus its matches, the hash build is
// both inputs plus the output, and the nested loop is the full product.
func TestEstimateJoinCosts(t *testing.T) {
	cases := []struct {
		name                 string
		outerRows, innerRows int
		keys                 int
		hasIndex             bool
		wantProbe            float64
		wantBuild            float64
		wantNested           float64
	}{
		{
			"selective outer, indexed inner",
			128, 2048, 1, true,
			128 * (math.Log2(2048) + 1),
			2048 + 128 + 128,
			128 * 2048,
		},
		{
			"large outer, small indexed inner",
			2048, 128, 1, true,
			2048 * (math.Log2(128) + 1),
			128 + 2048 + 2048,
			2048 * 128,
		},
		{
			"no index",
			4, 3, 1, false,
			math.Inf(1),
			3 + 4 + 4,
			4 * 3,
		},
		{
			"compound key",
			128, 2048, 2, true,
			128 * (math.Log2(2048) + 2),
			2*2048 + 2*128 + 128,
			128 * 2048,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := estimateJoinCosts(tc.outerRows, tc.innerRows, tc.keys, tc.hasIndex)
			if got.probe != tc.wantProbe {
				t.Errorf("probe = %v, want %v", got.probe, tc.wantProbe)
			}
			if got.build != tc.wantBuild {
				t.Errorf("build = %v, want %v", got.build, tc.wantBuild)
			}
			if got.nested != tc.wantNested {
				t.Errorf("nested = %v, want %v", got.nested, tc.wantNested)
			}
		})
	}
}

// TestJoinCostChoosesCheapest pins that the chooser returns the least-cost
// available strategy, preferring the safer one on a tie.
func TestJoinCostChoosesCheapest(t *testing.T) {
	cases := []struct {
		name                 string
		outerRows, innerRows int
		keys                 int
		hasIndex             bool
		hasHash              bool
		hasNested            bool
		want                 joinStrategy
	}{
		{"selective outer probes the index", 128, 2048, 1, true, true, false, joinStrategyIndex},
		{"large outer hashes the small inner", 2048, 128, 1, true, true, false, joinStrategyHash},
		{"no index hashes", 4, 3, 1, false, true, false, joinStrategyHash},
		{"range with a small outer probes", 128, 2048, 1, true, false, true, joinStrategyIndex},
		{"range with no index nests", 4, 3, 1, false, false, true, joinStrategyNested},
		{"cross nests", 64, 256, 0, false, false, true, joinStrategyNested},
		{"tie keeps the safer nested loop", 2, 2, 1, false, true, true, joinStrategyNested},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			costs := estimateJoinCosts(tc.outerRows, tc.innerRows, tc.keys, tc.hasIndex)
			got := costs.cheapest(tc.hasHash, tc.hasIndex, tc.hasNested)
			if got != tc.want {
				t.Errorf("cheapest = %s, want %s (costs %+v)", got, tc.want, costs)
			}
			// The chosen strategy must be the least-cost available one.
			wantCost := math.Inf(1)
			if tc.hasNested {
				wantCost = costs.nested
			}
			if tc.hasHash {
				wantCost = math.Min(wantCost, costs.build)
			}
			if tc.hasIndex {
				wantCost = math.Min(wantCost, costs.probe)
			}
			if gotCost := costs.cost(got); gotCost != wantCost {
				t.Errorf("chosen %s costs %v, want the minimum %v", got, gotCost, wantCost)
			}
		})
	}
}

// joinShapeTables builds an outer and an inner single-column int table of the
// given row counts, optionally indexing the inner key, so a cost decision can be
// exercised at a chosen cardinality.
func joinShapeTables(tb testing.TB, outerRows, innerRows int, indexInner bool) (*table.Table, *table.Table) {
	tb.Helper()
	outerData := make([][]any, outerRows)
	for i := range outerData {
		outerData[i] = []any{int64(i)}
	}
	innerData := make([][]any, innerRows)
	for i := range innerData {
		innerData[i] = []any{int64(i)}
	}
	outer := newSeededTable(tb,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
		outerData,
	)
	inner := newSeededTable(tb,
		[]string{"user_id"},
		[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
		innerData,
	)
	if indexInner {
		registerIndex(tb, inner, 0, "idx_inner")
	}
	return outer, inner
}

// joinShapeOn is the join condition over a one-column outer: `id == user_id`, the
// range `id < user_id`, or the cross join's `true`.
func joinShapeOn(kind string) prql.Expr {
	switch kind {
	case "cross":
		return &prql.Literal{Value: true}
	case "range":
		return &prql.Binary{
			Op:    token.TokenLt,
			Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.ColumnRef{Index: 1, Name: "user_id", Type: prql.TypeInt},
		}
	default:
		return &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.ColumnRef{Index: 1, Name: "user_id", Type: prql.TypeInt},
		}
	}
}

// joinOperatorKind names the strategy a built join operator implements, so a
// selection test can assert the chosen operator type.
func joinOperatorKind(op Operator) string {
	switch o := op.(type) {
	case *IndexJoinOperator:
		return "index"
	case *HashJoinOperator:
		return "hash"
	case *NestedLoopJoinOperator:
		if o.On == nil {
			return "cross"
		}
		return "nested"
	default:
		return "other"
	}
}

// TestJoinStrategySelection is the selection table (T4.2): for a table of
// (outerRows, innerRows, keys, indexes, side) it asserts the operator the
// dispatcher chooses, pinning the rule where the heuristics live.
func TestJoinStrategySelection(t *testing.T) {
	cases := []struct {
		name                 string
		outerRows, innerRows int
		indexInner           bool
		kind                 string
		side                 string
		want                 string
	}{
		{"selective outer probes the index", 128, 2048, true, "equi", "inner", "index"},
		{"large outer hashes the small inner", 2048, 128, true, "equi", "inner", "hash"},
		{"no index hashes", 4, 3, false, "equi", "inner", "hash"},
		{"left join probes the index", 128, 2048, true, "equi", "left", "index"},
		{"right join hashes", 128, 2048, true, "equi", "right", "hash"},
		{"full join hashes", 128, 2048, true, "equi", "full", "hash"},
		{"range with a small outer probes", 128, 2048, true, "range", "inner", "index"},
		{"range with a large outer nests", 3, 20, true, "range", "inner", "nested"},
		{"range with no index nests", 4, 3, false, "range", "inner", "nested"},
		{"cross nests", 64, 256, false, "cross", "inner", "cross"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outer, inner := joinShapeTables(t, tc.outerRows, tc.innerRows, tc.indexInner)
			op, err := buildJoinOperator(
				NewTableScanOperator("outer", outer),
				NewTableScanOperator("inner", inner),
				"inner", joinShapeOn(tc.kind), tc.side, nil,
			)
			if err != nil {
				t.Fatalf("build join: %v", err)
			}
			if got := joinOperatorKind(op); got != tc.want {
				t.Errorf("chosen %s, want %s", got, tc.want)
			}
		})
	}
}

// TestJoinStrategyFilteredOuterProbesIndex pins T5.2's gate: a selective filter
// over a large outer, joined to a large indexed inner, must choose the index
// probe. The filter's estimate (one row for a unique-index equality) is what
// makes the probe cheapest; the unsharpened bound — the outer's full row count —
// would hash instead.
func TestJoinStrategyFilteredOuterProbesIndex(t *testing.T) {
	outer := filterFixture(t, 1000, 1000, "unique")
	innerRows := make([][]any, 2000)
	for i := range innerRows {
		innerRows[i] = []any{int64(i)}
	}
	inner := newSeededTable(t,
		[]string{"user_id"},
		[]table.ColumnMeta{{Name: "user_id", TypeID: encoding.TypeInt}},
		innerRows,
	)
	registerIndex(t, inner, 0, "idx_user")

	// The frame is [outer.k, outer.v, inner.user_id]: the outer is two columns
	// wide, so the inner key sits at index 2.
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "user_id", Type: prql.TypeInt},
	}

	filteredOuter := NewFilterOperator(
		NewTableScanOperator("outer", outer), eqLit(0, "k", int64(5)), nil,
	)
	op, err := buildJoinOperator(
		filteredOuter, NewTableScanOperator("inner", inner), "inner", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if got := joinOperatorKind(op); got != "index" {
		t.Errorf("filtered outer chose %s, want index", got)
	}

	// Without the filter the outer's bound is its full row count, so the hash
	// build is cheaper and the index probe is not chosen.
	plain, err := buildJoinOperator(
		NewTableScanOperator("outer", outer), NewTableScanOperator("inner", inner),
		"inner", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if got := joinOperatorKind(plain); got != "hash" {
		t.Errorf("unfiltered outer chose %s, want hash", got)
	}
}

// TestJoinLabelShowsCost pins that a join's label carries the chosen strategy's
// estimated cost, so `explain` and `explain analyze` agree on why it was chosen.
func TestJoinLabelShowsCost(t *testing.T) {
	outer, inner := joinShapeTables(t, 128, 2048, true)
	op, err := buildJoinOperator(
		NewTableScanOperator("outer", outer),
		NewTableScanOperator("inner", inner),
		"inner", joinShapeOn("equi"), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	// The index probe costs 128 × (log₂ 2048 + 1) = 1536.
	if got, want := describeOperator(op), "IndexJoin (inner) on inner.idx_inner [cost=1536]"; got != want {
		t.Errorf("describeOperator = %q, want %q", got, want)
	}
}

// TestBuildJoinOperator_LowCardinalityIndexPrefersHash pins that a non-unique
// inner index with very low cardinality (many matching rows per outer probe)
// prices the probe's per-candidate heap decodes above a hash build, choosing
// HashJoin instead of IndexJoin.
func TestBuildJoinOperator_LowCardinalityIndexPrefersHash(t *testing.T) {
	outer := filterFixture(t, 128, 128, "")
	lowCardInner := filterFixture(t, 2048, 2, "nonunique")
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "inner.k", Type: prql.TypeInt},
	}
	op, err := buildJoinOperator(
		NewTableScanOperator("outer", outer),
		NewTableScanOperator("inner", lowCardInner),
		"inner", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if got := joinOperatorKind(op); got != "hash" {
		t.Errorf("low-cardinality inner index chose %s, want hash", got)
	}
}
