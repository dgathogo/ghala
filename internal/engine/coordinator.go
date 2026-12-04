package engine

import (
	"context"
	"errors"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/table"
	"ghala.dev/internal/typemap"
)

// cachedPipeline couples a compiled pipeline with the catalog epoch it was
// compiled against. The entry is served only while that epoch matches the
// current one; entries from older epochs stay cached and simply miss, so DDL
// invalidates without discarding the whole cache.
type cachedPipeline struct {
	epoch    uint64
	pipeline *prql.Pipeline
}

// cachedStatements mirrors cachedPipeline for ExecStatements inputs (DML, DDL,
// and admin statement lists), caching parsed statements per epoch.
type cachedStatements struct {
	epoch uint64
	stmts []prql.ParsedStatement
}

// cachedLowered couples a lowered statement list with the catalog epoch it was
// lowered against, mirroring cachedPipeline for ExecStatements inputs. It is
// served only while that epoch matches, so DDL retires entries without
// discarding the whole cache.
type cachedLowered struct {
	epoch uint64
	stmts []prql.Statement
}

// catalogEpoch returns the current catalog epoch, or 0 when there is no catalog.
func (db *Database) catalogEpoch() uint64 {
	if db.cat == nil {
		return 0
	}
	return db.cat.Epoch()
}

// loweredStatements returns the cached lowered statements for query when they
// were lowered against the current catalog epoch.
func (db *Database) loweredStatements(query string, epoch uint64) ([]prql.Statement, bool) {
	db.stmtCacheMu.RLock()
	c, ok := db.loweredCache[query]
	db.stmtCacheMu.RUnlock()
	if ok && c.epoch == epoch {
		return c.stmts, true
	}
	return nil, false
}

// storeLoweredStatements caches the lowered statements for query against epoch.
func (db *Database) storeLoweredStatements(query string, epoch uint64, stmts []prql.Statement) {
	db.stmtCacheMu.Lock()
	evictStmtCacheLocked(&db.loweredCache)
	db.loweredCache[query] = cachedLowered{epoch: epoch, stmts: stmts}
	db.stmtCacheMu.Unlock()
}

// compilePipelineCached returns a compiled pipeline for the query text,
// reusing the cached compile when the current catalog epoch matches the
// epoch the cache entry was built against. This skips tokenization, parsing,
// and semantic resolution entirely for repeated queries (the dominant OLTP
// pattern), while DDL retires only the entries it can affect.
func (db *Database) compilePipelineCached(query string) (*prql.Pipeline, error) {
	currentEpoch := db.catalogEpoch()

	db.stmtCacheMu.RLock()
	c, ok := db.stmtCache[query]
	db.stmtCacheMu.RUnlock()
	if ok && c.epoch == currentEpoch {
		return c.pipeline, nil
	}

	p, err := prql.CompileQuery(query, typemap.NewSchemaProvider(db.provider, db.cat))
	if err != nil {
		return nil, err
	}

	db.stmtCacheMu.Lock()
	evictStmtCacheLocked(&db.stmtCache)
	db.stmtCache[query] = cachedPipeline{epoch: currentEpoch, pipeline: p}
	db.stmtCacheMu.Unlock()

	return p, nil
}

// parseStatementsCached mirrors compilePipelineCached for ExecStatements
// inputs (DML, DDL, and admin statement lists). Parsed statements are
// read-only during execution: lowering resolves them against the live catalog
// one at a time.
func (db *Database) parseStatementsCached(query string) ([]prql.ParsedStatement, error) {
	currentEpoch := db.catalogEpoch()

	db.stmtCacheMu.RLock()
	c, ok := db.stmtListCache[query]
	db.stmtCacheMu.RUnlock()
	if ok && c.epoch == currentEpoch {
		return c.stmts, nil
	}

	stmts, err := prql.ParseStatements(query)
	if err != nil {
		return nil, err
	}

	db.stmtCacheMu.Lock()
	evictStmtCacheLocked(&db.stmtListCache)
	db.stmtListCache[query] = cachedStatements{epoch: currentEpoch, stmts: stmts}
	db.stmtCacheMu.Unlock()

	return stmts, nil
}

// evictStmtCacheLocked drops one arbitrary entry when the cache reaches its
// 512-entry bound, avoiding unbounded growth from unique query texts.
// stmtCacheMu must already be held for writing.
func evictStmtCacheLocked[T any](cache *map[string]T) {
	if len(*cache) >= 512 {
		for k := range *cache {
			delete(*cache, k)
			break
		}
	}
}

// Query compiles and executes a PRQL query pipeline, returning the Volcano operator plan.
func (db *Database) Query(ctx context.Context, query string, params ...any) (exec.Operator, error) {
	return db.query(ctx, query, params, db.provider, true)
}

// query builds and initializes a query plan over the given provider. When
// holdGate is true the plan runs under the shared read gate — released when
// the plan is closed or exhausted — so a reader never observes a concurrent
// apply burst. Callers executing inside a transaction pass holdGate=false:
// the transaction's staged state is visible only through its own provider,
// and staging never mutates committed pages, so no exclusion is needed.
func (db *Database) query(
	ctx context.Context,
	query string,
	params []any,
	provider table.Provider,
	holdGate bool,
) (exec.Operator, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}

	// Acquire the shared read gate before compilation, plan-cache lookup, and
	// plan building. DDL holds the exclusive gate while mutating catalog
	// and table metadata (Indexes, ColumnMeta, Schema) and advancing the epoch;
	// holding the shared gate from compile through Init guarantees a consistent
	// epoch, race-free metadata reads, and no stale plan-cache poisoning.
	var gateRelease func()
	if holdGate {
		var gerr error
		gateRelease, gerr = db.gate.acquireReadContext(ctx, db.busyTimeout)
		if gerr != nil {
			return nil, gerr
		}
	}
	releaseOnErr := func() {
		if gateRelease != nil {
			gateRelease()
		}
	}

	p, err := db.compilePipelineCached(query)
	if err != nil {
		releaseOnErr()
		if errors.Is(err, ErrTableNotFound) {
			return nil, ErrTableNotFound
		}
		return nil, err
	}

	// `explain` returns the plan text as a one-column result instead of
	// executing the pipeline. `explain analyze` executes it first and annotates
	// the plan with per-operator actual rows and wall time.
	if p.Explain {
		defer releaseOnErr()
		if p.Analyze {
			return explainAnalyzeOperator(ctx, p, provider, params)
		}
		return explainOperator(p, provider, params)
	}

	// The commit-snapshot read path reuses a cached physical plan: a repeated
	// query (the dominant OLTP pattern) skips BuildPlan's planning and operator
	// allocation. A transaction's staged view has a per-transaction provider and
	// is never cached. Reuse is keyed by (text, epoch) and matched on parameters,
	// and the cache is a pure optimization — a miss just builds fresh.
	if holdGate {
		cacheable := db.planCacheable(p)
		epoch := db.catalogEpoch()
		var (
			entry  *planEntry
			plan   exec.Operator
			sess   *table.SessionSet
			reused bool
		)
		if cacheable {
			entry, reused = db.planCache.takeEntry(query, epoch, params)
			if reused {
				plan = entry.plan
				sess = entry.sessions
			}
		}
		var rowSnaps []tableRowSnap
		if !reused {
			sess = newSessionSetIfNeeded(p)
			built, err := exec.BuildPlanWithSessions(p, provider, params, sess)
			if err != nil {
				gateRelease()
				return nil, err
			}
			plan = built
			if cacheable {
				// Snapshot row counts before plan.Init acquires table read locks via
				// SessionSet, avoiding recursive RLock re-entry if a writer/checkpoint waits.
				rowSnaps = db.snapshotPipelineRows(p, provider)
			}
		}
		if err := plan.Init(ctx); err != nil {
			_ = plan.Close()
			if sess != nil {
				sess.Close()
			}
			gateRelease()
			return nil, err
		}
		gp := &gatedPlan{
			Operator: plan,
			batch:    exec.AsBatch(plan),
			sessions: sess,
			release:  gateRelease,
		}
		if cacheable {
			if entry == nil {
				entry = newPlanEntry(plan, params, sess, rowSnaps)
			}
			gp.cache = &db.planCache
			gp.cacheKey = planCacheKey{text: query, epoch: epoch}
			gp.cacheEntry = entry
		}
		return gp, nil
	}

	// The transaction path holds no read gate (staging never mutates committed
	// pages), but a query that reads one table twice still shares one read session
	// per table across its operators, so a self-join inside a transaction does not
	// re-enter a table's read lock. The transaction serializes writers with its
	// writer mutex and closes open streams before any apply, so the session locks
	// release before a mutation runs.
	sess := newSessionSetIfNeeded(p)
	plan, err := exec.BuildPlanWithSessions(p, provider, params, sess)
	if err != nil {
		return nil, err
	}
	if err := plan.Init(ctx); err != nil {
		_ = plan.Close()
		if sess != nil {
			sess.Close()
		}
		return nil, err
	}
	return &gatedPlan{Operator: plan, batch: exec.AsBatch(plan), sessions: sess}, nil
}

// newSessionSetIfNeeded returns a read-session set only for a pipeline that
// reads one table through more than one scan — a self-join or a re-reading set
// operation. Those are the only shapes where a query holds a table's read lock
// more than once and so can re-enter it; every other shape keeps its per-scan
// locks and pays nothing for sessions.
func newSessionSetIfNeeded(p *prql.Pipeline) *table.SessionSet {
	if pipelineReadsSameTableTwice(p) {
		return table.NewSessionSet()
	}
	return nil
}

// pipelineReadsSameTableTwice reports whether p scans any one table through more
// than one source: its own source, a join's table, a subquery's sources, or a
// set operation's relation.
func pipelineReadsSameTableTwice(p *prql.Pipeline) bool {
	if p == nil {
		return false
	}
	// A pipeline that reads only one source cannot read a table twice; skip the
	// duplicate check's allocation on the common single-table read.
	if sourceCount(p) < 2 {
		return false
	}
	seen := make(map[string]struct{})
	var walk func(*prql.Pipeline) bool
	walk = func(pl *prql.Pipeline) bool {
		if pl == nil {
			return false
		}
		if pl.Source != "" {
			if _, dup := seen[pl.Source]; dup {
				return true
			}
			seen[pl.Source] = struct{}{}
		}
		if pl.Subquery != nil && walk(pl.Subquery) {
			return true
		}
		for _, t := range pl.Transforms {
			switch tr := t.(type) {
			case *prql.Join:
				if _, dup := seen[tr.Table]; dup {
					return true
				}
				seen[tr.Table] = struct{}{}
			case *prql.SetOp:
				if tr.Relation != nil && walk(tr.Relation) {
					return true
				}
			}
		}
		return false
	}
	return walk(p)
}

// sourceCount counts the table reads in p (its source, join tables, subquery
// sources, and set-operation relations) without allocating.
func sourceCount(p *prql.Pipeline) int {
	if p == nil {
		return 0
	}
	n := 0
	if p.Source != "" {
		n++
	}
	n += sourceCount(p.Subquery)
	for _, t := range p.Transforms {
		switch tr := t.(type) {
		case *prql.Join:
			n++
		case *prql.SetOp:
			n += sourceCount(tr.Relation)
		}
	}
	return n
}

// explainOperator builds a one-column, one-row operator carrying the textual
// execution plan for p.
func explainOperator(
	p *prql.Pipeline,
	provider table.Provider,
	params []any,
) (exec.Operator, error) {
	text, err := exec.ExplainPlan(p, provider, params)
	if err != nil {
		return nil, err
	}
	return planTextOperator(text)
}

// explainAnalyzeOperator executes p and builds a one-column, one-row operator
// carrying the plan text annotated with per-operator actual rows and wall time.
func explainAnalyzeOperator(
	ctx context.Context,
	p *prql.Pipeline,
	provider table.Provider,
	params []any,
) (exec.Operator, error) {
	sessions := newSessionSetIfNeeded(p)
	if sessions != nil {
		defer sessions.Close()
	}
	text, err := exec.ExplainAnalyzeWithSessions(ctx, p, provider, params, sessions)
	if err != nil {
		return nil, err
	}
	return planTextOperator(text)
}

// planTextOperator wraps plan text as a one-column, one-row result.
func planTextOperator(text string) (exec.Operator, error) {
	cols := []prql.Column{{Name: "plan"}}
	rows := [][]prql.Expr{{&prql.Literal{Value: text, Type: prql.TypeText}}}
	op := exec.NewValuesOperator(cols, rows, nil)
	if err := op.Init(context.Background()); err != nil {
		return nil, err
	}
	return op, nil
}

// queryReturning executes a single DML statement that carries a `returning`
// clause and returns a plan over the affected rows. handled is false when the
// query is not such a statement, so the caller falls back to the pipeline path.
func (db *Database) queryReturning(
	ctx context.Context,
	query string,
	params []any,
	activeTx **Tx,
	readOnly bool,
) (exec.Operator, bool, error) {
	if db.IsClosed() {
		return nil, false, ErrDatabaseClosed
	}
	if err := exec.CheckContext(ctx); err != nil {
		return nil, false, err
	}
	stmts, err := db.parseStatementsCached(query)
	if err != nil {
		// Not a statement list the DML path handles; fall through so the
		// pipeline path reports the parse error.
		return nil, false, nil //nolint:nilerr // handled=false defers the error
	}
	if len(stmts) != 1 || !stmts[0].ReturnsRows() {
		return nil, false, nil
	}

	var lowered prql.Statement
	if activeTx == nil || *activeTx == nil {
		release, gerr := db.gate.acquireReadContext(ctx, db.busyTimeout)
		if gerr != nil {
			return nil, true, gerr
		}
		lowered, err = prql.NewCompiler().Lower(stmts[0], typemap.NewSchemaProvider(db.provider, db.cat))
		release()
	} else {
		lowered, err = prql.NewCompiler().Lower(stmts[0], typemap.NewSchemaProvider(db.provider, db.cat))
	}
	if err != nil {
		return nil, true, err
	}

	var ret dmlReturning
	if _, err := db.executeSingleStmtWithMode(ctx, activeTx, lowered, params, nil, &ret, readOnly); err != nil {
		return nil, true, err
	}
	op, err := returningOperator(ret.columns, ret.rows)
	return op, true, err
}

// returningOperator builds a one-shot plan over the rows a DML `returning`
// clause produced. The rows are already evaluated, so each value is wrapped in
// a literal the values operator yields verbatim.
func returningOperator(columns []string, rows [][]any) (exec.Operator, error) {
	cols := make([]prql.Column, len(columns))
	for i, c := range columns {
		cols[i] = prql.Column{Name: c}
	}
	exprRows := make([][]prql.Expr, len(rows))
	for i, r := range rows {
		exprRows[i] = make([]prql.Expr, len(r))
		for j, v := range r {
			exprRows[i][j] = &prql.Literal{Value: v}
		}
	}
	op := exec.NewValuesOperator(cols, exprRows, nil)
	if err := op.Init(context.Background()); err != nil {
		return nil, err
	}
	return op, nil
}
