package engine

import (
	"reflect"
	"slices"
	"sync"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// planCacheBound caps the number of distinct reusable plans so unbounded query
// texts cannot grow the cache without limit. Eviction is arbitrary, matching the
// statement caches.
const planCacheBound = 512

// planCacheable reports whether the physical plan built for p may be reused. It
// is false when p reads any table the provider does not serve from its stable
// set: an information_schema or catalog view is rendered fresh on every
// GetTable, so a cached plan would pin a stale view. A pipeline over user tables
// (or an inline relation literal) is cacheable.
func (db *Database) planCacheable(p *prql.Pipeline) bool {
	if p == nil || db.provider == nil {
		return false
	}
	if p.Subquery != nil && !db.planCacheable(p.Subquery) {
		return false
	}
	if p.Source != "" && !db.provider.stableTable(p.Source) {
		return false
	}
	for _, t := range p.Transforms {
		switch tr := t.(type) {
		case *prql.Join:
			if !db.provider.stableTable(tr.Table) {
				return false
			}
		case *prql.SetOp:
			if tr.Relation != nil && !db.planCacheable(tr.Relation) {
				return false
			}
		}
	}
	return true
}

// planCacheKey identifies a reusable physical plan within one catalog epoch. DDL
// advances the epoch, so a cached plan is never served across a schema change;
// the query text distinguishes plans built from different pipelines (and, within
// a text, the binding is checked separately by parameter equality).
type planCacheKey struct {
	text  string
	epoch uint64
}

// planCache holds at most one idle, fully-built operator tree per key. A tree is
// handed to one execution at a time — take removes it, put restores it — so
// concurrent executions of the same query never share mutable operator state;
// each either takes the idle tree or builds its own. A plan built for one
// parameter binding is never reused for another: the binding is compared by
// value.
//
// The cache is a pure optimization: a miss simply builds a fresh plan, so the
// result of a query never depends on whether its plan was cached. It applies
// only to the commit-snapshot read path (db.query with holdGate), never to a
// transaction's staged view, whose provider differs per transaction.
type planCache struct {
	mu      sync.Mutex
	entries map[planCacheKey]*planEntry
}

// tableRowSnap records a table view and its live row count at plan-build time
// so planCache.take can detect significant DML growth/shrinkage (≥2x) and
// trigger a re-plan without thrashing on small incremental writes.
type tableRowSnap struct {
	view table.View
	rows int
}

// snapshotPipelineRows captures the current live row count of every stable
// table referenced by p.
func (db *Database) snapshotPipelineRows(p *prql.Pipeline, provider table.Provider) []tableRowSnap {
	if p == nil || provider == nil {
		return nil
	}
	var snaps []tableRowSnap
	add := func(name string) {
		if name == "" {
			return
		}
		v, err := provider.GetTable(name)
		if err != nil || v == nil {
			return
		}
		snaps = append(snaps, tableRowSnap{view: v, rows: v.RowCount()})
	}
	var walk func(*prql.Pipeline)
	walk = func(pl *prql.Pipeline) {
		if pl == nil {
			return
		}
		if pl.Subquery != nil {
			walk(pl.Subquery)
		}
		add(pl.Source)
		for _, t := range pl.Transforms {
			switch tr := t.(type) {
			case *prql.Join:
				add(tr.Table)
			case *prql.SetOp:
				walk(tr.Relation)
			}
		}
	}
	walk(p)
	return snaps
}

// rowsDrifted reports whether any table's live row count has changed by at
// least 2x (or crossed between empty and non-empty) since the plan was built.
func rowsDrifted(snaps []tableRowSnap) bool {
	for _, s := range snaps {
		cur := s.view.RowCount()
		if s.rows == 0 {
			if cur > 0 {
				return true
			}
			continue
		}
		if cur >= s.rows*2 || cur*2 <= s.rows {
			return true
		}
	}
	return false
}

type planEntry struct {
	params []any
	plan   exec.Operator
	// sessions is the read-session set bound into the plan's operators. It is
	// idle (empty) between executions and re-armed by the plan's Init, so a
	// reused plan holds no read lock while idle.
	sessions *table.SessionSet
	// snaps records the referenced tables' row counts at plan-build time.
	snaps []tableRowSnap
}

// take returns the idle plan cached for (text, epoch) when its bound parameters
// equal params and no referenced table has drifted significantly in size,
// removing it from the cache so the caller owns it until it calls put.
func (c *planCache) take(text string, epoch uint64, params []any) (exec.Operator, *table.SessionSet, bool) {
	key := planCacheKey{text: text, epoch: epoch}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil || !reflect.DeepEqual(e.params, params) {
		return nil, nil, false
	}
	delete(c.entries, key)
	if rowsDrifted(e.snaps) {
		return nil, nil, false
	}
	return e.plan, e.sessions, true
}

// put returns a plan for (text, epoch) to the cache. When the key already holds
// a plan with the same parameters it is kept (a concurrent take raced ahead);
// when the parameters differ the newer binding replaces the incumbent so
// parameterized queries adapt to changing hot bindings rather than missing
// forever. params is cloned so caller mutations cannot corrupt future matches.
func (c *planCache) put(
	text string,
	epoch uint64,
	params []any,
	plan exec.Operator,
	sessions *table.SessionSet,
	snaps []tableRowSnap,
) {
	if plan == nil {
		return
	}
	key := planCacheKey{text: text, epoch: epoch}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, exists := c.entries[key]; exists && reflect.DeepEqual(existing.params, params) {
		return
	}
	if _, exists := c.entries[key]; !exists {
		// Purge stale-epoch entries first so DDL never leaves dead plans pinned.
		for k := range c.entries {
			if k.epoch < epoch {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= planCacheBound {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	var clonedParams []any
	if params != nil {
		clonedParams = slices.Clone(params)
	}
	c.entries[key] = &planEntry{
		params:   clonedParams,
		plan:     plan,
		sessions: sessions,
		snaps:    snaps,
	}
}
