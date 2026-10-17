package engine

import (
	"context"
	"errors"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/stmt"
	"github.com/dgathogo/zenithdb/internal/table"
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

// compilePipelineCached returns a compiled pipeline for the query text,
// reusing the cached compile when the current catalog epoch matches the
// epoch the cache entry was built against. This skips tokenization, parsing,
// and semantic resolution entirely for repeated queries (the dominant OLTP
// pattern), while DDL retires only the entries it can affect.
func (db *Database) compilePipelineCached(query string) (*prql.Pipeline, error) {
	currentEpoch := uint64(0)
	if db.cat != nil {
		currentEpoch = db.cat.Epoch()
	}

	db.stmtCacheMu.RLock()
	c, ok := db.stmtCache[query]
	db.stmtCacheMu.RUnlock()
	if ok && c.epoch == currentEpoch {
		return c.pipeline, nil
	}

	p, err := prql.CompilePipeline(query, exec.NewSchemaProvider(db.provider, db.cat))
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
	currentEpoch := uint64(0)
	if db.cat != nil {
		currentEpoch = db.cat.Epoch()
	}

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
	return db.query(ctx, query, params, true)
}

// query builds and initializes a query plan. When holdGate is true the plan
// runs under the shared read gate — released when the plan is closed or
// exhausted — so a reader never observes a concurrent writer's uncommitted
// rows. Callers executing inside a transaction that already holds the gate
// exclusively pass holdGate=false; taking the shared lock again would
// deadlock.
func (db *Database) query(
	ctx context.Context,
	query string,
	params []any,
	holdGate bool,
) (exec.Operator, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}
	if err := exec.CheckContext(ctx); err != nil {
		return nil, err
	}

	p, err := db.compilePipelineCached(query)
	if err != nil {
		if errors.Is(err, ErrTableNotFound) {
			return nil, ErrTableNotFound
		}
		return nil, err
	}

	plan, err := exec.BuildPlan(p, db.provider, params)
	if err != nil {
		return nil, err
	}

	if holdGate {
		release := db.gate.acquireRead()
		if err := plan.Init(ctx); err != nil {
			release()
			return nil, err
		}
		return &gatedPlan{Operator: plan, release: release}, nil
	}

	if err := plan.Init(ctx); err != nil {
		return nil, err
	}

	return plan, nil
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
	return db.ExecStatements(ctx, &nilTx, query, params)
}

// ExecStatements executes statements with an active transaction pointer (which can be modified by begin/commit/rollback).
func (db *Database) ExecStatements(
	ctx context.Context,
	activeTx **Tx,
	query string,
	params []any,
) (int64, error) {
	if err := exec.CheckContext(ctx); err != nil {
		return 0, err
	}
	stmts, err := db.parseStatementsCached(query)
	if err != nil {
		return 0, err
	}

	// Lower each statement against the live catalog immediately before
	// executing it, so DDL from an earlier statement is visible to the schema
	// resolution of a later one.
	schema := exec.NewSchemaProvider(db.provider, db.cat)
	var totalAffected int64
	for _, stmt := range stmts {
		if err := exec.CheckContext(ctx); err != nil {
			return 0, err
		}
		lowered, err := prql.Lower(stmt, schema)
		if err != nil {
			return 0, err
		}
		affected, err := db.executeSingleStmt(activeTx, lowered, params)
		if err != nil {
			return 0, err
		}
		totalAffected += affected
	}

	return totalAffected, nil
}

// isDDLStatement reports whether the statement is data definition. DDL
// auto-commits: it never runs inside a transaction.
func isDDLStatement(stmt prql.Statement) bool {
	switch stmt.(type) {
	case *prql.CreateTableStmt, *prql.CreateEnumStmt, *prql.CreateTypeStmt,
		*prql.CreateIndexStmt, *prql.DropStmt:
		return true
	}
	return false
}

// newDMLExecutor builds the mutation executor for one statement — the single
// construction path for DML. DeferCommit is a coordinator-controlled mode:
// inside a transaction the executor leaves the WAL commit mark to the
// transaction's own Commit/Rollback; an autocommit statement commits per
// statement.
func (db *Database) newDMLExecutor(txID uint32, inTx bool) *stmt.DMLExecutor {
	dml := stmt.NewDMLExecutor(db.provider, db.walWriter, txID)
	dml.DeferCommit = inTx
	dml.Catalog = db.cat
	return dml
}

// dmlSource returns the mutation's target table name.
func dmlSource(stmt prql.Statement) string {
	switch s := stmt.(type) {
	case *prql.InsertStmt:
		return s.Table
	case *prql.UpdateStmt:
		return s.Pipeline.Source
	case *prql.DeleteStmt:
		return s.Pipeline.Source
	}
	return ""
}

func (db *Database) executeSingleStmt(
	activeTx **Tx,
	st prql.Statement,
	params []any,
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
		if err := currentTx.Commit(); err != nil {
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

	// Writers take the exclusive gate for the statement's duration. An open
	// transaction already holds it from BeginTx — re-acquiring would deadlock —
	// so only autocommit mutations acquire here. The admin begin statement
	// acquires inside its own case because gate ownership transfers to the new
	// transaction instead of being released at statement end. The gate is
	// taken before db.mu everywhere, keeping the lock order gate → db.mu →
	// table → pool.
	if currentTx == nil {
		needsGate := false
		switch st.(type) {
		case *prql.CreateTableStmt, *prql.CreateEnumStmt, *prql.CreateTypeStmt,
			*prql.CreateIndexStmt, *prql.DropStmt, *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
			needsGate = true
		}
		if needsGate {
			release, gerr := db.gate.acquireWrite(db.busyTimeout)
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

		dll := stmt.NewDDLExecutor(db.cat, db.walWriter, db.pageIO(), txID)
		dll.NextPageID = db.allocateUserPage
		if err := dll.Execute(s); err != nil {
			return 0, err
		}
		if db.fm != nil {
			_ = db.cat.Save(db.fm)
		}

		cols := make([]string, len(s.Columns))
		colMetas := make([]table.ColumnMeta, len(s.Columns))
		for i, col := range s.Columns {
			typeID, err := stmt.ResolveTypeID(db.cat, col.Type, col.TypeName)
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
		return 0, nil

	case *prql.CreateEnumStmt, *prql.CreateTypeStmt, *prql.CreateIndexStmt, *prql.DropStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		droppedPage := uint32(0)
		var droppedName string
		if drop, ok := s.(*prql.DropStmt); ok && drop.Kind == "table" {
			if tbl, ok := db.cat.GetTableByName(drop.Name); ok {
				droppedPage = tbl.RootPageID
				droppedName = drop.Name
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
		if droppedPage != 0 {
			db.orphans.Orphan(droppedPage)
			// Evict the dropped table from the runtime provider so it stops
			// serving queries and its heap image is not flushed over the
			// sweep at close.
			if droppedName != "" {
				db.provider.mu.Lock()
				delete(db.provider.tables, droppedName)
				db.provider.mu.Unlock()
			}
		}
		if db.fm != nil {
			_ = db.cat.Save(db.fm)
		}
		return 0, nil

	case *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		var tbl table.View
		if currentTx != nil {
			if t, err := db.provider.GetTable(dmlSource(st)); err == nil {
				tbl = t
			}
		}

		dml := db.newDMLExecutor(txID, currentTx != nil)
		res, err := dml.Execute(st, params...)
		if err != nil {
			if errors.Is(err, exec.ErrConstraintViolation) {
				return 0, ErrConstraintViolation
			}
			return 0, err
		}

		if currentTx != nil && tbl != nil && len(dml.Undo) > 0 {
			undo := append([]table.RowUndo(nil), dml.Undo...)
			currentTx.onRollback = append(currentTx.onRollback, func() {
				if err := tbl.UndoRows(undo); err != nil {
					db.metrics.RecordError()
				}
			})
		}
		if currentTx != nil && len(dml.Touched) > 0 {
			currentTx.pinPages(dml.Touched)
		}

		db.maybeCheckpointSweep(false)
		return res, nil

	case *prql.AdminStmt:
		switch s.Kind {
		case "checkpoint":
			db.mu.Lock()
			defer db.mu.Unlock()
			return 0, db.forcedCheckpoint()

		case "flush":
			db.mu.Lock()
			defer db.mu.Unlock()
			// Flush writes every dirty page whose WAL frame is durable and
			// fsyncs the base file, without truncating the log (that is
			// checkpoint's job). Pages an open transaction holds back are
			// skipped by the durability tripwire and counted as refusals.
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
				return 0, errors.New("transaction already active")
			}
			// Gate ownership transfers to the transaction on success: the tx
			// releases it at Commit/Rollback. db.mu is unlocked explicitly so
			// the deferred release of the enclosing statement cannot
			// double-release.
			_, gerr := db.gate.acquireWrite(db.busyTimeout)
			if gerr != nil {
				return 0, gerr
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
				return 0, errors.New("no active transaction to commit")
			}
			err := currentTx.Commit()
			if activeTx != nil {
				*activeTx = nil
			}
			return 0, err

		case "rollback":
			if currentTx == nil {
				return 0, errors.New("no active transaction to rollback")
			}
			err := currentTx.Rollback()
			if activeTx != nil {
				*activeTx = nil
			}
			return 0, err

		default:
			return 0, errors.New("unsupported admin statement")
		}

	default:
		return 0, errors.New("cannot execute query with Exec, use Query instead")
	}
}
