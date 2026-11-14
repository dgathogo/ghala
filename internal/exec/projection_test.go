package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// TestScanProjection pins the projection analysis: the set of base-table
// columns a pipeline reads, or nil when the projection cannot be proven safe.
func TestScanProjection(t *testing.T) {
	cat := newMockCatalog(t)
	schema := cat.tables["users"].Schema()

	cases := []struct {
		name  string
		query string
		want  []bool // nil means "decode every column"
	}{
		{
			name:  "no transforms decodes every column",
			query: `from users`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "filter passes the full frame through",
			query: `from users | filter age > 18`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "select narrows to the referenced columns",
			query: `from users | select { name }`,
			want:  []bool{false, true, false, false, false},
		},
		{
			name:  "select then take keeps the selected columns",
			query: `from users | select { name, id } | take 2`,
			want:  []bool{true, true, false, false, false},
		},
		{
			name:  "aggregate count reads no columns",
			query: `from users | aggregate { n = count }`,
			want:  []bool{false, false, false, false, false},
		},
		{
			name:  "aggregate count_distinct reads its column",
			query: `from users | aggregate { n = count_distinct name }`,
			want:  []bool{false, true, false, false, false},
		},
		{
			name:  "group keys are read and survive",
			query: `from users | group {status} (aggregate { n = count })`,
			want:  []bool{false, false, false, true, false},
		},
		{
			name:  "grouped window keeps the frame and appends",
			query: `from users | group {status} (derive { r = row_number })`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "derive passes the frame through and reads its input",
			query: `from users | derive { older = age + 1 }`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "derive then select narrows",
			query: `from users | derive { older = age + 1 } | select { older }`,
			want:  []bool{false, false, true, false, false},
		},
		{
			name:  "join marks the key and the surviving base columns",
			query: `from users | join orders (id == orders.user_id) | select { name }`,
			want:  []bool{true, true, false, false, false}, // id (key) and name
		},
		{
			name:  "join with no narrowing select keeps the whole base frame",
			query: `from users | join orders (id == orders.user_id)`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "join then select of an inner column reads only the key",
			query: `from users | join orders (id == orders.user_id) | select { orders.price }`,
			want:  []bool{true, false, false, false, false}, // id (key) only
		},
		{
			name:  "join residual on an outer column stays decoded",
			query: `from users | join orders (id == orders.user_id && orders.quantity > age) | select { name }`,
			want:  []bool{true, true, true, false, false}, // id (key), name (select), age (residual)
		},
		{
			name:  "relation literal has no scan",
			query: `from [{a = 1}] | select { a }`,
			want:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := mustResolve(t, tc.query, cat, nil)
			got := scanProjections(p, schema).base
			if !equalBoolSlices(got, tc.want) {
				t.Errorf("scanProjections base = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestScanProjectionsInner pins the projection each joined relation receives, so
// a wide inner table decodes only the columns the join condition, the later
// transforms, and the output frame read.
func TestScanProjectionsInner(t *testing.T) {
	cat := newMockCatalog(t)
	schema := cat.tables["users"].Schema()

	cases := []struct {
		name  string
		query string
		table string
		want  []bool // nil means "decode every column"
	}{
		{
			name:  "join key and selected inner column only",
			query: `from users | join orders (id == orders.user_id) | select { name, orders.price }`,
			table: "orders",
			want:  []bool{false, true, true, false}, // id, user_id, price, quantity
		},
		{
			name:  "un-narrowed join decodes every inner column",
			query: `from users | join orders (id == orders.user_id)`,
			table: "orders",
			want:  []bool{true, true, true, true},
		},
		{
			name:  "aggregate reads only the inner join key",
			query: `from users | join orders (id == orders.user_id) | aggregate { n = count }`,
			table: "orders",
			want:  []bool{false, true, false, false},
		},
		{
			name:  "residual conjunct on an inner column stays decoded",
			query: `from users | join orders (id == orders.user_id && orders.quantity > 0) | select { name }`,
			table: "orders",
			want:  []bool{false, true, false, true}, // user_id (key), quantity (residual)
		},
		{
			name:  "aliased join is keyed by the table name",
			query: `from users | join o=orders (id == o.user_id) | select { name, o.price }`,
			table: "orders",
			want:  []bool{false, true, true, false}, // id, user_id, price, quantity
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := mustResolve(t, tc.query, cat, nil)
			got := scanProjections(p, schema).innerProjection(tc.table)
			if !equalBoolSlices(got, tc.want) {
				t.Errorf("inner projection = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestScanProjectionsMultipleJoins pins that each joined relation gets its own
// projection in a pipeline with more than one join.
func TestScanProjectionsMultipleJoins(t *testing.T) {
	provider := &MockTableProvider{tables: map[string]*table.Table{
		"a": newSeededTable(t, []string{"id", "x"},
			[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}, {Name: "x", TypeID: encoding.TypeVarchar}},
			[][]any{{int64(1), "a1"}},
		),
		"b": newSeededTable(t, []string{"a_id", "y", "bpad"},
			[]table.ColumnMeta{
				{Name: "a_id", TypeID: encoding.TypeInt},
				{Name: "y", TypeID: encoding.TypeVarchar},
				{Name: "bpad", TypeID: encoding.TypeVarchar},
			},
			[][]any{{int64(1), "b1", "bp"}},
		),
		"c": newSeededTable(t, []string{"a_id", "z", "cpad"},
			[]table.ColumnMeta{
				{Name: "a_id", TypeID: encoding.TypeInt},
				{Name: "z", TypeID: encoding.TypeVarchar},
				{Name: "cpad", TypeID: encoding.TypeVarchar},
			},
			[][]any{{int64(1), "c1", "cp"}},
		),
	}}
	p := mustResolve(t,
		`from a | join b (id == b.a_id) | join c (id == c.a_id) | select { x, b.y, c.z }`,
		provider, nil)

	pp := scanProjections(p, provider.tables["a"].Schema())
	if want := []bool{true, true}; !equalBoolSlices(pp.base, want) {
		t.Errorf("base projection = %v, want %v", pp.base, want)
	}
	if want := []bool{true, true, false}; !equalBoolSlices(pp.innerProjection("b"), want) {
		t.Errorf("b projection = %v, want %v", pp.innerProjection("b"), want)
	}
	if want := []bool{true, true, false}; !equalBoolSlices(pp.innerProjection("c"), want) {
		t.Errorf("c projection = %v, want %v", pp.innerProjection("c"), want)
	}
}

// TestJoinPushesInnerProjection pins the planner wiring: the projection the
// analysis computes for a joined relation is installed on that relation's scan,
// whichever join operator is chosen.
func TestJoinPushesInnerProjection(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | join orders (id == orders.user_id) | select { name, orders.price }`,
		cat,
		nil,
		nil,
	)

	base, inner := joinScans(t, plan)
	if base == nil || inner == nil {
		t.Fatal("plan has no join with table scans on both sides")
	}
	if want := []bool{true, true, false, false, false}; !equalBoolSlices(base.Project, want) {
		t.Errorf("base scan projection = %v, want %v", base.Project, want)
	}
	if want := []bool{false, true, true, false}; !equalBoolSlices(inner.Project, want) {
		t.Errorf("inner scan projection = %v, want %v", inner.Project, want)
	}
}

// joinScans returns the base and inner table scans of the first join found in
// op's operator tree, or nil scans when the tree holds no such join.
func joinScans(t *testing.T, op Operator) (base, inner *TableScanOperator) {
	t.Helper()
	switch o := op.(type) {
	case *ProjectOperator:
		return joinScans(t, o.Child)
	case *FilterOperator:
		return joinScans(t, o.Child)
	case *HashJoinOperator:
		b, _ := o.Outer.(*TableScanOperator)
		i, _ := o.Inner.(*TableScanOperator)
		return b, i
	case *IndexJoinOperator:
		b, _ := o.Outer.(*TableScanOperator)
		return b, o.Inner
	case *NestedLoopJoinOperator:
		b, _ := o.Outer.(*TableScanOperator)
		i, _ := o.Inner.(*TableScanOperator)
		return b, i
	default:
		return nil, nil
	}
}

func equalBoolSlices(a, b []bool) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestProjectionPreservesResults runs queries whose plans carry a projection and
// checks the results are exactly what a full scan would produce: a column the
// projection wrongly nil'd would surface as a wrong value.
func TestProjectionPreservesResults(t *testing.T) {
	cat := newMockCatalog(t)
	ctx := context.Background()

	cases := []struct {
		name  string
		query string
		want  [][]any
	}{
		{
			name:  "select one column",
			query: `from users | select { name } | sort { name }`,
			want:  [][]any{{"Alice"}, {"Bob"}, {"Charlie"}, {"Diana"}},
		},
		{
			name:  "filter then select",
			query: `from users | filter age > 18 | select { name } | sort { name }`,
			want:  [][]any{{"Alice"}, {"Charlie"}, {"Diana"}},
		},
		{
			name:  "select then take",
			query: `from users | select { id, name } | sort { id } | take 2`,
			want:  [][]any{{int64(1), "Alice"}, {int64(2), "Bob"}},
		},
		{
			name:  "count",
			query: `from users | aggregate { n = count }`,
			want:  [][]any{{int64(4)}},
		},
		{
			name:  "count_distinct",
			query: `from users | aggregate { n = count_distinct status }`,
			want:  [][]any{{int64(2)}},
		},
		{
			name:  "group count",
			query: `from users | group {status} (aggregate { n = count }) | sort { status }`,
			want:  [][]any{{"active", int64(3)}, {"inactive", int64(1)}},
		},
		{
			name:  "derive then select",
			query: `from users | derive { older = age + 1 } | select { older } | sort { older }`,
			want:  [][]any{{int64(18)}, {int64(26)}, {int64(31)}, {int64(41)}},
		},
		{
			name:  "join then select",
			query: `from users | join orders (id == orders.user_id) | select { name, orders.price } | sort { name }`,
			want:  [][]any{{"Alice", 25.5}, {"Bob", 10.0}, {"Charlie", 50.0}},
		},
		{
			name:  "join then aggregate",
			query: `from users | join orders (id == orders.user_id) | aggregate { n = count }`,
			want:  [][]any{{int64(3)}},
		},
		{
			name:  "join with a residual on an inner column",
			query: `from users | join orders (id == orders.user_id && orders.quantity > 2) | select { name } | sort { name }`,
			want:  [][]any{{"Bob"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := mustPlan(t, tc.query, cat, nil, nil)
			if err := plan.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer func() { _ = plan.Close() }()

			var got [][]any
			for {
				tup, err := plan.Next(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("Next: %v", err)
				}
				got = append(got, tup.Values)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("rows = %d, want %d: %v", len(got), len(tc.want), got)
			}
			for i := range got {
				if len(got[i]) != len(tc.want[i]) {
					t.Fatalf("row %d width = %d, want %d", i, len(got[i]), len(tc.want[i]))
				}
				for j := range got[i] {
					if got[i][j] != tc.want[i][j] {
						t.Errorf("row %d col %d = %v, want %v", i, j, got[i][j], tc.want[i][j])
					}
				}
			}
		})
	}
}
