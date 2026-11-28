package exec

// Contract tests for conjunction pushdown in index scans:
//
//   - A filter's conjunction is flattened into conjuncts; the single best
//     indexable conjunct is pushed into the index scan and the remaining
//     conjuncts stay as a filter on top of it — the result must equal the
//     full predicate's semantics.
//   - Equality is preferred over a range when both conjuncts are indexable.
//   - A disjunction is atomic and never indexable: it stays scan + filter.
//   - A single-conjunct filter that is fully pushed leaves no filter operator
//     above the index scan (the pre-existing contract, guarded here).

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/table"
)

// newIndexConjunctProvider builds a users table with live indexes on id and
// age, seeded through the DML path so the trees are populated.
func newIndexConjunctProvider(t *testing.T) *MockTableProvider {
	t.Helper()
	tbl := newTestTable(t,
		[]string{"id", "name", "age", "status"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "age", TypeID: encoding.TypeInt},
			{Name: "status", TypeID: encoding.TypeVarchar},
		},
	)
	var nextID uint32 = 2
	idTree := index.NewTree(1, func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	})
	tbl.RegisterIndex(table.IndexMeta{Name: "idx_id", Columns: []string{"id"}}, idTree)
	var nextAge uint32 = 50
	ageTree := index.NewTree(40, func() (uint32, error) {
		id := nextAge
		nextAge++
		return id, nil
	})
	tbl.RegisterIndex(table.IndexMeta{Name: "idx_age", Columns: []string{"age"}}, ageTree)

	rows := [][]any{
		{int64(1), "Alice", int64(30), "active"},
		{int64(2), "Bob", int64(17), "inactive"},
		{int64(3), "Charlie", int64(25), "active"},
		{int64(4), "Diana", int64(40), "active"},
	}
	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	return &MockTableProvider{tables: map[string]*table.Table{"users": tbl}}
}

// findIndexScan walks the plan tree looking for the index scan leaf.
func findIndexScan(op Operator) *IndexScanOperator {
	switch o := op.(type) {
	case *IndexScanOperator:
		return o
	case *ProjectOperator:
		return findIndexScan(o.Child)
	case *FilterOperator:
		return findIndexScan(o.Child)
	case *SortOperator:
		return findIndexScan(o.Child)
	case *LimitOperator:
		return findIndexScan(o.Child)
	}
	return nil
}

// planHasFilter reports whether a filter operator sits anywhere in the tree.
func planHasFilter(op Operator) bool {
	switch o := op.(type) {
	case *FilterOperator:
		return true
	case *ProjectOperator:
		return planHasFilter(o.Child)
	case *SortOperator:
		return planHasFilter(o.Child)
	case *LimitOperator:
		return planHasFilter(o.Child)
	}
	return false
}

func TestPlanner_IndexPushdown_ConjunctionWithResidual(t *testing.T) {
	cat := newIndexConjunctProvider(t)
	plan := mustPlan(t, `from users | filter id == 2 && status == "active"`, cat, nil, nil)

	if findIndexScan(plan) == nil {
		t.Fatal("no index scan in plan; the indexable conjunct of a conjunction must be pushed")
	}
	// id == 2 is Bob, who is inactive: the residual conjunct must actually
	// filter, so the result is empty.
	rows := drainPlan(t, plan)
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want 0 (the residual conjunct must remain applied)", len(rows))
	}
}

func TestPlanner_IndexPushdown_ResidualOnlyWhenConjunctsRemain(t *testing.T) {
	cat := newIndexConjunctProvider(t)
	plan := mustPlan(t, `from users | filter id == 2`, cat, nil, nil)

	if findIndexScan(plan) == nil {
		t.Fatal("no index scan for a bare indexed filter")
	}
	if planHasFilter(plan) {
		t.Fatal("filter operator above a fully pushed filter; fully pushed filters leave no residual")
	}
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != int64(2) {
		t.Fatalf("rows = %v, want exactly id 2", rows)
	}
}

func TestPlanner_IndexPushdown_EqualityPreferredOverRange(t *testing.T) {
	cat := newIndexConjunctProvider(t)
	// Both conjuncts are indexable; equality wins even though the range
	// conjunct appears first.
	plan := mustPlan(t, `from users | filter age > 18 && id == 2`, cat, nil, nil)

	scan := findIndexScan(plan)
	if scan == nil {
		t.Fatal("no index scan in plan")
	}
	if scan.Ref.Name != "id" {
		t.Fatalf("pushed conjunct column = %q, want id (equality preferred over range)", scan.Ref.Name)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want 0 (id 2 is inactive; the range residual must still apply)", len(rows))
	}
}

func TestPlanner_IndexPushdown_DisjunctionStaysScan(t *testing.T) {
	cat := newIndexConjunctProvider(t)
	plan := mustPlan(t, `from users | filter id == 2 || id == 3`, cat, nil, nil)

	if scan := findIndexScan(plan); scan != nil {
		t.Fatalf("disjunction pushed into index scan on %q; a disjunction is atomic and never indexable", scan.Ref.Name)
	}
	rows := drainPlan(t, plan)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
}

func TestPlanner_IndexPushdown_NonIndexedFirstConjunct(t *testing.T) {
	cat := newIndexConjunctProvider(t)
	// The first conjunct is not indexable; the second still pushes.
	plan := mustPlan(t, `from users | filter status == "inactive" && id == 2`, cat, nil, nil)

	scan := findIndexScan(plan)
	if scan == nil {
		t.Fatal("no index scan; a non-indexed conjunct must not block pushing an indexable one")
	}
	rows := drainPlan(t, plan)
	if len(rows) != 1 || rows[0].Values[0] != int64(2) {
		t.Fatalf("rows = %v, want exactly id 2 (Bob is inactive)", rows)
	}
}

func TestPlanner_IndexPushdown_SecondFilterTransformUnaffected(t *testing.T) {
	cat := newIndexConjunctProvider(t)
	plan := mustPlan(t, `from users | filter id == 2 | filter status == "active"`, cat, nil, nil)

	if findIndexScan(plan) == nil {
		t.Fatal("no index scan for the first filter")
	}
	if !planHasFilter(plan) {
		t.Fatal("second filter transform missing; only the pushed conjunct is removed")
	}
	rows := drainPlan(t, plan)
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want 0 (id 2 is inactive)", len(rows))
	}
}

// Contract (R1.4): index-scan filter hoisting must stop at pipeline barriers
// (take, derive, select, right/full join, etc.) whose semantics change row
// membership or column bindings.
func TestPlanner_IndexPushdown_DoesNotCrossBarriers(t *testing.T) {
	t.Run("take", func(t *testing.T) {
		cat := newIndexConjunctProvider(t)
		// Only rows 1 and 2 survive `take 2`; filtering `id == 4` afterwards
		// must yield 0 rows rather than hoisting the filter below `take 2`.
		plan := mustPlan(t, `from users | take 2 | filter id == 4`, cat, nil, nil)
		if findIndexScan(plan) != nil {
			t.Fatal("filter after take was hoisted into an index scan")
		}
		rows := drainPlan(t, plan)
		if len(rows) != 0 {
			t.Fatalf("rows = %d, want 0", len(rows))
		}
	})

	t.Run("derive_rebinds_indexed_column", func(t *testing.T) {
		cat := newIndexConjunctProvider(t)
		// Base ids are 1..4; after `id = id + 10`, row 1 has id == 11.
		plan := mustPlan(t, `from users | derive { id = id + 10 } | filter id == 11`, cat, nil, nil)
		if findIndexScan(plan) != nil {
			t.Fatal("filter after derive was hoisted into an index scan")
		}
		rows := drainPlan(t, plan)
		if len(rows) != 1 || rows[0].Values[0] != int64(11) {
			t.Fatalf("rows = %v, want 1 row with id=11", rows)
		}
	})

	t.Run("select_aliases_indexed_column", func(t *testing.T) {
		cat := newIndexConjunctProvider(t)
		// `id = age` binds output column `id` to base `age` (Alice has age 30).
		plan := mustPlan(t, `from users | select { id = age } | filter id == 30`, cat, nil, nil)
		if findIndexScan(plan) != nil {
			t.Fatal("filter after select was hoisted into an index scan")
		}
		rows := drainPlan(t, plan)
		if len(rows) != 1 || rows[0].Values[0] != int64(30) {
			t.Fatalf("rows = %v, want 1 row with id=30", rows)
		}
	})
}
