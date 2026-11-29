package engine

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/exec"
)

// fakeOp is a stand-in exec.Operator for exercising planCache directly.
type fakeOp struct{ id int }

func (f *fakeOp) Init(context.Context) error                { return nil }
func (f *fakeOp) Next(context.Context) (*exec.Tuple, error) { return nil, io.EOF }
func (f *fakeOp) Close() error                              { return nil }
func (f *fakeOp) Schema() []string                          { return nil }

func TestPlanCache_TakeAndPut(t *testing.T) {
	c := &planCache{entries: make(map[planCacheKey]*planEntry)}
	a := &fakeOp{id: 1}

	// A miss before anything is cached.
	if _, ok := c.takeEntry("q", 1, nil); ok {
		t.Fatal("take on an empty cache returned ok")
	}

	c.putEntry(planCacheKey{text: "q", epoch: 1}, newPlanEntry(a, nil, nil, nil))
	got, ok := c.takeEntry("q", 1, nil)
	if !ok || got.plan != exec.Operator(a) {
		t.Fatalf("take after put = (%v, %v), want the cached plan", got, ok)
	}
	// take removes the entry, so a second take misses (one execution at a time).
	if _, ok := c.takeEntry("q", 1, nil); ok {
		t.Fatal("take returned the same plan twice without an intervening put")
	}

	// A different epoch (DDL) and different parameters are misses.
	c.putEntry(planCacheKey{text: "q", epoch: 1}, newPlanEntry(a, nil, nil, nil))
	if _, ok := c.takeEntry("q", 2, nil); ok {
		t.Fatal("take matched across an epoch change")
	}
	if _, ok := c.takeEntry("q", 1, []any{int64(1)}); ok {
		t.Fatal("take matched a different parameter binding")
	}

	// A put for a key that already holds a plan keeps the incumbent.
	c.putEntry(planCacheKey{text: "q", epoch: 1}, newPlanEntry(a, nil, nil, nil))
	b := &fakeOp{id: 2}
	c.putEntry(planCacheKey{text: "q", epoch: 1}, newPlanEntry(b, nil, nil, nil))
	if got, _ := c.takeEntry("q", 1, nil); got.plan != exec.Operator(a) {
		t.Fatalf("surplus put displaced the incumbent: got %v, want the first plan", got)
	}
}

func TestPlanCache_BoundEvicts(t *testing.T) {
	c := &planCache{entries: make(map[planCacheKey]*planEntry)}
	for i := range planCacheBound {
		c.putEntry(planCacheKey{text: "q", epoch: uint64(i)}, newPlanEntry(&fakeOp{id: i}, nil, nil, nil))
	}
	if len(c.entries) > planCacheBound {
		t.Fatalf("cache grew past its bound: %d", len(c.entries))
	}
	c.putEntry(planCacheKey{text: "q", epoch: planCacheBound}, newPlanEntry(&fakeOp{id: planCacheBound}, nil, nil, nil))
	if len(c.entries) > planCacheBound {
		t.Fatalf("cache exceeded its bound after eviction: %d", len(c.entries))
	}
}

// pcIDs opens, drains, and closes a `select { id }` query, returning the ids.
func pcIDs(t *testing.T, db *Database, query string) []int64 {
	t.Helper()
	ctx := t.Context()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()
	var ids []int64
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	return ids
}

func equalIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestPlanCache_ReusesBuiltPlanAcrossExecutions(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: "a" }, { id: 2, v: "b" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	const q = "from t | select { id, v }"

	run := func() exec.Operator {
		plan, err := db.Query(ctx, q)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for {
			_, err := plan.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("next: %v", err)
			}
		}
		if err := plan.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		return plan.(*gatedPlan).UnwrapOperator()
	}

	first := run()
	second := run()
	if first != second {
		t.Fatal("second identical query did not reuse the built plan")
	}
}

func TestPlanCache_ReusedPlanSeesNewRows(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1 }, { id: 2 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	const q = "from t | sort { id } | select { id }"

	if got := pcIDs(t, db, q); !equalIDs(got, []int64{1, 2}) {
		t.Fatalf("first run = %v, want [1 2]", got)
	}
	// A reused plan must re-scan: the second run reflects the new row.
	if _, err := db.Exec(ctx, `insert t [ { id: 3 } ]`); err != nil {
		t.Fatalf("insert 3: %v", err)
	}
	if got := pcIDs(t, db, q); !equalIDs(got, []int64{1, 2, 3}) {
		t.Fatalf("second run = %v, want [1 2 3] (reused plan must re-scan)", got)
	}
}

func TestPlanCache_DDLInvalidates(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	const q = "from t | select { id, v }"

	first := planPointer(t, db, q)
	// DDL advances the epoch: the cached plan must not be served.
	if _, err := db.Exec(ctx, `create index idx_v on t { v }`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	second := planPointer(t, db, q)
	if first == second {
		t.Fatal("plan reused across a DDL epoch change")
	}
}

// planPointer runs a query to completion and returns the identity of its built plan.
func planPointer(t *testing.T, db *Database, query string) exec.Operator {
	t.Helper()
	ctx := t.Context()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	for {
		_, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
	}
	if err := plan.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return plan.(*gatedPlan).UnwrapOperator()
}

func TestPlanCache_SyntheticTableNotCached(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	const q = `from information_schema.telemetry | select { metric_name, value }`
	plan, err := db.Query(ctx, q)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	for {
		_, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
	}
	_ = plan.Close()

	db.planCache.mu.Lock()
	n := len(db.planCache.entries)
	db.planCache.mu.Unlock()
	if n != 0 {
		t.Fatalf("an information_schema query populated the plan cache (%d entries); it must not be cached", n)
	}
}

// TestPlanCache_CacheabilityByShape pins which plan shapes the cache serves: a
// join or a set operation over stable user tables is cacheable (its plan is
// reused), while a query over a synthetic table is not.
func TestPlanCache_CacheabilityByShape(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	for _, ddl := range []string{
		`create table users { id = int primary_key, name = text }`,
		`create table orders { oid = int primary_key, user_id = int, amount = int }`,
		`create table a { id = int primary_key }`,
		`create table b { id = int primary_key }`,
	} {
		if _, err := db.Exec(ctx, ddl); err != nil {
			t.Fatalf("exec %q: %v", ddl, err)
		}
	}

	reused := func(q string) bool {
		return planPointer(t, db, q) == planPointer(t, db, q)
	}

	if !reused("from users | join orders (id == orders.user_id) | select { name, orders.amount }") {
		t.Error("join over user tables was not reused; its plan must be cacheable")
	}
	if !reused("from a | append b | select { id }") {
		t.Error("set operation over user tables was not reused; its plan must be cacheable")
	}
}

func TestPlanCache_ConcurrentExecutions(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1 }, { id: 2 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	const q = "from t | sort { id } | select { id }"

	// Concurrent executions of the same query must never share a built plan:
	// each takes the idle tree or builds its own. Run under -race.
	const goroutines = 8
	const iterations = 50
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range iterations {
				plan, err := db.Query(ctx, q)
				if err != nil {
					t.Errorf("query: %v", err)
					return
				}
				var ids []int64
				for {
					tup, err := plan.Next(ctx)
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						t.Errorf("next: %v", err)
						_ = plan.Close()
						return
					}
					ids = append(ids, tup.Values[0].(int64))
				}
				_ = plan.Close()
				if !equalIDs(ids, []int64{1, 2}) {
					t.Errorf("concurrent run = %v, want [1 2]", ids)
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestPlanCache_ConcurrentWithDDL pins that query compilation, plan-cache
// lookup, and plan building run under the shared read gate, so concurrent DDL
// (creating/dropping indexes) neither races table metadata reads nor poisons
// the plan cache with a stale epoch. Run under -race.
func TestPlanCache_ConcurrentWithDDL(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, v: 10 }, { id: 2, v: 20 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	const q = "from t | filter v == 10 | select { id }"

	const iters = 30
	var wg sync.WaitGroup
	wg.Go(func() {
		for range iters {
			if _, err := db.Exec(ctx, `create index idx_v on t { v }`); err != nil {
				t.Errorf("create index: %v", err)
				return
			}
			if _, err := db.Exec(ctx, `drop index idx_v`); err != nil {
				t.Errorf("drop index: %v", err)
				return
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			for range iters * 2 {
				plan, err := db.Query(ctx, q)
				if err != nil {
					t.Errorf("query: %v", err)
					return
				}
				var ids []int64
				for {
					tup, err := plan.Next(ctx)
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						t.Errorf("next: %v", err)
						_ = plan.Close()
						return
					}
					ids = append(ids, tup.Values[0].(int64))
				}
				_ = plan.Close()
				if !equalIDs(ids, []int64{1}) {
					t.Errorf("got %v, want [1]", ids)
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestPlanCache_InvalidatesOnDataGrowth pins that significant table growth
// (2x or more) invalidates a cached physical plan so cost-based join and scan
// decisions re-plan for the new cardinality.
func TestPlanCache_InvalidatesOnDataGrowth(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1 }, { id: 2 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	const q = "from t | select { id }"

	first := planPointer(t, db, q)
	// Grow table from 2 rows to 10 rows (5x growth -> must re-plan).
	const grow = `insert t [ { id: 3 }, { id: 4 }, { id: 5 }, { id: 6 }, { id: 7 }, { id: 8 }, { id: 9 }, { id: 10 } ]`
	if _, err := db.Exec(ctx, grow); err != nil {
		t.Fatalf("grow: %v", err)
	}
	second := planPointer(t, db, q)
	if first == second {
		t.Fatal("cached plan was reused despite 5x table growth")
	}
}

// TestPlanCache_ClonesParamsAndAdaptsToNewBinding pins that mutating a caller's
// parameter slice after put does not corrupt cached-plan matching, and that a
// new parameter binding replaces a cold incumbent rather than missing forever.
func TestPlanCache_ClonesParamsAndAdaptsToNewBinding(t *testing.T) {
	c := &planCache{entries: make(map[planCacheKey]*planEntry)}
	a := &fakeOp{id: 1}
	b := &fakeOp{id: 2}

	p := []any{int64(1)}
	key := planCacheKey{text: "q", epoch: 1}
	c.putEntry(key, newPlanEntry(a, p, nil, nil))
	p[0] = int64(999) // caller mutates its slice after put

	if got, ok := c.takeEntry("q", 1, []any{int64(1)}); !ok || got.plan != exec.Operator(a) {
		t.Fatalf("take after caller slice mutation = (%v, %v), want cached plan a", got, ok)
	}

	// Put binding [1], then put a newer binding [2]: the new binding should
	// become cached rather than being dropped forever.
	c.putEntry(key, newPlanEntry(a, []any{int64(1)}, nil, nil))
	c.putEntry(key, newPlanEntry(b, []any{int64(2)}, nil, nil))
	if got, ok := c.takeEntry("q", 1, []any{int64(2)}); !ok || got.plan != exec.Operator(b) {
		t.Fatalf("take for updated binding [2] = (%v, %v), want plan b", got, ok)
	}
}
