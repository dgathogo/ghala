package sema

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/parser"
)

// comparisonProvider has one column per type family the comparison rule cares
// about.
func comparisonProvider() fakeProvider {
	return fakeProvider{
		"t": {
			{Name: "i", Type: ir.TypeInt},
			{Name: "f", Type: ir.TypeFloat},
			{Name: "s", Type: ir.TypeText},
			{Name: "b", Type: ir.TypeBool},
			{Name: "ts", Type: ir.TypeTimestamp},
			{Name: "d", Type: ir.TypeDate},
		},
	}
}

func resolveComparison(t *testing.T, query string) (*ir.Pipeline, error) {
	t.Helper()
	stmt, err := parser.ParsePipeline(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	return Resolve(stmt, comparisonProvider())
}

// Contract: a comparison is allowed within a type family — int and float are one
// numeric family, every other type is its own — and a literal is coerced to the
// other operand's type. Anything else is a type error.
func TestComparisonTypeRule(t *testing.T) {
	allowed := []string{
		`from t | filter i == 1`,
		`from t | filter i == f`, // int and float are one numeric family
		`from t | filter f > 1`,  // int literal against a float column
		`from t | filter s == "x"`,
		`from t | filter b == true`,
		`from t | filter ts == "2026-09-15"`, // text literal coerced to a timestamp
		`from t | filter d == "2026-09-15"`,  // text literal coerced to a date
	}

	for _, q := range allowed {
		t.Run("allowed/"+q, func(t *testing.T) {
			if _, err := resolveComparison(t, q); err != nil {
				t.Fatalf("resolve %q: %v, want nil", q, err)
			}
		})
	}

	rejected := []string{
		`from t | filter i == s`,  // int vs text
		`from t | filter s == i`,  // text vs int
		`from t | filter b == i`,  // bool vs int
		`from t | filter ts == d`, // timestamp vs date
		`from t | filter d == ts`, // date vs timestamp
		`from t | filter s == b`,  // text vs bool
		`from t | derive { x = "v=" + 1 }`,
		`from t | derive { x = "a" + "b" }`,
		`from t | derive { x = b + 1 }`,
		`from t | derive { x = d + 1 }`,
	}
	for _, q := range rejected {
		t.Run("rejected/"+q, func(t *testing.T) {
			_, err := resolveComparison(t, q)
			if !errors.Is(err, ErrTypeMismatch) {
				t.Fatalf("resolve %q: err = %v, want ErrTypeMismatch", q, err)
			}
		})
	}
}

// Contract: a text literal compared to a temporal column is retyped to that
// column's type, so the executor parses it into the right value.
func TestComparisonCoercesTextLiteralToTemporal(t *testing.T) {
	stmt, err := resolveComparison(t, `from t | filter ts == "2026-09-15T12:00:00Z"`)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	filter, ok := stmt.Transforms[0].(*ir.Filter)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Filter", stmt.Transforms[0])
	}
	bin, ok := filter.Predicate.(*ir.Binary)
	if !ok {
		t.Fatalf("predicate = %T, want *ir.Binary", filter.Predicate)
	}
	lit, ok := bin.Right.(*ir.Literal)
	if !ok {
		t.Fatalf("right = %T, want *ir.Literal", bin.Right)
	}
	if lit.Type != ir.TypeTimestamp {
		t.Fatalf("literal type = %s, want timestamp", lit.Type)
	}
	if lit.Value != "2026-09-15T12:00:00Z" {
		t.Fatalf("literal value = %v, want the original string", lit.Value)
	}
}
