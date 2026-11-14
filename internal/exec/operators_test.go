package exec

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestOperatorsLifecycle(t *testing.T) {
	cat := newMockCatalog(t)
	tbl, err := cat.GetTable("users")
	if err != nil {
		t.Fatalf("get table error: %v", err)
	}

	ctx := context.Background()

	// 1. TableScan Operator
	scan := NewTableScanOperator("users", tbl)
	if len(scan.Schema()) != 5 {
		t.Errorf("schema mismatch: %v", scan.Schema())
	}
	emptyScan := NewTableScanOperator("empty", nil)
	if emptyScan.Schema() != nil {
		t.Errorf("expected nil schema for nil table")
	}
	_ = scan.Init(ctx)
	_ = scan.Close()

	// 2. Limit with Offset
	limitOp := NewLimitOperator(scan, 2, 1)
	if len(limitOp.Schema()) != 5 {
		t.Errorf("limit schema mismatch: %v", limitOp.Schema())
	}
	if err := limitOp.Init(ctx); err != nil {
		t.Fatalf("limit init error: %v", err)
	}
	defer func() { _ = limitOp.Close() }()

	var limitRows []*Tuple
	for {
		tup, err := limitOp.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("limit next error: %v", err)
		}
		limitRows = append(limitRows, tup.Clone())
	}
	// Skipped 1 (Alice), took 2 (Bob, Charlie)
	if len(limitRows) != 2 {
		t.Fatalf("expected 2 limit rows, got %d", len(limitRows))
	}
	if limitRows[0].Values[1] != "Bob" || limitRows[1].Values[1] != "Charlie" {
		t.Errorf("unexpected rows after offset: %v, %v", limitRows[0].Values, limitRows[1].Values)
	}

	// 3. Sort Operator Schema and Close
	sortOp := NewSortOperator(scan, []prql.SortField{
		{Expr: &prql.ColumnRef{Index: 0, Name: "id"}, Desc: false},
	})
	if len(sortOp.Schema()) != 5 {
		t.Errorf("sort schema mismatch: %v", sortOp.Schema())
	}
	_ = sortOp.Init(ctx)
	_ = sortOp.Close()

	// 4. Project Operator Close
	projOp := NewProjectOperator(
		scan,
		[]prql.Expr{&prql.ColumnRef{Index: 0, Name: "id"}},
		[]string{"id"},
		nil,
	)
	_ = projOp.Init(ctx)
	_ = projOp.Close()

	// 5. Filter Operator Close
	filtOp := NewFilterOperator(scan, &prql.Literal{Value: true, Type: prql.TypeBool}, nil)
	_ = filtOp.Init(ctx)
	_ = filtOp.Close()
}

func TestOperators_ContextCancellation(t *testing.T) {
	cat := newMockCatalog(t)
	tbl, err := cat.GetTable("users")
	if err != nil {
		t.Fatalf("get table error: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel context

	t.Run("TableScanOperator_CancelledContext", func(t *testing.T) {
		scan := NewTableScanOperator("users", tbl)
		if err := scan.Init(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Init, got: %v", err)
		}
		_, err := scan.Next(canceledCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Next, got: %v", err)
		}
	})

	t.Run("FilterOperator_CancelledContext", func(t *testing.T) {
		scan := NewTableScanOperator("users", tbl)
		filt := NewFilterOperator(scan, &prql.Literal{Value: true, Type: prql.TypeBool}, nil)
		if err := filt.Init(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Init, got: %v", err)
		}
		_, err := filt.Next(canceledCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Next, got: %v", err)
		}
	})

	t.Run("ProjectOperator_CancelledContext", func(t *testing.T) {
		scan := NewTableScanOperator("users", tbl)
		proj := NewProjectOperator(
			scan,
			[]prql.Expr{&prql.ColumnRef{Index: 0, Name: "id"}},
			[]string{"id"},
			nil,
		)
		if err := proj.Init(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Init, got: %v", err)
		}
		_, err := proj.Next(canceledCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Next, got: %v", err)
		}
	})

	t.Run("SortOperator_CancelledContext", func(t *testing.T) {
		scan := NewTableScanOperator("users", tbl)
		sortOp := NewSortOperator(scan, []prql.SortField{
			{Expr: &prql.ColumnRef{Index: 0, Name: "id"}, Desc: false},
		})
		if err := sortOp.Init(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Init, got: %v", err)
		}
		_, err := sortOp.Next(canceledCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Next, got: %v", err)
		}
	})

	t.Run("LimitOperator_CancelledContext", func(t *testing.T) {
		scan := NewTableScanOperator("users", tbl)
		limitOp := NewLimitOperator(scan, 2, 1)
		if err := limitOp.Init(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Init, got: %v", err)
		}
		_, err := limitOp.Next(canceledCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Next, got: %v", err)
		}
	})

	t.Run("IndexScanOperator_CancelledContext", func(t *testing.T) {
		idxScan := NewIndexScanOperator(
			"users", "idx_users_id",
			&prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt},
			token.TokenEq, int64(1), tbl,
		)
		if err := idxScan.Init(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Init, got: %v", err)
		}
		_, err := idxScan.Next(canceledCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Next, got: %v", err)
		}
	})

	t.Run("NestedLoopJoinOperator_CancelledContext", func(t *testing.T) {
		outerScan := NewTableScanOperator("users", tbl)
		innerScan := NewTableScanOperator("users", tbl)
		joinOp, err := NewNestedLoopJoinOperator(
			outerScan,
			innerScan,
			"users",
			&prql.Literal{Value: true, Type: prql.TypeBool},
			"inner",
			nil,
		)
		if err != nil {
			t.Fatalf("NewNestedLoopJoinOperator failed: %v", err)
		}
		if err := joinOp.Init(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Init, got: %v", err)
		}
		_, err = joinOp.Next(canceledCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Next, got: %v", err)
		}
	})
}

func TestSortOperator_SchwartzianTransform(t *testing.T) {
	cat := newMockCatalog(t)
	tbl, err := cat.GetTable("users")
	if err != nil {
		t.Fatalf("get table error: %v", err)
	}

	ctx := context.Background()

	// Sort by age DESC, id ASC
	scan := NewTableScanOperator("users", tbl)
	sortOp := NewSortOperator(scan, []prql.SortField{
		{Expr: &prql.ColumnRef{Index: 2, Name: "age"}, Desc: true},
		{Expr: &prql.ColumnRef{Index: 0, Name: "id"}, Desc: false},
	})

	if err := sortOp.Init(ctx); err != nil {
		t.Fatalf("sort init failed: %v", err)
	}

	var results []*Tuple
	for {
		tup, err := sortOp.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("sort next failed: %v", err)
		}
		results = append(results, tup)
	}

	if len(results) != 4 {
		t.Fatalf("expected 4 results, got %d", len(results))
	}

	// Verify descending order by age: 40 (Diana), 30 (Alice), 25 (Charlie), 17 (Bob)
	age0, _ := results[0].Values[2].(int64)
	age1, _ := results[1].Values[2].(int64)
	age2, _ := results[2].Values[2].(int64)
	age3, _ := results[3].Values[2].(int64)

	if age0 != 40 || age1 != 30 || age2 != 25 || age3 != 17 {
		t.Fatalf("results not properly sorted descending: %d, %d, %d, %d", age0, age1, age2, age3)
	}
}

// TestSortOperator_TieBreakAndStability pins the two properties the flat-key
// sort transform must preserve: a secondary field breaks ties on the primary
// field, and with no tie-break the sort is stable (equal rows keep their input
// order).
func TestSortOperator_TieBreakAndStability(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id", "tag"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "tag", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(3), "b"},
			{int64(1), "a"},
			{int64(2), "a"},
			{int64(4), "c"},
		},
	)
	ctx := context.Background()

	sorted := func(fields []prql.SortField) [][2]any {
		op := NewSortOperator(NewTableScanOperator("t", tbl), fields)
		if err := op.Init(ctx); err != nil {
			t.Fatalf("init: %v", err)
		}
		var got [][2]any
		for {
			tup, err := op.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("next: %v", err)
			}
			got = append(got, [2]any{tup.Values[0], tup.Values[1]})
		}
		return got
	}

	// tag ASC, id DESC: the secondary key breaks the "a" tie (ids 2 then 1).
	got := sorted([]prql.SortField{
		{Expr: &prql.ColumnRef{Index: 1, Name: "tag"}, Desc: false},
		{Expr: &prql.ColumnRef{Index: 0, Name: "id"}, Desc: true},
	})
	want := [][2]any{
		{int64(2), "a"}, {int64(1), "a"}, {int64(3), "b"}, {int64(4), "c"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tag ASC, id DESC: got %v, want %v", got, want)
	}

	// tag ASC only: the "a" tie keeps stable (input) order, ids 1 then 2.
	got = sorted([]prql.SortField{
		{Expr: &prql.ColumnRef{Index: 1, Name: "tag"}, Desc: false},
	})
	want = [][2]any{
		{int64(1), "a"}, {int64(2), "a"}, {int64(3), "b"}, {int64(4), "c"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tag ASC (stable): got %v, want %v", got, want)
	}
}
