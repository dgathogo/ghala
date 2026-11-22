package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the unique-key point probe (T2.2): when the equality keys
// cover a unique index, the probe yields at most one row, so the join skips the
// candidate-slice growth, the dedup map, and the per-candidate re-verification.
// This is the FK -> PK shape.

// uniqueJoinTables builds users(id PK, name)/orders(user_id, item) with the
// primary-key index on users.id registered, so an equi-join on it is a unique
// point probe. The inner is large relative to the outer so the index join fires.
func uniqueJoinTables(t *testing.T, unique bool) (*table.Table, *table.Table) {
	t.Helper()
	users := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: unique},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		uniqueUserRows(40),
	)
	registerIndex(t, users, 0, "idx_users_id")
	orders := newSeededTable(t,
		[]string{"user_id", "item"},
		[]table.ColumnMeta{
			{Name: "user_id", TypeID: encoding.TypeInt},
			{Name: "item", TypeID: encoding.TypeVarchar},
		},
		[][]any{{int64(1), "book"}, {int64(2), "pen"}, {int64(9), "orphan"}},
	)
	return orders, users
}

// uniqueUserRows builds n rows with distinct id values.
func uniqueUserRows(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i), "user"}
	}
	return rows
}

// uniqueOnID is `user_id == users.id` over a frame whose outer side is
// outerWidth columns wide.
func uniqueOnID(outerWidth int) prql.Expr {
	return &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 0, Name: "user_id", Type: prql.TypeInt},
		Right: &prql.ColumnRef{Index: outerWidth, Name: "users.id", Type: prql.TypeInt},
	}
}

// Contract: an equi-join whose keys cover a unique index is recognized as a
// unique point probe.
func TestIndexJoin_UniqueKeyRecognized(t *testing.T) {
	orders, users := uniqueJoinTables(t, true)
	op := newIndexJoin(t,
		NewTableScanOperator("orders", orders),
		NewTableScanOperator("users", users),
		"users", uniqueOnID(2), "inner",
	)
	if !op.uniqueKey {
		t.Fatal("a probe covering the primary-key index must be recognized as unique")
	}
}

// Contract: a non-unique index is not recognized as a unique point probe.
func TestIndexJoin_NonUniqueKeyNotRecognized(t *testing.T) {
	orders, users := uniqueJoinTables(t, false)
	op := newIndexJoin(t,
		NewTableScanOperator("orders", orders),
		NewTableScanOperator("users", users),
		"users", uniqueOnID(2), "inner",
	)
	if op.uniqueKey {
		t.Fatal("a probe over a non-unique index must not be recognized as unique")
	}
}

// Contract: the unique point probe returns the same rows as the nested loop and
// decodes at most one candidate per outer row.
func TestIndexJoin_UniqueKeyMatchesNestedLoop(t *testing.T) {
	for _, side := range []string{"inner", "left"} {
		t.Run(side, func(t *testing.T) {
			orders, users := uniqueJoinTables(t, true)
			on := uniqueOnID(2)
			nested, err := NewNestedLoopJoinOperator(
				NewTableScanOperator("orders", orders),
				NewTableScanOperator("users", users),
				"users", on, side, nil,
			)
			if err != nil {
				t.Fatalf("nested join: %v", err)
			}
			want := collectJoin(t, nested)
			if len(want) == 0 {
				t.Fatal("fixture matched nothing; the test cannot detect a regression")
			}

			orders2, users2 := uniqueJoinTables(t, true)
			op := newIndexJoin(t,
				NewTableScanOperator("orders", orders2),
				NewTableScanOperator("users", users2),
				"users", on, side,
			)
			got := collectJoin(t, op)
			assertSameJoin(t, "unique/"+side, got, want)

			if c := op.Counters(); c.CandidatesDecoded > c.IndexProbes {
				t.Errorf("candidates decoded = %d > probes = %d; a unique probe yields at most one row",
					c.CandidatesDecoded, c.IndexProbes)
			}
		})
	}
}

// Contract: the dispatcher routes the FK -> PK shape to the index join and marks
// it unique.
func TestBuildJoinOperator_SelectsUniqueIndexJoin(t *testing.T) {
	orders, users := uniqueJoinTables(t, true)
	op, err := buildJoinOperator(
		NewTableScanOperator("orders", orders),
		NewTableScanOperator("users", users),
		"users", uniqueOnID(2), "inner", nil,
	)
	if err != nil {
		t.Fatalf("build join: %v", err)
	}
	ij, ok := op.(*IndexJoinOperator)
	if !ok {
		t.Fatalf("built %T, want *IndexJoinOperator", op)
	}
	if !ij.uniqueKey {
		t.Fatal("the FK -> PK shape must be recognized as a unique point probe")
	}
}
