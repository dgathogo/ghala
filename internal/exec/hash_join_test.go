package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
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

// hashJoinFrom builds a hash join for an already-resolved condition, deriving its
// keys and residual the way the planner does.
func hashJoinFrom(
	t *testing.T,
	outer, inner Operator,
	innerTable string,
	on prql.Expr,
	side string,
) *HashJoinOperator {
	t.Helper()
	keys, residual, ok := equiJoinKeys(on, len(outer.Schema()), len(inner.Schema()))
	if !ok {
		t.Fatalf("condition is not hashable: %v", on)
	}
	op, err := NewHashJoinOperator(outer, inner, innerTable, keys, residual, side, nil)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	return op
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

// Contract: a compound condition hashes on its cross-side equality conjuncts and
// keeps the rest as residual; a disjunction is not hashable.
func TestBuildJoinOperator_CompoundUsesHashJoin(t *testing.T) {
	users, orders, on := hashJoinFixture(t)
	// (id == orders.user_id) && (name == orders.item)
	compound := &prql.Binary{
		Op:   token.TokenAnd,
		Left: on,
		Right: &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 3, Name: "orders.item", Type: prql.TypeText},
			Right: &prql.Literal{Value: "A", Type: prql.TypeText},
		},
	}
	op, err := buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", compound, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	hash, ok := op.(*HashJoinOperator)
	if !ok {
		t.Fatalf("compound equi-join built %T, want *HashJoinOperator", op)
	}
	if len(hash.keys) != 1 || hash.residual == nil {
		t.Fatalf("keys = %v, residual = %v; want one key and a residual", hash.keys, hash.residual)
	}

	// A disjunction has no cross-side equality to hash on.
	disjunction := &prql.Binary{Op: token.TokenOr, Left: on, Right: on}
	op, err = buildJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", disjunction, "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	if _, ok := op.(*NestedLoopJoinOperator); !ok {
		t.Fatalf("disjunction built %T, want *NestedLoopJoinOperator", op)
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
			hash := hashJoinFrom(t,
				NewTableScanOperator("users", users2),
				NewTableScanOperator("orders", orders2),
				"orders", on2, side,
			)
			got := collectJoin(t, hash)

			assertSameJoin(t, side, got, want)
		})
	}
}

// assertSameJoin compares two join results as multisets of rendered rows.
func assertSameJoin(t *testing.T, label string, got, want [][]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: hash join returned %d rows, nested loop %d: %v vs %v",
			label, len(got), len(want), got, want)
	}
	seen := make(map[string]int, len(want))
	for _, r := range want {
		seen[renderRow(r)]++
	}
	for _, r := range got {
		k := renderRow(r)
		if seen[k] == 0 {
			t.Fatalf("%s: hash join produced %v, not in the nested-loop result", label, r)
		}
		seen[k]--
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
	op := hashJoinFrom(t,
		NewTableScanOperator("users", users),
		NewTableScanOperator("orders", orders),
		"orders", on, "inner",
	)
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
	op := hashJoinFrom(t,
		NewTableScanOperator("users", users),
		inner,
		"orders", on, "inner",
	)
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

// Contract: group keys are canonical, so values that compare equal key equal. An
// int and an integral float share a key, matching CompareValues; a fractional
// float, a string, and a bool never collide.
func TestAppendGroupKeyNumericEquality(t *testing.T) {
	key := func(v any) []byte { return appendGroupKey(nil, v) }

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

// Contract: a multi-column key is the unambiguous concatenation of its columns'
// encodings, so a boundary shift between columns does not collide.
func TestAppendJoinKeys(t *testing.T) {
	keys := []joinKey{{outerIdx: 0, innerIdx: 0}, {outerIdx: 1, innerIdx: 1}}
	op := &HashJoinOperator{keys: keys}

	encode := func(a, b any) ([]byte, bool) {
		buf, ok, err := op.appendJoinKeys(nil, &Tuple{Values: []any{a, b}}, false)
		if err != nil {
			t.Fatalf("appendJoinKeys: %v", err)
		}
		return buf, ok
	}

	ab, ok := encode(int64(1), "x")
	if !ok {
		t.Fatal("non-null values reported a NULL key")
	}
	// A different split of the same-looking pieces must not collide.
	if other, _ := encode(int64(1), "xy"); bytes.Equal(ab, other) {
		t.Error("(1, x) and (1, xy) collided")
	}

	if _, ok := encode(int64(1), nil); ok {
		t.Error("a NULL column reported a usable key")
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

// Contract: equiJoinKeys splits a condition into its cross-side equality keys and
// the residual conjuncts. It accepts any conjunction of comparisons, refuses
// conditions with no cross-side equality (both sides on one relation, a
// non-equality, a non-column operand, a composite path, an out-of-range index),
// and never hashes a disjunction.
func TestEquiJoinKeys(t *testing.T) {
	const outerWidth, innerWidth = 2, 2
	ref := func(idx int) *prql.ColumnRef { return &prql.ColumnRef{Index: idx, Name: "c"} }
	eq := func(l, r prql.Expr) prql.Expr {
		return &prql.Binary{Op: token.TokenEq, Left: l, Right: r}
	}
	and := func(l, r prql.Expr) prql.Expr {
		return &prql.Binary{Op: token.TokenAnd, Left: l, Right: r}
	}

	t.Run("outer left, inner right", func(t *testing.T) {
		keys, residual, ok := equiJoinKeys(eq(ref(0), ref(2)), outerWidth, innerWidth)
		if !ok || residual != nil || len(keys) != 1 || keys[0] != (joinKey{outerIdx: 0, innerIdx: 0}) {
			t.Fatalf("= %v, %v, %v; want one key {0 0} and no residual", keys, residual, ok)
		}
	})
	t.Run("captures the resolved column types", func(t *testing.T) {
		typed := func(idx int, typ prql.Type) *prql.ColumnRef {
			return &prql.ColumnRef{Index: idx, Name: "c", Type: typ}
		}
		keys, _, ok := equiJoinKeys(eq(typed(0, prql.TypeText), typed(2, prql.TypeInt)), outerWidth, innerWidth)
		if !ok || len(keys) != 1 {
			t.Fatalf("keys = %v, ok = %v; want one key", keys, ok)
		}
		if keys[0].outerType != prql.TypeText || keys[0].innerType != prql.TypeInt {
			t.Fatalf("types = (%s, %s), want (text, int)", keys[0].outerType, keys[0].innerType)
		}
	})
	t.Run("inner left, outer right swaps sides", func(t *testing.T) {
		keys, _, ok := equiJoinKeys(eq(ref(3), ref(1)), outerWidth, innerWidth)
		if !ok || len(keys) != 1 || keys[0] != (joinKey{outerIdx: 1, innerIdx: 1}) {
			t.Fatalf("= %v, %v; want one key {1 1}", keys, ok)
		}
	})
	t.Run("compound keeps keys and residual", func(t *testing.T) {
		// (c0 == c2) && (c1 == c3) && (c2 > 5)
		expr := and(
			and(eq(ref(0), ref(2)), eq(ref(1), ref(3))),
			&prql.Binary{Op: token.TokenGt, Left: ref(2), Right: &prql.Literal{Value: int64(5)}},
		)
		keys, residual, ok := equiJoinKeys(expr, outerWidth, innerWidth)
		if !ok || len(keys) != 2 || keys[0] != (joinKey{outerIdx: 0, innerIdx: 0}) ||
			keys[1] != (joinKey{outerIdx: 1, innerIdx: 1}) {
			t.Fatalf("keys = %v, ok = %v; want [{0 0} {1 1}]", keys, ok)
		}
		if residual == nil {
			t.Fatal("residual = nil, want the range conjunct")
		}
	})
	t.Run("both outer is not a key", func(t *testing.T) {
		if _, _, ok := equiJoinKeys(eq(ref(0), ref(1)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("both inner is not a key", func(t *testing.T) {
		if _, _, ok := equiJoinKeys(eq(ref(2), ref(3)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("non-equality is not a key", func(t *testing.T) {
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
	t.Run("composite path operand is a computed key", func(t *testing.T) {
		path := &prql.ColumnRef{Index: 0, Path: []int{1}, Name: "c"}
		keys, _, ok := equiJoinKeys(eq(path, ref(2)), outerWidth, innerWidth)
		if !ok || len(keys) != 1 || keys[0].outerExpr == nil {
			t.Fatalf("keys = %v, ok = %v; want one computed key", keys, ok)
		}
	})
	t.Run("out-of-range inner index", func(t *testing.T) {
		if _, _, ok := equiJoinKeys(eq(ref(0), ref(9)), outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
	t.Run("disjunction is not a key", func(t *testing.T) {
		expr := &prql.Binary{Op: token.TokenOr, Left: eq(ref(0), ref(2)), Right: eq(ref(1), ref(3))}
		if _, _, ok := equiJoinKeys(expr, outerWidth, innerWidth); ok {
			t.Fatal("ok = true, want false")
		}
	})
}

// Contract: the constructor refuses a missing side, an empty key set, an
// unsupported side, and a key index that does not name a column on its side.
func TestNewHashJoinOperator_Validation(t *testing.T) {
	scan := func() Operator {
		return NewTableScanOperator("users",
			table.NewVirtualTable([]string{"id"}, [][]any{{int64(1)}}))
	}
	key := []joinKey{{outerIdx: 0, innerIdx: 0}}

	cases := []struct {
		name  string
		build func() (*HashJoinOperator, error)
	}{
		{"nil outer", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(nil, scan(), "orders", key, nil, "inner", nil)
		}},
		{"nil inner", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), nil, "orders", key, nil, "inner", nil)
		}},
		{"no keys", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", nil, nil, "inner", nil)
		}},
		{"unsupported side", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(scan(), scan(), "orders", key, nil, "sideways", nil)
		}},
		{"outer key out of range", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(
				scan(), scan(), "orders", []joinKey{{outerIdx: 5, innerIdx: 0}}, nil, "inner", nil,
			)
		}},
		{"inner key out of range", func() (*HashJoinOperator, error) {
			return NewHashJoinOperator(
				scan(), scan(), "orders", []joinKey{{outerIdx: 0, innerIdx: 9}}, nil, "inner", nil,
			)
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
	hash := hashJoinFrom(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on2, "inner",
	)
	got := collectJoin(t, hash)

	assertSameJoin(t, "inner", got, want)
}

// Contract: a compound condition returns the same rows as the nested-loop join —
// the equality part hashes and the rest filters per candidate.
func TestHashJoin_CompoundConditionMatchesNestedLoop(t *testing.T) {
	// (id == orders.user_id) && (name != orders.item): the equality hashes and the
	// inequality is a per-candidate residual referencing both sides.
	fixture := func() (*table.Table, *table.Table, prql.Expr) {
		users := table.NewVirtualTable(
			[]string{"id", "name"},
			[][]any{{int64(1), "A"}, {int64(2), "B"}, {int64(3), "C"}},
		)
		orders := table.NewVirtualTable(
			[]string{"user_id", "item"},
			[][]any{{int64(1), "A"}, {int64(1), "X"}, {int64(2), "B"}},
		)
		on := &prql.Binary{
			Op: token.TokenAnd,
			Left: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
				Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
			},
			Right: &prql.Binary{
				Op:    token.TokenNeq,
				Left:  &prql.ColumnRef{Index: 3, Name: "orders.item", Type: prql.TypeText},
				Right: &prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
			},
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
	if len(want) != 1 {
		t.Fatalf("nested loop matched %d rows, want 1: %v", len(want), want)
	}

	users2, orders2, on2 := fixture()
	hash := hashJoinFrom(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on2, "inner",
	)
	got := collectJoin(t, hash)

	assertSameJoin(t, "inner", got, want)
}

// Contract: the hash join returns the same rows as the nested-loop join for every
// side, whichever input it hashes. The comparison is order-insensitive because
// nothing promises an order without a sort.
func TestHashJoin_BuildSideMatchesNestedLoop(t *testing.T) {
	for _, side := range []string{"inner", "left", "right", "full"} {
		for _, buildOuter := range []bool{false, true} {
			t.Run(side+"/build-outer="+strconv.FormatBool(buildOuter), func(t *testing.T) {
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
				hash := hashJoinFrom(t,
					NewTableScanOperator("users", users2),
					NewTableScanOperator("orders", orders2),
					"orders", on2, side,
				)
				hash.buildIsOuter = buildOuter
				got := collectJoin(t, hash)

				assertSameJoin(t, side, got, want)
			})
		}
	}
}

// Contract: the hash join hashes the estimated-smaller input, so a small outer
// probing a large inner does not hash the large side. A tie or an unknown
// estimate keeps the historical inner build, so the choice is a pure
// optimization.
func TestHashJoin_BuildsSmallerSide(t *testing.T) {
	small := buildSideScan("small", 1)
	big := buildSideScan("big", 50)
	key := []joinKey{{outerIdx: 0, innerIdx: 0}}

	// Small outer, big inner: hash the outer.
	op, err := NewHashJoinOperator(small, big, "big", key, nil, "inner", nil)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	if !op.buildIsOuter {
		t.Error("small outer probing big inner: want the outer hashed")
	}

	// Big outer, small inner: hash the inner (the default).
	op, err = NewHashJoinOperator(buildSideScan("big", 50), buildSideScan("small", 1), "small", key, nil, "inner", nil)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	if op.buildIsOuter {
		t.Error("big outer with small inner: want the inner hashed")
	}

	// A tie keeps the inner build.
	op, err = NewHashJoinOperator(buildSideScan("a", 4), buildSideScan("b", 4), "b", key, nil, "inner", nil)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	if op.buildIsOuter {
		t.Error("equal-size inputs: want the inner hashed")
	}

	// An unknown estimate keeps the inner build.
	unknown := &countingOperator{Operator: buildSideScan("u", 9)}
	op, err = NewHashJoinOperator(unknown, small, "small", key, nil, "inner", nil)
	if err != nil {
		t.Fatalf("hash join: %v", err)
	}
	if op.buildIsOuter {
		t.Error("unknown outer estimate: want the inner hashed")
	}
}

// Contract: with the key columns at different local indices on each side, the build
// and probe paths read the correct column, so a swapped build side cannot hash the
// wrong key. Results must match the nested loop for every side and build side.
func TestHashJoin_BuildSideReadsCorrectKeyColumn(t *testing.T) {
	// users[name, id] joined to orders[user_id, item] on id == orders.user_id:
	// the key is local index 1 on the outer and local index 0 on the inner, so the
	// two sides read different columns.
	fixture := func() (*table.Table, *table.Table, prql.Expr) {
		users := table.NewVirtualTable(
			[]string{"name", "id"},
			[][]any{{"Alice", int64(1)}, {"Bob", int64(2)}, {"Cara", int64(3)}},
		)
		orders := table.NewVirtualTable(
			[]string{"user_id", "item"},
			[][]any{{int64(1), "book"}, {int64(2), "cup"}, {int64(9), "orphan"}},
		)
		on := &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 1, Name: "id", Type: prql.TypeInt},
			Right: &prql.ColumnRef{Index: 2, Name: "orders.user_id", Type: prql.TypeInt},
		}
		return users, orders, on
	}
	for _, side := range []string{"inner", "left", "right", "full"} {
		for _, buildOuter := range []bool{false, true} {
			t.Run(side+"/build-outer="+strconv.FormatBool(buildOuter), func(t *testing.T) {
				users, orders, on := fixture()
				nested, err := NewNestedLoopJoinOperator(
					NewTableScanOperator("users", users),
					NewTableScanOperator("orders", orders),
					"orders", on, side, nil,
				)
				if err != nil {
					t.Fatalf("nested join: %v", err)
				}
				want := collectJoin(t, nested)
				if len(want) == 0 {
					t.Fatal("fixture produced no rows")
				}

				users2, orders2, on2 := fixture()
				hash := hashJoinFrom(t,
					NewTableScanOperator("users", users2),
					NewTableScanOperator("orders", orders2),
					"orders", on2, side,
				)
				hash.buildIsOuter = buildOuter
				got := collectJoin(t, hash)

				assertSameJoin(t, side, got, want)
			})
		}
	}
}

// buildSideScan builds a single-column scan over n rows, for the build-side cost
// decision.
func buildSideScan(name string, n int) *TableScanOperator {
	data := make([][]any, n)
	for i := range data {
		data[i] = []any{int64(i)}
	}
	return NewTableScanOperator(name, table.NewVirtualTable([]string{"id"}, data))
}

// Contract: a multi-column key matches on every key column, exactly as the
// nested-loop join's conjunction does.
func TestHashJoin_MultiColumnKeyMatchesNestedLoop(t *testing.T) {
	// Frame: [a1, a2, name, orders.b1, orders.b2, item] (indices 0..5).
	fixture := func() (*table.Table, *table.Table, prql.Expr) {
		users := table.NewVirtualTable(
			[]string{"a1", "a2", "name"},
			[][]any{{int64(1), int64(1), "x"}, {int64(1), int64(2), "y"}, {int64(2), int64(1), "z"}},
		)
		orders := table.NewVirtualTable(
			[]string{"b1", "b2", "item"},
			[][]any{{int64(1), int64(1), "m"}, {int64(1), int64(3), "n"}, {int64(2), int64(1), "o"}},
		)
		on := &prql.Binary{
			Op: token.TokenAnd,
			Left: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 0, Name: "a1", Type: prql.TypeInt},
				Right: &prql.ColumnRef{Index: 3, Name: "orders.b1", Type: prql.TypeInt},
			},
			Right: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 1, Name: "a2", Type: prql.TypeInt},
				Right: &prql.ColumnRef{Index: 4, Name: "orders.b2", Type: prql.TypeInt},
			},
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
	if len(want) != 2 {
		t.Fatalf("nested loop matched %d rows, want 2: %v", len(want), want)
	}

	users2, orders2, on2 := fixture()
	hash := hashJoinFrom(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("orders", orders2),
		"orders", on2, "inner",
	)
	got := collectJoin(t, hash)

	assertSameJoin(t, "inner", got, want)
}

// Contract: a hash join rejects a build side that exceeds MaxBuildRows with
// ErrHashJoinMemoryLimit rather than growing unboundedly, while a build side
// at the exact limit succeeds.
func TestHashJoin_BuildRowLimit(t *testing.T) {
	ctx := context.Background()
	on := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: 1, Name: "orders.id", Type: prql.TypeInt},
	}

	t.Run("exceeds limit", func(t *testing.T) {
		op := hashJoinFrom(t, buildSideScan("users", 10), buildSideScan("orders", 10), "orders", on, "inner")
		op.MaxBuildRows = 5
		defer func() { _ = op.Close() }()

		err := op.Init(ctx)
		if !errors.Is(err, ErrHashJoinMemoryLimit) {
			t.Fatalf("Init err = %v, want ErrHashJoinMemoryLimit", err)
		}
	})

	t.Run("at exact limit", func(t *testing.T) {
		op := hashJoinFrom(t, buildSideScan("users", 5), buildSideScan("orders", 5), "orders", on, "inner")
		op.MaxBuildRows = 5

		got := collectJoin(t, op)
		if len(got) != 5 {
			t.Fatalf("got %d rows, want 5", len(got))
		}
	})
}
