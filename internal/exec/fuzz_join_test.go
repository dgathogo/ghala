package exec

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// This file is the differential strategy guardrail (T0.1): every dispatchable
// join strategy must return the same multiset of rows as the NestedLoopJoin
// reference, for every predicate shape and side. A fast wrong join is
// indistinguishable from a fast right one without it. The fuzzer drives the
// data (NULLs, duplicates, int/float/text keys, NaN and -0.0); the predicate
// and side enumeration is fixed.

// joinCase is one differential comparison: a predicate and a side.
type joinCase struct {
	name string
	on   prql.Expr
	side string
}

// runJoinCase builds the dispatcher's plan and the nested-loop reference over
// fresh scans of the same tables and asserts they return the same multiset of
// rows. It returns the dispatcher's operator so a caller can assert the chosen
// strategy.
func runJoinCase(t *testing.T, outerTbl, innerTbl *table.Table, c joinCase) Operator {
	t.Helper()
	return runJoinCaseProjected(t, outerTbl, innerTbl, c, nil)
}

// runJoinCaseProjected is runJoinCase with the inner scan's projection set, so a
// key-covered probe — which depends on the projection selecting only index
// columns — is exercised against the nested-loop reference.
func runJoinCaseProjected(
	t *testing.T,
	outerTbl, innerTbl *table.Table,
	c joinCase,
	project []bool,
) Operator {
	t.Helper()
	refInner := NewTableScanOperator("inner", innerTbl)
	refInner.Project = project
	ref, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("outer", outerTbl),
		refInner,
		"inner", c.on, c.side, nil,
	)
	if err != nil {
		t.Fatalf("%s/%s: reference: %v", c.name, c.side, err)
	}
	// The reference is the eval-on-combined-row path, so the fuzzer validates the
	// nested loop's fast predicate against it rather than against itself.
	ref.fast = nil
	ref.residual = ref.On
	gotInner := NewTableScanOperator("inner", innerTbl)
	gotInner.Project = project
	got, err := buildJoinOperator(
		NewTableScanOperator("outer", outerTbl),
		gotInner,
		"inner", c.on, c.side, nil,
	)
	if err != nil {
		t.Fatalf("%s/%s: dispatcher: %v", c.name, c.side, err)
	}

	want := collectJoin(t, ref)
	have := collectJoin(t, got)
	if !sameMultiset(want, have) {
		t.Fatalf("%s/%s: dispatcher = %v, reference = %v", c.name, c.side, have, want)
	}
	return got
}

// sameMultiset reports whether two row sets are equal as multisets, comparing
// values by a canonical key so NaN and -0.0 compare by their bits.
func sameMultiset(a, b [][]any) bool {
	if len(a) != len(b) {
		return false
	}
	ka := make([]string, len(a))
	kb := make([]string, len(b))
	for i := range a {
		ka[i] = joinRowKey(a[i])
	}
	for i := range b {
		kb[i] = joinRowKey(b[i])
	}
	sort.Strings(ka)
	sort.Strings(kb)
	return slices.Equal(ka, kb)
}

// joinRowKey renders a row as a canonical, order-independent string.
func joinRowKey(vals []any) string {
	var b strings.Builder
	for _, v := range vals {
		b.WriteString(joinValueKey(v))
		b.WriteByte('|')
	}
	return b.String()
}

// joinValueKey renders one value canonically: floats by their bit pattern, so
// NaN equals NaN and -0.0 differs from 0.0.
func joinValueKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "N"
	case int64:
		return "i" + strconv.FormatInt(x, 10)
	case float64:
		return "f" + strconv.FormatUint(math.Float64bits(x), 16)
	case string:
		return "s" + x
	case bool:
		return "b" + strconv.FormatBool(x)
	default:
		return fmt.Sprintf("?%T:%v", v, v)
	}
}

// fuzzFamily is one key type family: its storage type, its resolved type, a
// value generator, and a constant literal of the family for the `const`
// predicate.
type fuzzFamily struct {
	name    string
	typeID  encoding.TypeID
	prqlTyp prql.Type
	gen     func(*fuzzReader) any
	lit     any
}

var fuzzFamilies = []fuzzFamily{
	{"int", encoding.TypeInt, prql.TypeInt, fuzzIntVal, int64(1)},
	{"float", encoding.TypeDouble, prql.TypeFloat, fuzzFloatVal, float64(1)},
	{"text", encoding.TypeVarchar, prql.TypeText, fuzzTextVal, "k1"},
}

// fuzzReader is a deterministic byte reader over the fuzz input.
type fuzzReader struct {
	data []byte
	pos  int
}

func (r *fuzzReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *fuzzReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func fuzzIntVal(r *fuzzReader) any {
	if r.intn(5) == 0 {
		return nil
	}
	return int64(r.intn(4))
}

func fuzzFloatVal(r *fuzzReader) any {
	switch r.intn(8) {
	case 0:
		return nil
	case 1:
		return math.NaN()
	case 2:
		return math.Copysign(0, -1)
	default:
		return float64(r.intn(4))
	}
}

func fuzzTextVal(r *fuzzReader) any {
	if r.intn(5) == 0 {
		return nil
	}
	return "k" + strconv.Itoa(r.intn(3))
}

// fuzzTable builds a two-column (k, v) table of the family's type with n rows.
func fuzzTable(t *testing.T, fam fuzzFamily, r *fuzzReader, n int) *table.Table {
	t.Helper()
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{fam.gen(r), fam.gen(r)}
	}
	return newSeededTable(t, []string{"k", "v"}, familyMeta(fam), rows)
}

func familyMeta(fam fuzzFamily) []table.ColumnMeta {
	return []table.ColumnMeta{
		{Name: "k", TypeID: fam.typeID},
		{Name: "v", TypeID: fam.typeID},
	}
}

// fuzzPredicates enumerates the predicate shapes over the combined frame
// [outer.k, outer.v, inner.k, inner.v]: equality, the four ranges, a compound
// equality-plus-range, a cross join, a same-side equality, and a constant.
func fuzzPredicates(fam fuzzFamily) []joinCase {
	ok := &prql.ColumnRef{Index: 0, Name: "k", Type: fam.prqlTyp}
	ov := &prql.ColumnRef{Index: 1, Name: "v", Type: fam.prqlTyp}
	ik := &prql.ColumnRef{Index: 2, Name: "inner.k", Type: fam.prqlTyp}
	iv := &prql.ColumnRef{Index: 3, Name: "inner.v", Type: fam.prqlTyp}
	bin := func(op token.Type, l, r prql.Expr) prql.Expr {
		return &prql.Binary{Op: op, Left: l, Right: r}
	}
	preds := []struct {
		name string
		on   prql.Expr
	}{
		{"eq", bin(token.TokenEq, ok, ik)},
		{"lt", bin(token.TokenLt, ok, ik)},
		{"lte", bin(token.TokenLte, ok, ik)},
		{"gt", bin(token.TokenGt, ok, ik)},
		{"gte", bin(token.TokenGte, ok, ik)},
		{"compound", bin(token.TokenAnd, bin(token.TokenEq, ok, ik), bin(token.TokenLt, ov, iv))},
		{"cross", &prql.Literal{Value: true}},
		{"same_side", bin(token.TokenEq, ok, ov)},
		{"const", bin(token.TokenEq, ok, &prql.Literal{Value: fam.lit})},
		// A non-simple conjunct (an is-null test) stays in the residual, so the
		// nested loop evaluates the equality fast and the residual on the combined
		// row.
		{"mixed", bin(token.TokenAnd, bin(token.TokenEq, ok, ik), &prql.IsNull{Expr: ov})},
	}
	var cases []joinCase
	for _, p := range preds {
		for _, side := range []string{"inner", "left", "right", "full"} {
			cases = append(cases, joinCase{name: p.name, on: p.on, side: side})
		}
	}
	return cases
}

// FuzzJoinStrategies drives random small tables through every predicate shape
// and side, asserting the dispatcher's strategy matches the nested-loop
// reference, and that the index join fires on the FK→PK shape while a side it
// does not support falls back.
func FuzzJoinStrategies(f *testing.F) {
	f.Add([]byte{0})
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	f.Add([]byte{2, 0, 1, 3, 0, 2, 1, 0, 3, 1})
	f.Add(bytes.Repeat([]byte{0xAB}, 32))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := &fuzzReader{data: data}
		fam := fuzzFamilies[r.intn(len(fuzzFamilies))]
		outerTbl := fuzzTable(t, fam, r, 1+r.intn(3))
		innerTbl := fuzzTable(t, fam, r, 1+r.intn(3))
		preds := fuzzPredicates(fam)
		for _, c := range preds {
			runJoinCase(t, outerTbl, innerTbl, c)
		}

		// Indexed variant: a small outer and a large indexed inner force the
		// index join for the equality predicate; a side it does not support
		// (right/full) must fall back.
		bigInner := fuzzTable(t, fam, r, 24)
		registerIndex(t, bigInner, 0, "idx_k")
		smallOuter := fuzzTable(t, fam, r, 1+r.intn(2))
		eq := preds[0]
		distinctK, _ := bigInner.DistinctKeys("idx_k")
		for _, side := range []string{"inner", "left"} {
			got := runJoinCase(t, smallOuter, bigInner, joinCase{name: "eq_indexed", on: eq.on, side: side})
			if distinctK >= 4 {
				if _, ok := got.(*IndexJoinOperator); !ok {
					t.Fatalf("eq_indexed/%s built %T, want *IndexJoinOperator", side, got)
				}
			}
		}
		for _, side := range []string{"right", "full"} {
			got := runJoinCase(t, smallOuter, bigInner, joinCase{name: "eq_indexed", on: eq.on, side: side})
			if _, ok := got.(*IndexJoinOperator); ok {
				t.Fatalf("eq_indexed/%s used the index join; it supports inner/left only", side)
			}
		}

		// Composite-index variant: a leading-prefix probe whose projection selects
		// only index columns reads the trailing column from the leaf key, so it
		// must still match the nested loop.
		compInner := fuzzTable(t, fam, r, 24)
		registerCompositeIndex(t, compInner, []int{0, 1}, []string{"k", "v"}, "idx_kv")
		compOuter := fuzzTable(t, fam, r, 1+r.intn(2))
		project := []bool{true, true}
		for _, side := range []string{"inner", "left"} {
			got := runJoinCaseProjected(
				t, compOuter, compInner,
				joinCase{name: "prefix_indexed", on: eq.on, side: side}, project,
			)
			if _, ok := got.(*IndexJoinOperator); !ok {
				t.Fatalf("prefix_indexed/%s built %T, want *IndexJoinOperator", side, got)
			}
		}

		// Trailing-range variant: an equality on the leading column plus a range on
		// the trailing column narrows the probe to the range's matches, so it must
		// still match the nested loop across key families.
		var compound prql.Expr
		for _, c := range preds {
			if c.name == "compound" {
				compound = c.on
				break
			}
		}
		for _, side := range []string{"inner", "left"} {
			got := runJoinCaseProjected(
				t, compOuter, compInner,
				joinCase{name: "trailing_range_indexed", on: compound, side: side}, project,
			)
			if _, ok := got.(*IndexJoinOperator); !ok {
				t.Fatalf("trailing_range_indexed/%s built %T, want *IndexJoinOperator", side, got)
			}
		}

		// Three-column composite trailing-range variant: covers all four
		// range operators on the middle column when leaf keys carry a 3rd column.
		threeRows := make([][]any, 24)
		for i := range threeRows {
			threeRows[i] = []any{fam.gen(r), fam.gen(r), fam.gen(r)}
		}
		threeInner := newSeededTable(
			t,
			[]string{"k", "v", "w"},
			[]table.ColumnMeta{
				{Name: "k", TypeID: fam.typeID},
				{Name: "v", TypeID: fam.typeID},
				{Name: "w", TypeID: fam.typeID},
			},
			threeRows,
		)
		registerCompositeIndex(t, threeInner, []int{0, 1, 2}, []string{"k", "v", "w"}, "idx_kvw")
		okRef := &prql.ColumnRef{Index: 0, Name: "k", Type: fam.prqlTyp}
		ovRef := &prql.ColumnRef{Index: 1, Name: "v", Type: fam.prqlTyp}
		ikRef := &prql.ColumnRef{Index: 2, Name: "inner.k", Type: fam.prqlTyp}
		ivRef := &prql.ColumnRef{Index: 3, Name: "inner.v", Type: fam.prqlTyp}
		for _, rop := range []token.Type{token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte} {
			pred := &prql.Binary{
				Op:    token.TokenAnd,
				Left:  &prql.Binary{Op: token.TokenEq, Left: okRef, Right: ikRef},
				Right: &prql.Binary{Op: rop, Left: ovRef, Right: ivRef},
			}
			for _, side := range []string{"inner", "left"} {
				got := runJoinCaseProjected(
					t, compOuter, threeInner,
					joinCase{name: "trailing_range_3col_" + rop.String(), on: pred, side: side},
					[]bool{true, true, true},
				)
				if _, ok := got.(*IndexJoinOperator); !ok {
					t.Fatalf("trailing_range_3col/%s built %T, want *IndexJoinOperator", side, got)
				}
			}
		}
	})
}

// TestJoinStrategies_FixedFixtures runs the differential comparison over fixed
// fixtures that pin the shapes the fuzzer's corpus must reproduce: NULL keys,
// duplicate keys, NaN and -0.0 float keys, and text keys.
func TestJoinStrategies_FixedFixtures(t *testing.T) {
	fixtures := []struct {
		name         string
		fam          fuzzFamily
		outer, inner [][]any
	}{
		{
			"int_nulls_dups",
			fuzzFamilies[0],
			[][]any{{int64(1), int64(1)}, {nil, int64(2)}, {int64(1), int64(3)}},
			[][]any{{int64(1), int64(1)}, {int64(2), int64(2)}, {nil, int64(3)}, {int64(1), int64(4)}},
		},
		{
			"float_nan_negzero",
			fuzzFamilies[1],
			[][]any{{math.NaN(), float64(1)}, {math.Copysign(0, -1), float64(2)}, {float64(1), float64(3)}},
			[][]any{{math.NaN(), float64(1)}, {float64(0), float64(2)}, {float64(1), float64(3)}},
		},
		{
			"text_dups",
			fuzzFamilies[2],
			[][]any{{"a", "x"}, {"b", "y"}, {nil, "z"}},
			[][]any{{"a", "x"}, {"a", "y"}, {"c", "z"}},
		},
	}
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			outer := newSeededTable(t, []string{"k", "v"}, familyMeta(fx.fam), fx.outer)
			inner := newSeededTable(t, []string{"k", "v"}, familyMeta(fx.fam), fx.inner)
			for _, c := range fuzzPredicates(fx.fam) {
				runJoinCase(t, outer, inner, c)
			}
		})
	}
}
