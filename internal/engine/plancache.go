package engine

import (
	"reflect"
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

type planEntry struct {
	params []any
	plan   exec.Operator
	// sessions is the read-session set bound into the plan's operators. It is
	// idle (empty) between executions and re-armed by the plan's Init, so a
	// reused plan holds no read lock while idle.
	sessions *table.SessionSet
}

// take returns the idle plan cached for (text, epoch) when its bound parameters
// equal params, removing it from the cache so the caller owns it until it calls
// put. ok is false when no matching plan is cached.
func (c *planCache) take(text string, epoch uint64, params []any) (exec.Operator, *table.SessionSet, bool) {
	key := planCacheKey{text: text, epoch: epoch}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil || !reflect.DeepEqual(e.params, params) {
		return nil, nil, false
	}
	delete(c.entries, key)
	return e.plan, e.sessions, true
}

// put returns a plan taken for (text, epoch) to the cache. When the key already
// holds a plan it is kept (a concurrent take raced ahead), and the surplus plan
// is dropped rather than displacing the live one.
func (c *planCache) put(text string, epoch uint64, params []any, plan exec.Operator, sessions *table.SessionSet) {
	if plan == nil {
		return
	}
	key := planCacheKey{text: text, epoch: epoch}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; exists {
		return
	}
	if len(c.entries) >= planCacheBound {
		for k := range c.entries {
			delete(c.entries, k)
			break
		}
	}
	c.entries[key] = &planEntry{params: params, plan: plan, sessions: sessions}
}
