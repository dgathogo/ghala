package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/stmt"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/typemap"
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
		gateRelease = db.gate.acquireRead()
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
			plan   exec.Operator
			sess   *table.SessionSet
			reused bool
		)
		if cacheable {
			plan, sess, reused = db.planCache.take(query, epoch, params)
		}
		if !reused {
			sess = newSessionSetIfNeeded(p)
			built, err := exec.BuildPlanWithSessions(p, provider, params, sess)
			if err != nil {
				gateRelease()
				return nil, err
			}
			plan = built
		}
		if err := plan.Init(ctx); err != nil {
			_ = plan.Close()
			if sess != nil {
				sess.Close()
			}
			gateRelease()
			return nil, err
		}
		// The plan's release drops the read gate and (when a query reads one table
		// twice) every shared read session, exactly once, on exhaustion or Close.
		release := gateRelease
		if sess != nil {
			release = func() {
				sess.Close()
				gateRelease()
			}
		}
		gp := &gatedPlan{
			Operator: plan,
			batch:    exec.AsBatch(plan),
			release:  release,
		}
		if cacheable {
			snaps := db.snapshotPipelineRows(p, provider)
			gp.recycle = func() { db.planCache.put(query, epoch, params, plan, sess, snaps) }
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
	release := func() {}
	if sess != nil {
		release = func() { sess.Close() }
	}
	return &gatedPlan{Operator: plan, batch: exec.AsBatch(plan), release: release}, nil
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
		release := db.gate.acquireRead()
		lowered, err = prql.NewCompiler().Lower(stmts[0], typemap.NewSchemaProvider(db.provider, db.cat))
		release()
	} else {
		lowered, err = prql.NewCompiler().Lower(stmts[0], typemap.NewSchemaProvider(db.provider, db.cat))
	}
	if err != nil {
		return nil, true, err
	}

	var ret dmlReturning
	if _, err := db.executeSingleStmt(ctx, activeTx, lowered, params, nil, &ret); err != nil {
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

// Exec executes one or more PRQL statements outside an explicit transaction.
func (db *Database) Exec(ctx context.Context, query string, params ...any) (int64, error) {
	if db.IsClosed() {
		return 0, ErrDatabaseClosed
	}
	if err := exec.CheckContext(ctx); err != nil {
		return 0, err
	}
	var nilTx *Tx
	affected, _, err := db.ExecStatements(ctx, &nilTx, query, params)
	return affected, err
}

// ExecStatements executes statements with an active transaction pointer (which
// can be modified by begin/commit/rollback). It returns the total rows affected
// and the identity value generated by the last insert, if any.
func (db *Database) ExecStatements(
	ctx context.Context,
	activeTx **Tx,
	query string,
	params []any,
) (int64, int64, error) {
	if err := exec.CheckContext(ctx); err != nil {
		return 0, 0, err
	}

	// A repeated statement (the dominant OLTP pattern) reuses its lowered form,
	// skipping schema resolution, expression resolution, and the fresh
	// compilation environment.
	epoch := db.catalogEpoch()
	if lowered, ok := db.loweredStatements(query, epoch); ok {
		return db.execLowered(ctx, activeTx, lowered, params)
	}

	stmts, err := db.parseStatementsCached(query)
	if err != nil {
		return 0, 0, err
	}

	// Lower each statement against the live catalog immediately before
	// executing it, so DDL from an earlier statement is visible to the schema
	// resolution of a later one.
	schema := typemap.NewSchemaProvider(db.provider, db.cat)
	compiler := prql.NewCompiler()
	var lowered []prql.Statement
	var totalAffected int64
	var lastInsertID int64
	for _, stmt := range stmts {
		if err := exec.CheckContext(ctx); err != nil {
			return 0, 0, err
		}
		var l prql.Statement
		if activeTx == nil || *activeTx == nil {
			release := db.gate.acquireRead()
			l, err = compiler.Lower(stmt, schema)
			release()
		} else {
			l, err = compiler.Lower(stmt, schema)
		}
		if err != nil {
			return 0, 0, err
		}
		// A `let` binds into the compiler's environment and produces no
		// executable statement.
		if _, ok := l.(*prql.LetStmt); ok {
			continue
		}
		lowered = append(lowered, l)
		lastInsertID = 0
		affected, err := db.executeSingleStmt(ctx, activeTx, l, params, &lastInsertID, nil)
		if err != nil {
			return 0, 0, err
		}
		totalAffected += affected
	}

	// Cache the lowered list only when the script left the catalog unchanged: a
	// DDL statement bumps the epoch, so a list whose later statements resolved
	// against the pre-DDL catalog must not be reused.
	if db.catalogEpoch() == epoch {
		db.storeLoweredStatements(query, epoch, lowered)
	}

	return totalAffected, lastInsertID, nil
}

// execLowered executes a pre-lowered statement list, returning the total rows
// affected and the identity value generated by the last insert, if any.
func (db *Database) execLowered(
	ctx context.Context,
	activeTx **Tx,
	lowered []prql.Statement,
	params []any,
) (int64, int64, error) {
	var totalAffected int64
	var lastInsertID int64
	for _, l := range lowered {
		if err := exec.CheckContext(ctx); err != nil {
			return 0, 0, err
		}
		lastInsertID = 0
		affected, err := db.executeSingleStmt(ctx, activeTx, l, params, &lastInsertID, nil)
		if err != nil {
			return 0, 0, err
		}
		totalAffected += affected
	}
	return totalAffected, lastInsertID, nil
}

// isDDLStatement reports whether the statement is data definition. DDL
// auto-commits: it never runs inside a transaction.
func isDDLStatement(stmt prql.Statement) bool {
	switch stmt.(type) {
	case *prql.CreateTableStmt, *prql.CreateEnumStmt, *prql.CreateTypeStmt,
		*prql.CreateIndexStmt, *prql.AlterTableStmt, *prql.DropStmt, *prql.ImportTableStmt:
		return true
	}
	return false
}

// primaryKeyColumns returns the names of a new table's primary-key columns, in
// declaration order. It returns nil when the table declares no primary key.
func primaryKeyColumns(cols []prql.ColumnDef) []string {
	var out []string
	for _, c := range cols {
		if c.PrimaryKey {
			out = append(out, c.Name)
		}
	}
	return out
}

// newDMLExecutor builds the mutation executor for one statement — the single
// construction path for DML. The provider decides the durability mode: a
// staged provider stages the statement's changes into the workspace for
// commit-time apply; the caller owns the apply, the WAL framing, and the
// commit mark.
func (db *Database) newDMLExecutor(provider table.Provider) *stmt.DMLExecutor {
	dml := stmt.NewDMLExecutor(provider)
	dml.Catalog = db.cat
	return dml
}

// dmlReturning carries the projected rows of a DML statement's `returning`
// clause out of executeSingleStmt for the query path. A nil pointer means the
// caller does not want the rows (the Exec path).
type dmlReturning struct {
	columns []string
	rows    [][]any
}

func (db *Database) executeSingleStmt(
	ctx context.Context,
	activeTx **Tx,
	st prql.Statement,
	params []any,
	lastInsertID *int64,
	ret *dmlReturning,
) (int64, error) {
	txID := db.nextTxID.Add(1)
	var currentTx *Tx
	if activeTx != nil && *activeTx != nil {
		currentTx = *activeTx
		txID = currentTx.txID
	}

	// DDL auto-commits: a DDL statement inside an open transaction implicitly
	// commits the transaction first, then runs as its own autocommit
	// statement. The transaction's earlier work becomes durable before the
	// DDL executes; a failed DDL leaves that work committed and the session
	// back in autocommit. DDL is never staged, overlaid, or rolled back.
	if currentTx != nil && isDDLStatement(st) {
		if err := currentTx.commitForDDL(); err != nil {
			return 0, err
		}
		if activeTx != nil {
			*activeTx = nil
		}
		currentTx = nil
		txID = db.nextTxID.Add(1)
	}

	// A transaction that ended mid-script (its own DDL's implicit commit, or a
	// concurrent Commit) must not silently execute further statements inside
	// itself: heal to autocommit instead.
	if currentTx != nil && currentTx.IsClosed() {
		if activeTx != nil {
			*activeTx = nil
		}
		currentTx = nil
		txID = db.nextTxID.Add(1)
	}

	// A statement inside a transaction invalidates the transaction's open read
	// streams first: their table read locks must be released before the
	// statement's mutations take write locks, or the statement deadlocks
	// against its own open cursor.
	if currentTx != nil {
		currentTx.invalidatePlans()
	}

	// Writers serialize on the writer mutex: an open transaction already
	// holds it from BeginTx — re-acquiring would deadlock — so only autocommit
	// mutations acquire here, per statement. The admin begin statement
	// acquires inside its own case because ownership transfers to the new
	// transaction instead of being released at statement end.
	var releaseWriter func()
	if currentTx == nil {
		needsWriter := false
		switch st.(type) {
		case *prql.CreateTableStmt, *prql.CreateEnumStmt, *prql.CreateTypeStmt,
			*prql.CreateIndexStmt, *prql.AlterTableStmt, *prql.DropStmt,
			*prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt, *prql.ImportTableStmt:
			needsWriter = true
		}
		if needsWriter {
			release, werr := db.acquireWriterContext(ctx)
			if werr != nil {
				return 0, werr
			}
			releaseWriter = release
			// The DML autocommit path releases the writer lock explicitly before
			// the commit barrier (so concurrent commits can batch it) and nils
			// releaseWriter; the guard keeps the deferred release from firing
			// twice.
			defer func() {
				if releaseWriter != nil {
					releaseWriter()
				}
			}()
		}
	}

	// DDL mutates committed structure (catalog pages, index trees, the
	// CREATE TABLE bootstrap page), so it also takes the exclusive reader
	// gate for the statement: readers must never observe half-applied
	// structure. DML does not take the gate here — its staged changes are
	// invisible to readers, and the apply burst takes the gate when the
	// committed pages actually change.
	if currentTx == nil && releaseWriter != nil {
		switch st.(type) {
		case *prql.CreateTableStmt, *prql.CreateEnumStmt, *prql.CreateTypeStmt,
			*prql.CreateIndexStmt, *prql.AlterTableStmt, *prql.DropStmt, *prql.ImportTableStmt:
			release, gerr := db.gate.acquireWriteContext(ctx, db.busyTimeout)
			if gerr != nil {
				return 0, gerr
			}
			defer release()
		}
	}

	switch s := st.(type) {
	case *prql.CreateTableStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		_, existed := db.cat.GetTableByName(s.Name)
		dll := stmt.NewDDLExecutor(db.cat, db.walWriter, db.pageIO(), txID)
		dll.NextPageID = db.allocateUserPage
		if err := dll.Execute(s); err != nil {
			return 0, err
		}
		// `create table if not exists` on a live table is a no-op: the runtime
		// table and its indexes are already registered, so rebuilding would drop
		// them (and re-creating the primary-key index would collide).
		if existed {
			return 0, nil
		}

		cols := make([]string, len(s.Columns))
		colMetas := make([]table.ColumnMeta, len(s.Columns))
		for i, col := range s.Columns {
			typeID, err := typemap.ToStorage(db.cat, col.Type, col.TypeName)
			if err != nil {
				return 0, err
			}
			def, err := stmt.ColumnDefaultFromExpr(col.Default)
			if err != nil {
				return 0, err
			}
			cols[i] = col.Name
			colMetas[i] = table.MetaFromCatalog(
				db.cat,
				col.Name,
				typeID,
				!col.NotNull && !col.PrimaryKey,
				col.PrimaryKey,
				col.AutoIncrement,
				def,
				col.CheckText,
			)
		}
		newTable := table.NewTableWithMeta(cols, colMetas)
		if tbl, ok := db.cat.GetTableByName(s.Name); ok {
			newTable.SetRootPageID(tbl.RootPageID)
		}
		newTable.SetPool(db.pool)
		newTable.SetHeapAllocator(func() (uint32, error) {
			return db.allocateUserPage(), nil
		})
		db.provider.addTable(s.Name, newTable)

		// Build the implicit primary-key index so `filter pk == $1` is an index
		// lookup rather than a full scan. The table is empty here, so the build is
		// trivial; later writes maintain the tree. The index is non-unique: the
		// primary key's uniqueness is enforced by the workspace's key map, and a
		// unique index here would re-check every insert against the tree.
		if pkCols := primaryKeyColumns(s.Columns); len(pkCols) > 0 {
			pkTxID := db.nextTxID.Add(1)
			idxDDL := stmt.NewDDLExecutor(db.cat, db.walWriter, db.pageIO(), pkTxID)
			idxDDL.Provider = db.provider
			idxDDL.NextPageID = db.allocateUserPage
			if err := idxDDL.Execute(&prql.CreateIndexStmt{
				Name:    stmt.PrimaryKeyIndexName(s.Name),
				Table:   s.Name,
				Columns: pkCols,
			}); err != nil {
				return 0, err
			}
		}

		if db.walWriter == nil && db.fm != nil {
			_ = db.cat.Save(db.fm)
		}
		return 0, nil

	case *prql.AlterTableStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		if s.Rename != nil {
			if s.Rename.Column != "" {
				return db.executeAlterRenameColumn(s, txID)
			}
			return db.executeAlterRenameTable(s, txID)
		}
		if s.Drop != "" {
			return db.executeAlterDropColumn(s, txID)
		}

		alterDDL := stmt.NewDDLExecutor(db.cat, db.walWriter, db.pageIO(), txID)
		alterDDL.Provider = db.provider
		alterDDL.NextPageID = db.allocateUserPage
		if err := alterDDL.Execute(s); err != nil {
			return 0, err
		}
		if db.walWriter == nil && db.fm != nil {
			_ = db.cat.Save(db.fm)
		}
		// Reflect the new column in the live table so inserts and reads see it.
		// Existing rows were written with the shorter schema and read NULL for
		// the new column.
		if tbl, ok := db.cat.GetTableByName(s.Table); ok {
			cols, _ := db.cat.GetColumnsByTableID(tbl.TableID)
			if len(cols) > 0 {
				last := cols[len(cols)-1]
				meta := table.MetaFromCatalog(
					db.cat,
					db.cat.ColumnName(&last),
					last.TypeID,
					last.IsNullable,
					last.IsPrimary,
					last.IsAutoIncrement,
					last.Default,
					last.Check,
				)
				if phys, perr := db.provider.GetPhysical(s.Table); perr == nil {
					phys.AddColumn(meta)
				}
			}
		}
		return 0, nil

	case *prql.CreateEnumStmt, *prql.CreateTypeStmt, *prql.CreateIndexStmt, *prql.DropStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		var droppedPages []uint32
		var droppedName string
		if drop, ok := s.(*prql.DropStmt); ok && drop.Kind == "table" {
			if tbl, ok := db.cat.GetTableByName(drop.Name); ok {
				droppedName = drop.Name
				if tbl.RootPageID != 0 {
					droppedPages = append(droppedPages, tbl.RootPageID)
				}
				if phys, perr := db.provider.GetPhysical(drop.Name); perr == nil {
					phys.ReadLock()
					for _, pid := range phys.HeapPageIDs() {
						if uint32(pid) != tbl.RootPageID && pid != 0 {
							droppedPages = append(droppedPages, uint32(pid))
						}
					}
					for _, idx := range phys.Indexes() {
						if tr := phys.IndexTree(idx.Name); tr != nil {
							droppedPages = append(droppedPages, tr.PageIDs()...)
						}
					}
					phys.ReadUnlock()
					for _, pid := range phys.OverflowPageIDs() {
						if pid != 0 {
							droppedPages = append(droppedPages, uint32(pid))
						}
					}
				}
			}
		}
		dropDDL := stmt.NewDDLExecutor(db.cat, db.walWriter, db.pageIO(), txID)
		dropDDL.Provider = db.provider
		dropDDL.NextPageID = db.allocateUserPage
		if err := dropDDL.Execute(s); err != nil {
			return 0, err
		}
		if len(dropDDL.DroppedIndexPages) > 0 {
			db.orphans.Orphan(dropDDL.DroppedIndexPages...)
		}
		if len(droppedPages) > 0 {
			db.orphans.Orphan(droppedPages...)
		}
		if droppedName != "" {
			// Evict the dropped table from the runtime provider so it stops
			// serving queries and its heap image is not flushed over the
			// sweep at close.
			db.provider.mu.Lock()
			delete(db.provider.tables, droppedName)
			db.provider.mu.Unlock()
		}
		if db.walWriter == nil && db.fm != nil {
			_ = db.cat.Save(db.fm)
		}
		return 0, nil

	case *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
		// The statement stages into a workspace: the transaction's own when one
		// is open (applied at commit), or a statement-scoped workspace for
		// autocommit (applied immediately below). Staging reads committed state
		// and mutates only transaction-local memory, so it needs neither the
		// reader gate nor db.mu — the writer mutex already freezes committed
		// state, which is what makes the staged constraint checks valid.
		var ws *table.Workspace
		var provider table.Provider
		if currentTx != nil {
			ws = currentTx.ws
			provider = currentTx.stagedProvider()
		} else {
			ws = table.NewWorkspaceWithLimit(db.cat, db.stagedRowLimit)
			provider = table.StagedProvider(db.provider, ws)
		}

		sp := ws.Savepoint()
		dml := db.newDMLExecutor(provider)
		res, err := dml.ExecuteContext(ctx, st, params...)
		if err != nil {
			ws.RollbackTo(sp)
			if errors.Is(err, exec.ErrConstraintViolation) {
				return 0, ErrConstraintViolation
			}
			return 0, err
		}
		if lastInsertID != nil {
			*lastInsertID = dml.LastInsertID
		}
		if ret != nil {
			ret.columns = dml.ReturningColumns
			ret.rows = dml.ReturningRows
		}
		// A failed statement leaves the workspace untouched (nothing was
		// applied), so discarding it is the whole rollback.

		if currentTx != nil {
			db.maybeCheckpointSweep(false)
			return res, nil // applied by the transaction's Commit
		}

		// Autocommit: apply the staged changes under the exclusive reader
		// gate — the apply burst is the only window in which committed pages
		// change. Lock order: writerMu → gate → db.mu → table → pool.
		release, gerr := db.gate.acquireWriteContext(ctx, db.busyTimeout)
		if gerr != nil {
			return 0, gerr
			// The workspace is discarded on return; nothing was applied.
		}
		var markLSN uint64
		framed := false
		func() {
			defer release()
			var applied []table.AppliedTable
			db.mu.Lock()
			if db.closed {
				db.mu.Unlock()
				err = ErrDatabaseClosed
				return
			}
			applied, aerr := ws.Apply()
			if aerr != nil {
				rerr := revertApplied(db, applied)
				db.mu.Unlock()
				err = errors.Join(aerr, rerr)
				return
			}
			if db.walWriter != nil {
				var ferr error
				framed, ferr = frameApplied(db.walWriter, txID, applied)
				if ferr != nil {
					rerr := revertApplied(db, applied)
					db.mu.Unlock()
					err = errors.Join(ferr, rerr)
					return
				}
			}
			// Keep db.mu held across writeCommitMark so Close cannot tear down
			// walWriter between frameApplied and the commit mark.
			if db.walWriter != nil && framed {
				var cerr error
				markLSN, cerr = writeCommitMark(db.walWriter, txID)
				if cerr != nil {
					rerr := revertApplied(db, applied)
					db.mu.Unlock()
					err = errors.Join(cerr, rerr)
					return
				}
			}
			db.mu.Unlock()
		}()
		if err != nil {
			if errors.Is(err, exec.ErrConstraintViolation) {
				return 0, ErrConstraintViolation
			}
			return 0, err
		}

		// Checkpoint while the writer lock is still held: the checkpoint reads
		// page images and must not race a concurrent apply.
		db.maybeCheckpointSweep(false)

		// Release the writer lock before the barrier so concurrent commits can
		// batch it: the commit mark is written, so the statement's outcome is
		// decided and only its durability is pending.
		if releaseWriter != nil {
			releaseWriter()
			releaseWriter = nil
		}
		if framed && db.commitBarrierEnabled() {
			if derr := db.commitGroup.waitDurable(db.walWriter, markLSN); derr != nil {
				return 0, derr
			}
		}
		return res, nil

	case *prql.AdminStmt:
		switch s.Kind {
		case "checkpoint":
			// Hold the shared reader gate across checkpoint (lock order:
			// gate -> db.mu) so it never overlaps an in-flight apply/commit/
			// revert burst, while still allowing non-blocking rejection when a
			// transaction is merely staging.
			releaseGate := db.gate.acquireRead()
			defer releaseGate()
			db.mu.Lock()
			defer db.mu.Unlock()
			return 0, db.forcedCheckpoint()

		case "backup":
			// A backup checkpoints and copies the base file, so it must run in
			// autocommit: an open transaction holds the writer mutex and its
			// staged changes are not part of committed state.
			if currentTx != nil {
				return 0, ErrTransactionActive
			}
			dest := s.Name
			if s.ParamIndex > 0 {
				if s.ParamIndex > len(params) {
					return 0, fmt.Errorf("%w: backup path parameter $%d is not bound",
						ErrInvalidBackupPath, s.ParamIndex)
				}
				p, ok := params[s.ParamIndex-1].(string)
				if !ok {
					return 0, fmt.Errorf("%w: backup path parameter $%d is %T, want string",
						ErrInvalidBackupPath, s.ParamIndex, params[s.ParamIndex-1])
				}
				dest = p
			}
			return 0, db.backupTo(dest)

		case "flush":
			// Hold the shared reader gate across flush (lock order: gate ->
			// db.mu) so flush never syncs WAL frames or flushes pages belonging
			// to an uncommitted apply burst, while still permitting flush while
			// another transaction is only staging in its workspace.
			releaseGate := db.gate.acquireRead()
			defer releaseGate()
			db.mu.Lock()
			defer db.mu.Unlock()
			// Make the WAL durable first: the tripwire admits only pages whose
			// WAL frame is durable, and under deferred durability the last
			// commit did not flush the log. Flush writes every dirty page whose
			// WAL frame is durable and fsyncs the base file, without truncating
			// the log (that is checkpoint's job).
			if db.walWriter != nil {
				if err := db.walWriter.Sync(); err != nil {
					return 0, err
				}
			}
			if db.pool != nil {
				if err := db.pool.FlushAllDurable(); err != nil {
					return 0, err
				}
			}
			if db.fm != nil {
				return 0, db.fm.Sync()
			}
			return 0, nil

		case "begin":
			if currentTx != nil {
				return 0, ErrTransactionActive
			}
			// Writer-slot ownership transfers to the transaction on success: the
			// tx releases it at Commit/Rollback.
			_, werr := db.acquireWriterContext(ctx)
			if werr != nil {
				return 0, werr
			}
			db.mu.Lock()
			newTx := db.beginTxWithID(db.nextTxID.Add(1))
			if activeTx != nil {
				*activeTx = newTx
			}
			db.mu.Unlock()
			return 0, nil

		case "commit":
			if currentTx == nil {
				return 0, ErrNoTransaction
			}
			err := currentTx.Commit()
			if activeTx != nil {
				*activeTx = nil
			}
			return 0, err

		case "rollback":
			if currentTx == nil {
				return 0, ErrNoTransaction
			}
			err := currentTx.Rollback()
			if activeTx != nil {
				*activeTx = nil
			}
			return 0, err

		case "savepoint":
			if currentTx == nil {
				return 0, ErrNoTransaction
			}
			return 0, currentTx.Savepoint(s.Name)

		case "rollback_to":
			if currentTx == nil {
				return 0, ErrNoTransaction
			}
			return 0, currentTx.RollbackTo(s.Name)

		default:
			return 0, ErrUnsupportedAdminStmt
		}

	case *prql.ImportTableStmt:
		return db.executeImport(s, txID)

	default:
		return 0, errors.New("cannot execute query with Exec, use Query instead")
	}
}
