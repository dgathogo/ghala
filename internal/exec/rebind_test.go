package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestRebindParams_IndexLookupHitAndMiss(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeVarchar, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{"k1", "alpha"},
			{"k2", "beta"},
		},
	)
	registerIndex(t, tbl, 0, "pk_items")
	cat := &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}

	plan := mustPlan(
		t,
		`from items | filter id == $1 | select { id, name }`,
		cat, nil, []any{"k1"},
	)

	drain := func(p Operator) []string {
		ctx := context.Background()
		if err := p.Init(ctx); err != nil {
			t.Fatalf("Init: %v", err)
		}
		var out []string
		for {
			tup, err := p.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			out = append(out, tup.Values[0].(string)+":"+tup.Values[1].(string))
		}
		_ = p.Close()
		return out
	}

	got1 := drain(plan)
	if len(got1) != 1 || got1[0] != "k1:alpha" {
		t.Fatalf("initial run = %v, want [k1:alpha]", got1)
	}

	if !RebindParams(plan, []any{"k2"}) {
		t.Fatal("RebindParams returned false for k2")
	}
	got2 := drain(plan)
	if len(got2) != 1 || got2[0] != "k2:beta" {
		t.Fatalf("rebound k2 = %v, want [k2:beta]", got2)
	}

	if !RebindParams(plan, []any{"missing"}) {
		t.Fatal("RebindParams returned false for missing")
	}
	got3 := drain(plan)
	if len(got3) != 0 {
		t.Fatalf("rebound missing = %v, want []", got3)
	}

	if RebindParams(plan, []any{nil}) {
		t.Fatal("RebindParams(nil) = true, want false so planner falls back safely")
	}
}

func TestRebindParams_RejectsJoinAggregateAndParamLimit(t *testing.T) {
	tbl := newIndexGroupTable(t, false)
	cat := &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}

	aggPlan := mustPlan(t, `from items | group {tag} (aggregate { total = sum score })`, cat, nil, nil)
	if RebindParams(aggPlan, nil) {
		t.Fatal("expected RebindParams=false for HashAggregate plan")
	}

	joinPlan := mustPlan(t, `from items | join items (tag == items.tag)`, cat, nil, nil)
	if RebindParams(joinPlan, nil) {
		t.Fatal("expected RebindParams=false for Join plan")
	}

	limPlan := mustPlan(t, `from items | take $1`, cat, nil, []any{int64(2)})
	if RebindParams(limPlan, []any{int64(3)}) {
		t.Fatal("expected RebindParams=false for parameterized LimitOperator")
	}

	// Literal limit stays rebindable when child is rebindable.
	litLimPlan := mustPlan(
		t,
		`from items | filter tag == $1 | take 2`,
		cat,
		nil,
		[]any{"jazz"},
	)
	if !RebindParams(litLimPlan, []any{"rock"}) {
		t.Fatal("expected RebindParams=true for literal take over index scan")
	}
}
