package exec

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// hashJoinFixture builds a users/orders pair where order 9 has no matching user
// and user 2 has no matching order, so every join side has an unmatched row. The
// condition is a single equality between an outer and an inner column.
func hashJoinFixture(t *testing.T) (*table.Table, *table.Table, prql.Expr) {
	t.Helper()
	users := table.NewVirtualTable(
		[]string{"id", "name"},
		[][]any{
			{int64(1), "Alice"},
			{int64(2), "Bob"},
		},
	)
	orders := table.NewVirtualTable(
		[]string{"user_id", "item"},
		[][]any{
			{int64(1), "book"},
			{int64(9), "orphan"},
		},
	)
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
	}
	return users, orders, on
}

// Contract: the planner builds a hash join for an equi-join between an outer and
// an inner column. A non-equi condition keeps the nested-loop join.
func TestBuildJoinOperator_EquiJoinUsesHashJoin(t *testing.T) {
	users, orders, on := hashJoinFixture(t)
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*HashJoinOperator); !ok {
		t.Fatalf("equi-join built %T, want *HashJoinOperator", op)
	}

	// A range condition cannot use a hash table.
	nonEqui := &prql.Binary{
		Op:    token.TokenGt,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
	}
	op, err = buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", nonEqui, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*NestedLoopJoinOperator); !ok {
		t.Fatalf("non-equi join built %T, want *NestedLoopJoinOperator", op)
	}
}

// Contract: the hash join returns the same rows as the nested-loop join for
// every join side. The comparison is order-insensitive: neither join promises an
// order without a sort.
func TestHashJoin_MatchesNestedLoop(t *testing.T) {
	for _, side := range []string{"inner", "left", "right", "full"} {
		t.Run(side, func(t *testing.T) {
			users, orders, on := hashJoinFixture(t)
			nested, err := NewNestedLoopJoinOperator(
				NewTableScanOperator("users", users),
				NewTableScanOperator("orders", orders),
				"orders", on, side, nil,
			)
			if err != nil {
				t.Fatalf("nested join: %v", err)
			}
			want := collectJoin(t, nested)

			users2, orders2, on2 := hashJoinFixture(t)
			hash, err := NewHashJoinOperator(
				NewTableScanOperator("users", users2),
				NewTableScanOperator("orders", orders2),
				"orders", on2,
				&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
				&prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
				side, nil,
			)
			if err != nil {
				t.Fatalf("hash join: %v", err)
			}
			got := collectJoin(t, hash)

			if len(got) != len(want) {
				t.Fatalf("%s: hash join returned %d rows, nested loop %d: %v vs %v",
					side, len(got), len(want), got, want)
			}
			seen := make(map[string]int, len(want))
			for _, r := range want {
				seen[renderRow(r)]++
			}
			for _, r := range got {
				k := renderRow(r)
				if seen[k] == 0 {
					t.Fatalf("%s: hash join produced %v, not in the nested-loop result", side, r)
				}
				seen[k]--
			}
		})
	}
}

// Contract: a NULL key never matches, on either side. SQL equality with NULL is
// unknown, so a NULL outer key finds no inner row and a NULL inner key is never
// inserted into the hash table.
func TestHashJoin_NullKeysDoNotMatch(t *testing.T) {
	users := table.NewVirtualTable(
		[]string{"id", "name"},
		[][]any{
			{int64(1), "Alice"},
			{nil, "Ghost"},
		},
	)
	orders := table.NewVirtualTable(
		[]string{"user_id", "item"},
		[][]any{
			{int64(1), "book"},
			{nil, "orphan"},
		},
	)
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
	}
	op, err := NewHashJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on,
		&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		&prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
		"inner", nil,
	)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	rows := collectJoin(t, op)
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][3] != "book" {
		t.Fatalf("expected only the 1/book pair, got %v", rows)
	}
}

// Contract: the hash join probes the table once per outer row instead of once
// per outer×inner pair. A counting inner operator records how many times the
// join asks for an inner row; the hash join asks once per inner row in Init and
// never again.
func TestHashJoin_ProbesInnerOnce(t *testing.T) {
	users, orders, on := hashJoinFixture(t)
	inner := &countingOperator{Operator: NewTableScanOperator("orders", orders)}
	op, err := NewHashJoinOperator(
		NewTableScanOperator("users", users),
		inner,
		"orders", on,
		&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		&prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
		"inner", nil,
	)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	_ = collectJoin(t, op)
	// 2 inner rows plus the EOF probe.
	if inner.nexts != 3 {
		t.Fatalf("inner operator advanced %d times, want 3 (2 rows + EOF)", inner.nexts)
	}
}

// countingOperator counts Next calls on the wrapped operator.
type countingOperator struct {
	Operator
	nexts int
}

func (c *countingOperator) Next(ctx context.Context) (*Tuple, error) {
	c.nexts++
	return c.Operator.Next(ctx)
}

// renderRow renders a row's values as a stable string for set comparison.
func renderRow(vals []any) string {
	return fmt.Sprint(vals)
}

// Contract: join keys are canonical, so values that compare equal key equal. An
// int and an integral float share a key, matching CompareValues; a fractional
// float, a string, and a bool never collide.
func TestAppendJoinKey(t *testing.T) {
	key := func(v any) []byte { return appendJoinKey(nil, v) }

	equal := []struct {
		name string
		a, b any
	}{
		{"int64 and integral float64", int64(1), float64(1)},
		{"int and integral float32", 2, float32(2)},
		{"int32 and int64", int32(3), int64(3)},
		{"negative int and float", int64(-4), float64(-4)},
		{"equal strings", "abc", "abc"},
		{"equal bools", true, true},
	}
	for _, tc := range equal {
		t.Run("equal/"+tc.name, func(t *testing.T) {
			if !bytes.Equal(key(tc.a), key(tc.b)) {
				t.Errorf("keys differ for %v (%T) and %v (%T)", tc.a, tc.a, tc.b, tc.b)
			}
		})
	}

	distinct := []struct {
		name string
		a, b any
	}{
		{"int vs fractional float", int64(1), float64(1.5)},
		{"float vs int", float64(2.5), int64(2)},
		{"int vs string", int64(1), "1"},
		{"int vs bool", int64(1), true},
		{"float beyond int64 range vs int", float64(1e19), int64(1)},
	}
	for _, tc := range distinct {
		t.Run("distinct/"+tc.name, func(t *testing.T) {
			if bytes.Equal(key(tc.a), key(tc.b)) {
				t.Errorf("keys collide for %v (%T) and %v (%T)", tc.a, tc.a, tc.b, tc.b)
			}
		})
	}
}

// Contract: integralKey collapses an integer-valued float within int64 range and
// refuses a fractional value or one outside the range.
func TestIntegralKey(t *testing.T) {
	cases := []struct {
		f    float64
		want int64
		ok   bool
	}{
		{0, 0, true},
		{-3, -3, true},
		{float64(int64(1) << 62), int64(1) << 62, true},
		{1.5, 0, false},
		{1e19, 0, false},
		{-1e19, 0, false},
	}
	for _, tc := range cases {
		got, ok := integralKey(tc.f)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("integralKey(%v) = (%d, %v), want (%d, %v)", tc.f, got, ok, tc.want, tc.ok)
		}
	}
}

// Contract: equiJoinKeys recognizes a single equality that crosses one outer and
// one inner column, and refuses anything else — a non-equality, an operand that
// is not a scalar column, both columns on one side, or an out-of-range index.
func TestEquiJoinKeys(t *testing.T) {
	const outerWidth, innerWidth = 2, 2
	ref := func(idx int) *prql.ColumnRef { return &prql.ColumnRef{Index: idx, Name: "c"} }
	eq := func(l, r prql.Expr) prql.Expr {
		return &prql.Binary{Op: token.TokenEq, Left: l, Right: r}
	}

	t.Run("outer left, inner right", func(t *testing.T) {
		o, i, ok := equiJoinKeys(eq(ref(0), ref(2)), outerWidth, innerWidth)
		if !ok || o.Index != 0 || i.Index != 2 {
			t.Fatalf("= %v, %v, %v; want outer 0 and inner 2", o, i, ok)
		}
	})
	t.Run("inner left, outer right swaps sides", func(t *testing.T) {
		o, i, ok := equiJoinKeys(eq(ref(3), ref(1)), outerWidth, innerWidth)
		if !ok || o.Index != 1 || i.Index != 3 {
			t.Fatalf("= %v, %v, %v; want outer 1 and inner 3", o, i, ok)
		}
	})
	t.Run("both outer", func(t *testing.T) {
		if _, _, ok := equiJoinKeys(eq(ref(0), ref(1)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("both inner", func(t *testing.T) {
		if _, _, ok := equiJoinKeys(eq(ref(2), ref(3)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("non-equality", func(t *testing.T) {
		expr := &prql.Binary{Op: token.TokenLt, Left: ref(0), Right: ref(2)}
		if _, _, ok := equiJoinKeys(expr, outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("non-column operand", func(t *testing.T) {
		lit := &prql.Literal{Value: int64(1)}
		if _, _, ok := equiJoinKeys(eq(lit, ref(2)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("composite path operand", func(t *testing.T) {
		path := &prql.ColumnRef{Index: 0, Path: []int{1}, Name: "c"}
		if _, _, ok := equiJoinKeys(eq(path, ref(2)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("out-of-range inner index", func(t *testing.T) {
		if _, _, ok := equiJoinKeys(eq(ref(0), ref(9)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
}

// Contract: the constructor refuses a missing side, condition, or key, an
// unsupported side, and a key that does not name a column on its side.
func TestNewHashJoinOperator_Validation(t *testing.T) {
	scan := func() Operator {
		return NewTableScanOperator("users",
			table.NewVirtualTable([]string{"id"}, [][]any{{int64(1)}}))
	}
	key := func(idx int) *prql.ColumnRef { return &prql.ColumnRef{Index: idx, Name: "id"} }
	on := &prql.Binary{Op: token.TokenEq, Left: key(0), Right: key(1)}

	cases := []struct {
		name  string
		build func() (*HashJoinOperator, error)
	}{
		{"nil outer", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(nil, scan(), "orders", on, key(0), key(1), "inner", nil)
		}},
		{"nil inner", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), nil, "orders", on, key(0), key(1), "inner", nil)
		}},
		{"nil condition", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", nil, key(0), key(1), "inner", nil)
		}},
		{"nil outer key", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", on, nil, key(1), "inner", nil)
		}},
		{"nil inner key", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", on, key(0), nil, "inner", nil)
		}},
		{"unsupported side", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", on, key(0), key(1), "sideways", nil)
		}},
		{"outer key out of range", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", on, key(5), key(1), "inner", nil)
		}},
		{"inner key out of range", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", on, key(0), key(9), "inner", nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.build(); err == nil {
				t.Fatal("err = nil, want an error")
			}
		})
	}
}

// Contract: a numeric join key matches across an integer and a float column,
// since the key encoding collapses an integral float to the integer it equals —
// the same equality the nested-loop join applies.
func TestHashJoin_MatchesNestedLoop_NumericCoercion(t *testing.T) {
	fixture := func() (*table.Table, *table.Table, prql.Expr) {
		users := table.NewVirtualTable(
			[]string{"id", "name"},
			[][]any{{int64(1), "Alice"}, {int64(2), "Bob"}},
		)
		orders := table.NewVirtualTable(
			[]string{"user_id", "item"},
			[][]any{{float64(1), "book"}, {float64(9), "orphan"}},
		)
		on := &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeFloat},
		}
		return users, orders, on
	}

	users, orders, on := fixture()
	nested, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("nested join: %v", err)
	}
	want := collectJoin(t, nested)

	users2, orders2, on2 := fixture()
	hash, err := NewHashJoinOperator(
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on2,
		&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		&prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeFloat},
		"inner", nil,
	)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	got := collectJoin(t, hash)

	if len(got) != len(want) {
		t.Fatalf("hash join returned %d rows, nested loop %d: %v vs %v", len(got), len(want), got, want)
	}
	for i := range want {
		if renderRow(got[i]) != renderRow(want[i]) {
			t.Fatalf("row %d = %v, want %v", i, got[i], want[i])
		}
	}
}
