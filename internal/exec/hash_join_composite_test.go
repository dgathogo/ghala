package exec

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// renderCompositeValue renders a row value for equality comparison: a composite
// record by its TypeID and (test-local) fields, so two structurally equal records
// render the same even when they are distinct pointers.
func renderCompositeValue(v any) string {
	if rec, ok := v.(*composite.Record); ok {
		if rec == nil || rec.Null {
			return "null"
		}
		return fmt.Sprintf("c%d{%v,%v}", rec.TypeID, rec.Fields[1], rec.Fields[2])
	}
	return fmt.Sprint(v)
}

// renderCompositeRows renders each row structurally, sorted, so two joins over
// distinct record instances compare equal when they emit the same values.
func renderCompositeRows(rows [][]any) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		parts := make([]string, len(row))
		for j, v := range row {
			parts[j] = renderCompositeValue(v)
		}
		out[i] = strings.Join(parts, "|")
	}
	sort.Strings(out)
	return out
}

// Contract: a join key that is a whole composite (struct) column hashes
// correctly. A pathless column reference to a composite value is a valid key:
// appendJoinKey encodes it with appendCompositeKey (TypeID + fields in FieldID
// order), which agrees with the nested-loop join's CompareComposites equality. A
// NULL parent or a record with a NULL leaf matches nothing.
func TestHashJoin_CompositeColumnKeyMatchesNestedLoop(t *testing.T) {
	const typeID = 77
	loc := func(street string, zip int64) *composite.Record {
		return &composite.Record{TypeID: typeID, Fields: map[catalog.FieldID]any{1: street, 2: zip}}
	}

	fixture := func() (*table.Table, *table.Table, prql.Expr) {
		users := table.NewVirtualTable(
			[]string{"id", "loc"},
			[][]any{
				{int64(1), loc("Main", 100)},
				{int64(2), loc("Oak", 200)},
				{int64(3), &composite.Record{TypeID: typeID, Fields: map[catalog.FieldID]any{1: "Elm", 2: nil}}},
				{int64(4), (*composite.Record)(nil)},
			},
		)
		places := table.NewVirtualTable(
			[]string{"loc", "label"},
			[][]any{
				{loc("Main", 100), "here"},
				{loc("Oak", 200), "there"},
				{loc("Pine", 300), "away"},
			},
		)
		on := &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 1, Name: "loc"},
			Right: &prql.ColumnRef{Index: 2, Name: "places.loc"},
		}
		return users, places, on
	}

	users, places, on := fixture()
	nested, err := NewNestedLoopJoinOperator(
		NewTableScanOperator("users", users),
		NewTableScanOperator("places", places),
		"places", on, "inner", nil,
	)
	if err != nil {
		t.Fatalf("nested join: %v", err)
	}
	want := renderCompositeRows(collectJoin(t, nested))
	if len(want) != 2 {
		t.Fatalf("nested loop matched %d rows, want 2 (Main and Oak): %v", len(want), want)
	}

	users2, places2, on2 := fixture()
	hash := hashJoinFrom(t,
		NewTableScanOperator("users", users2),
		NewTableScanOperator("places", places2),
		"places", on2, "inner",
	)
	got := renderCompositeRows(collectJoin(t, hash))

	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Fatalf("composite-column: hash join %v != nested loop %v", got, want)
	}
}
