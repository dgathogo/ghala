package engine

import (
	"context"
	"testing"
)

func TestPRQLExpressiveness_CTEJoinCompositeAggWindowGroupPipeline(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	for _, stmt := range []string{
		`create table users { id = int primary_key, name = text not_null, active = bool not_null }`,
		`create table sales { id = int primary_key, user_id = int not_null, dept = text not_null, amount = int not_null }`,
		`insert users [
			{ id = 1, name = "Alice", active = true },
			{ id = 2, name = "Bob", active = false },
			{ id = 3, name = "Carol", active = true }
		]`,
		`insert sales [
			{ id = 1, user_id = 1, dept = "eng", amount = 100 },
			{ id = 2, user_id = 1, dept = "eng", amount = 200 },
			{ id = 3, user_id = 2, dept = "eng", amount = 50 },
			{ id = 4, user_id = 3, dept = "ops", amount = 300 },
			{ id = 5, user_id = 3, dept = "ops", amount = 500 }
		]`,
	} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}

	// 1. let-bound CTE in join
	t.Run("let_cte_in_join", func(t *testing.T) {
		q := `
let active_users = (from users | filter active == true)
from sales
| join active_users (this.user_id == active_users.id)
| aggregate { total = sum sales.amount }
`
		rows := collectQueryRows(t, db, ctx, q)
		if len(rows) != 1 || rows[0][0] != int64(1100) {
			t.Fatalf("CTE join total = %v, want [[1100]]", rows)
		}
	})

	// 2. Composite expression over aggregates
	t.Run("composite_aggregate_expr", func(t *testing.T) {
		q := `
from sales
| group dept (
    aggregate {
      spread = (max amount) - (min amount),
      avg_calc = (sum amount) / (count this)
    }
  )
| sort dept
`
		rows := collectQueryRows(t, db, ctx, q)
		if len(rows) != 2 {
			t.Fatalf("expected 2 groups, got %v", rows)
		}
		// eng: amounts 100,200,50 -> spread=150
		if rows[0][0] != "eng" || rows[0][1] != int64(150) {
			t.Fatalf("eng row = %v, want [eng 150 ...]", rows[0])
		}
		// ops: amounts 300,500 -> spread=200, avg_calc=400
		if rows[1][0] != "ops" || rows[1][1] != int64(200) {
			t.Fatalf("ops row = %v, want [ops 200 ...]", rows[1])
		}
	})

	// 3. Composite expression over window functions
	t.Run("composite_window_expr", func(t *testing.T) {
		q := `
from sales
| filter dept == "ops"
| sort id
| derive { diff = amount - (lag amount) }
| select { id, diff }
`
		rows := collectQueryRows(t, db, ctx, q)
		if len(rows) != 2 {
			t.Fatalf("expected 2 rows, got %v", rows)
		}
		if rows[0][1] != nil || rows[1][1] != int64(200) {
			t.Fatalf("window diff rows = %v, want [[4 <nil>] [5 200]]", rows)
		}
	})

	// 4. Multi-step pipeline body inside group
	t.Run("group_pipeline_body", func(t *testing.T) {
		q := `
from sales
| group dept (
    filter amount >= 100
    | aggregate { total = sum amount }
  )
| sort dept
`
		rows := collectQueryRows(t, db, ctx, q)
		if len(rows) != 2 {
			t.Fatalf("expected 2 groups, got %v", rows)
		}
		if rows[0][0] != "eng" || rows[0][1] != int64(300) {
			t.Fatalf("eng filtered total = %v, want [eng 300]", rows[0])
		}
		if rows[1][0] != "ops" || rows[1][1] != int64(800) {
			t.Fatalf("ops filtered total = %v, want [ops 800]", rows[1])
		}
	})
}

func collectQueryRows(t *testing.T, db *Database, ctx context.Context, query string) [][]any {
	t.Helper()
	op, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = op.Close() }()
	var out [][]any
	for {
		tup, err := op.Next(ctx)
		if err != nil {
			break
		}
		cp := make([]any, len(tup.Values))
		copy(cp, tup.Values)
		out = append(out, cp)
	}
	return out
}
