package exec

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
)

// Contract tests for the batch transport seam (Phase 2):
//
//   - AsBatch returns a native BatchOperator unchanged and wraps a per-row
//     operator in an adapter, so the plan runs unchanged through the adapters.
//   - Draining any plan through the batch seam yields exactly the rows Next
//     yields: the scan batches a whole page, and the adapter keeps a per-row
//     operator correct one row at a time.

// drainPlanBatch drains a plan through the batch seam and returns every row's
// values, copying each row so the borrowed batch buffer can be reused.
func drainPlanBatch(t *testing.T, op Operator) [][]any {
	t.Helper()
	ctx := context.Background()
	bo := AsBatch(op)
	if err := bo.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = bo.Close() }()

	var out [][]any
	for {
		b, err := bo.NextBatch(ctx)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("NextBatch: %v", err)
		}
		if b == nil || len(b.Rows) == 0 {
			t.Fatal("empty batch returned without io.EOF")
		}
		for _, r := range b.Rows {
			out = append(out, append([]any(nil), r...))
		}
	}
}

// drainPlanRows drains a plan through Next and returns every row's values.
func drainPlanRows(t *testing.T, op Operator) [][]any {
	t.Helper()
	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = op.Close() }()

	var out [][]any
	for {
		tup, err := op.Next(ctx)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if tup == nil {
			return out
		}
		out = append(out, append([]any(nil), tup.Values...))
	}
}

// TestAsBatch_NativeBatchOperatorReturnedUnchanged pins that AsBatch does not
// re-wrap an operator that already batches.
func TestAsBatch_NativeBatchOperatorReturnedUnchanged(t *testing.T) {
	cat := newMockCatalog(t)
	scan := mustPlan(t, "from users", cat, nil, nil)
	native, ok := scan.(BatchOperator)
	if !ok {
		t.Fatalf("scan is not a BatchOperator: %T", scan)
	}
	if got := AsBatch(scan); got != native {
		t.Fatalf("AsBatch returned %T, want the native operator", got)
	}
}

// TestAsBatch_WrapsPerRowOperator pins that a per-row operator is wrapped in the
// adapter rather than claimed as a native batch source.
func TestAsBatch_WrapsPerRowOperator(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(t, `from users | filter status == "active" | select { id, name }`, cat, nil, nil)
	if _, ok := plan.(BatchOperator); ok {
		t.Fatalf("project plan unexpectedly batches: %T", plan)
	}
	if _, ok := AsBatch(plan).(*batchAdapter); !ok {
		t.Fatalf("AsBatch returned %T, want *batchAdapter", AsBatch(plan))
	}
}

// TestScanNextBatchYieldsPage pins that the scan batches natively: its first
// NextBatch returns the whole page's rows in one call.
func TestScanNextBatchYieldsPage(t *testing.T) {
	cat := newMockCatalog(t)
	scan := mustPlan(t, "from users", cat, nil, nil)
	bo := AsBatch(scan)
	ctx := context.Background()
	if err := bo.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = bo.Close() }()

	b, err := bo.NextBatch(ctx)
	if err != nil {
		t.Fatalf("NextBatch: %v", err)
	}
	if len(b.Rows) != 4 {
		t.Fatalf("first batch rows = %d, want 4 (the whole page)", len(b.Rows))
	}
}

// TestScanNextBatchMatchesNext pins that a bare scan drains identically through
// the batch seam and through Next.
func TestScanNextBatchMatchesNext(t *testing.T) {
	cat := newMockCatalog(t)
	want := drainPlanRows(t, mustPlan(t, "from users", cat, nil, nil))
	got := drainPlanBatch(t, mustPlan(t, "from users", cat, nil, nil))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("batch drain = %v, want %v", got, want)
	}
}

// TestBatchDrainMatchesRowDrain pins that a plan with per-row operators on top
// of the scan drains identically through the batch adapter and through Next.
func TestBatchDrainMatchesRowDrain(t *testing.T) {
	cat := newMockCatalog(t)
	const query = `from users | filter age >= 18 | select { id, name } | sort { -id } | take 3`
	want := drainPlanRows(t, mustPlan(t, query, cat, nil, nil))
	got := drainPlanBatch(t, mustPlan(t, query, cat, nil, nil))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("batch drain = %v, want %v", got, want)
	}
}
