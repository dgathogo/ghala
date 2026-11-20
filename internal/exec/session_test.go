package exec

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// initAndDrain initializes a plan, runs onInit once the operators have opened
// their read sessions, drains every row, and closes the plan.
func initAndDrain(t *testing.T, plan Operator, onInit func()) [][]any {
	t.Helper()
	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if onInit != nil {
		onInit()
	}
	var out [][]any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		out = append(out, append([]any(nil), tup.Values...))
	}
	if err := plan.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return out
}

// buildWithSessions resolves and builds a plan wired with the given read-session
// set.
func buildWithSessions(
	t *testing.T,
	query string,
	provider table.Provider,
	sess *table.SessionSet,
) Operator {
	t.Helper()
	p := mustResolve(t, query, provider, nil)
	plan, err := BuildPlanWithSessions(p, provider, nil, sess)
	if err != nil {
		t.Fatalf("BuildPlanWithSessions %q: %v", query, err)
	}
	return plan
}

// TestSessions_IndexJoinMatchesUnsessioned pins that a session-backed index join
// returns exactly the rows the unsessioned plan does. The join is over a large
// indexed inner, so the dispatcher chooses the index join and exercises the
// probe's shared read session: one session for the outer scan's table and one
// for the probed table, released when the stream ends.
func TestSessions_IndexJoinMatchesUnsessioned(t *testing.T) {
	provider := newIndexedJoinBenchCatalog(t, 128, 2048)
	const query = `from users | join orders (id == orders.user_id) | select { id, name, orders.price } | sort { id }`

	want := drainPlanRows(t, mustPlan(t, query, provider, nil, nil))

	sess := table.NewSessionSet()
	plan := buildWithSessions(t, query, provider, sess)
	got := initAndDrain(t, plan, func() {
		if n := sess.OpenCount(); n != 2 {
			t.Errorf("open sessions after Init = %d, want 2 (users and orders)", n)
		}
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sessioned index join = %d rows, want %d matching the unsessioned plan", len(got), len(want))
	}
	sess.Close()
	if n := sess.OpenCount(); n != 0 {
		t.Fatalf("open sessions after Close = %d, want 0", n)
	}
}

// TestSessions_SelfJoinSharesOneSession pins the T1.2 property end to end: a
// self-join scans and probes one table, so its whole plan holds one read session
// for that table — not one per side — and the join returns the reference rows.
func TestSessions_SelfJoinSharesOneSession(t *testing.T) {
	users, orders := joinTables(t, true)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": users, "orders": orders}}
	const query = `from users | join o=users (id == o.id) | select { id, o.name } | sort { id }`

	want := drainPlanRows(t, mustPlan(t, query, provider, nil, nil))

	sess := table.NewSessionSet()
	plan := buildWithSessions(t, query, provider, sess)
	got := initAndDrain(t, plan, func() {
		if n := sess.OpenCount(); n != 1 {
			t.Errorf("open sessions for a self-join = %d, want 1 (both sides share one lock)", n)
		}
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("self-join = %v, want %v", got, want)
	}
	sess.Close()
}
