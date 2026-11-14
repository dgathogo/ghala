package exec

// Contract tests for the planner's derive lowering:
//
//   - A derive that re-binds an existing column keeps the schema width and
//     order: the re-bound position is overwritten, never duplicated.
//   - An assignment referencing an earlier assignment of the same derive
//     executes against the extended frame, so the planner stages the
//     bindings: each stage materializes the bindings its successors read.

import (
	"context"
	"errors"
	"io"
	"testing"
)

// drainPlan initializes the plan and collects every tuple.
func drainPlan(t *testing.T, plan Operator) []*Tuple {
	t.Helper()
	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("plan init: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var rows []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("plan next: %v", err)
		}
		rows = append(rows, tuple.Clone())
	}
	return rows
}

func TestPlanner_DeriveReplaceKeepsSchema(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | derive { id = id + 1 }`, cat, nil, nil)

	// users: id, name, age, status, location.city — re-binding id must not
	// widen the schema.
	schema := plan.Schema()
	if len(schema) != 5 {
		t.Fatalf("schema = %v (%d columns), want 5 (re-bind replaces, never duplicates)", schema, len(schema))
	}
	if schema[0] != "id" {
		t.Fatalf("schema[0] = %q, want id (re-bound in place)", schema[0])
	}
}

func TestPlanner_DeriveSequentialExecutes(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | derive { a = id, b = a + 1 } | select { b }`, cat, nil, nil)

	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	// Seeded ids are 1..4; a = id and b = a + 1, so b = id + 1.
	for i, row := range rows {
		want := int64(i + 2)
		if row.Values[0] != want {
			t.Fatalf("row %d b = %v, want %d", i, row.Values[0], want)
		}
	}
}

func TestPlanner_DeriveShadowExecutes(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | derive { id = id + 1 } | select { id }`, cat, nil, nil)

	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	// The re-bound id carries the new value at the original position.
	for i, row := range rows {
		want := int64(i + 2)
		if row.Values[0] != want {
			t.Fatalf("row %d id = %v, want %d (re-bound value, original position)", i, row.Values[0], want)
		}
	}
}
