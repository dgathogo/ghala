package engine

import (
	"context"
	"errors"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
	"github.com/dgathogo/zenithdb/internal/txn"
)

// pageIO exposes the database's page I/O as a storage.IO interface, preserving a
// true nil for in-memory databases. Passing a nil *storage.FileManager directly
// into a storage.IO parameter would yield a non-nil interface holding a nil
// pointer, defeating the exec layer's nil checks and dereferencing nil on write.
func (db *Database) pageIO() storage.IO {
	if db.fm == nil {
		return nil
	}
	return db.fm
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

// parsePipelineCached returns a parsed pipeline AST for the query text, reusing
// a previously parsed AST when available. This skips tokenization and parsing
// entirely for repeated queries (the dominant OLTP pattern).
func (db *Database) compilePipelineCached(query string) (*prql.Pipeline, error) {
	currentEpoch := uint64(0)
	if db.cat != nil {
		currentEpoch = db.cat.Epoch()
	}

	db.stmtCacheMu.RLock()
	epochChanged := db.cachedCatalogEpoch != currentEpoch
	p, ok := db.stmtCache[query]
	db.stmtCacheMu.RUnlock()
	if ok && !epochChanged {
		return p, nil
	}

	p, err := prql.CompilePipeline(query, exec.NewSchemaProvider(db.provider, db.cat))
	if err != nil {
		return nil, err
	}

	db.stmtCacheMu.Lock()
	if db.cachedCatalogEpoch != currentEpoch {
		// Invalidate cache on catalog epoch change
		db.stmtCache = make(map[string]*prql.Pipeline, 64)
		db.stmtListCache = make(map[string][]prql.ParsedStatement, 64)
		db.cachedCatalogEpoch = currentEpoch
	}
	if db.stmtCache == nil {
		db.stmtCache = make(map[string]*prql.Pipeline, 64)
	}
	evictStmtCacheLocked(&db.stmtCache)
	db.stmtCache[query] = p
	db.stmtCacheMu.Unlock()

	return p, nil
}

// parseStatementsCached mirrors compilePipelineCached for ExecStatements inputs
// (DML, DDL, and admin statement lists). Parsed statements are read-only during
// execution: lowering resolves them against the live catalog one at a time.
func (db *Database) parseStatementsCached(query string) ([]prql.ParsedStatement, error) {
	currentEpoch := uint64(0)
	if db.cat != nil {
		currentEpoch = db.cat.Epoch()
	}

	db.stmtCacheMu.RLock()
	epochChanged := db.cachedCatalogEpoch != currentEpoch
	stmts, ok := db.stmtListCache[query]
	db.stmtCacheMu.RUnlock()
	if ok && !epochChanged {
		return stmts, nil
	}

	stmts, err := prql.ParseStatements(query)
	if err != nil {
		return nil, err
	}

	db.stmtCacheMu.Lock()
	if db.cachedCatalogEpoch != currentEpoch {
		// Invalidate cache on catalog epoch change
		db.stmtCache = make(map[string]*prql.Pipeline, 64)
		db.stmtListCache = make(map[string][]prql.ParsedStatement, 64)
		db.cachedCatalogEpoch = currentEpoch
	}
	if db.stmtListCache == nil {
		db.stmtListCache = make(map[string][]prql.ParsedStatement, 64)
	}
	evictStmtCacheLocked(&db.stmtListCache)
	db.stmtListCache[query] = stmts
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
func (db *Database) query(ctx context.Context, query string, params []any, holdGate bool) (exec.Operator, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	p, err := db.compilePipelineCached(query)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "table not found") {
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
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	var nilTx *Tx
	return db.ExecStatements(ctx, &nilTx, query, params)
}

// ExecStatements executes statements with an active transaction pointer (which can be modified by begin/commit/rollback).
func (db *Database) ExecStatements(ctx context.Context, activeTx **Tx, query string, params []any) (int64, error) {
	if err := checkContext(ctx); err != nil {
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
		if err := checkContext(ctx); err != nil {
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

func (db *Database) executeSingleStmt(activeTx **Tx, stmt prql.Statement, params []any) (int64, error) {
	txID := db.nextTxID.Add(1)
	var currentTx *Tx
	if activeTx != nil && *activeTx != nil {
		currentTx = *activeTx
		txID = currentTx.txID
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
		switch stmt.(type) {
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

	switch s := stmt.(type) {
	case *prql.CreateTableStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		if currentTx != nil {
			catSnap := db.cat.Snapshot()
			currentTx.onRollback = append(currentTx.onRollback, func() {
				db.mu.Lock()
				defer db.mu.Unlock()
				db.cat.Restore(catSnap)
				db.provider.mu.Lock()
				delete(db.provider.tables, s.Name)
				db.provider.mu.Unlock()
			})
		}

		ddl := exec.NewDDLExecutor(db.cat, db.walWriter, db.pageIO(), txID)
		ddl.NextPageID = db.allocateUserPage
		ddl.DeferCommit = currentTx != nil
		if err := ddl.Execute(s); err != nil {
			return 0, err
		}
		// Inside a transaction the in-place catalog save is deferred with the
		// commit: a rollback must leave the main file at its pre-statement state.
		if db.fm != nil && currentTx == nil {
			_ = db.cat.Save(db.fm)
		}

		// Pages allocated by this DDL are deferred to the orphan registry if
		// the transaction rolls back; the watermark itself never rolls back.
		if currentTx != nil && len(ddl.AllocatedPages) > 0 {
			allocated := append([]uint32(nil), ddl.AllocatedPages...)
			currentTx.onRollback = append(currentTx.onRollback, func() {
				db.orphans.Orphan(allocated...)
			})
		}

		cols := make([]string, len(s.Columns))
		colMetas := make([]table.ColumnMeta, len(s.Columns))
		for i, col := range s.Columns {
			typeID, err := exec.ResolveTypeID(db.cat, col.Type, col.TypeName)
			if err != nil {
				return 0, err
			}
			var enumValues []string
			if et, ok := db.cat.GetEnumTypeByID(typeID); ok {
				enumValues = et.Values
			}
			var compFields []catalog.CompositeField
			if ct, ok := db.cat.GetCompositeTypeByID(typeID); ok {
				compFields = ct.Fields
			}
			cols[i] = col.Name
			colMetas[i] = table.ColumnMeta{
				Name:            col.Name,
				TypeID:          typeID,
				IsNullable:      !col.NotNull && !col.PrimaryKey,
				IsPrimary:       col.PrimaryKey,
				EnumValues:      enumValues,
				CompositeFields: compFields,
			}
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

		if currentTx != nil {
			catSnap := db.cat.Snapshot()
			var droppedRoot uint32
			var droppedIndexPages []uint32
			if drop, ok := s.(*prql.DropStmt); ok && drop.Kind == "table" {
				if tbl, ok := db.cat.GetTableByName(drop.Name); ok {
					droppedRoot = tbl.RootPageID
				}
			}
			if ci, ok := s.(*prql.CreateIndexStmt); ok {
				idxName := ci.Name
				tblName := ci.Table
				currentTx.onRollback = append(currentTx.onRollback, func() {
					db.mu.Lock()
					defer db.mu.Unlock()
					db.cat.Restore(catSnap)
					if tdata, err := db.provider.GetPhysical(tblName); err == nil && tdata != nil {
						_, _ = tdata.DropIndex(idxName)
					}
				})
			}
			currentTx.onRollback = append(currentTx.onRollback, func() {
				db.mu.Lock()
				defer db.mu.Unlock()
				db.cat.Restore(catSnap)
				if droppedRoot != 0 {
					db.orphans.Release(droppedRoot)
				}
				for _, pg := range droppedIndexPages {
					db.orphans.Release(pg)
				}
			})
		}

		droppedPage := uint32(0)
		var droppedName string
		if drop, ok := s.(*prql.DropStmt); ok && drop.Kind == "table" {
			if tbl, ok := db.cat.GetTableByName(drop.Name); ok {
				droppedPage = tbl.RootPageID
				droppedName = drop.Name
			}
		}
		dropDDL := exec.NewDDLExecutor(db.cat, db.walWriter, db.pageIO(), txID)
		dropDDL.Provider = db.provider
		dropDDL.DeferCommit = currentTx != nil
		dropDDL.NextPageID = db.allocateUserPage
		if err := dropDDL.Execute(s); err != nil {
			return 0, err
		}
		if len(dropDDL.DroppedIndexPages) > 0 {
			if currentTx != nil {
				pages := append([]uint32(nil), dropDDL.DroppedIndexPages...)
				currentTx.onCommit = append(currentTx.onCommit, func() {
					db.orphans.Orphan(pages...)
				})
			} else {
				db.orphans.Orphan(dropDDL.DroppedIndexPages...)
			}
		}
		if droppedPage != 0 {
			if currentTx != nil {
				// The page becomes reclaimable only if the drop commits; a
				// mid-transaction checkpoint must never zero it.
				currentTx.onCommit = append(currentTx.onCommit, func() {
					db.orphans.Orphan(droppedPage)
				})
			} else {
				db.orphans.Orphan(droppedPage)
			}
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

	case *prql.InsertStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		var tbl table.View
		if currentTx != nil {
			if t, err := db.provider.GetTable(s.Table); err == nil {
				tbl = t
			}
		}

		dml := exec.NewDMLExecutor(db.provider, db.walWriter, txID)
		dml.DeferCommit = currentTx != nil
		dml.Catalog = db.cat
		res, err := dml.Execute(s, params...)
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
					telemetry.Default.RecordError()
				}
			})
		}
		if currentTx != nil && len(dml.Touched) > 0 {
			currentTx.pinPages(dml.Touched)
		}

		db.maybeCheckpointSweep(false)
		return res, nil

	case *prql.UpdateStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		var tbl table.View
		if currentTx != nil {
			if t, err := db.provider.GetTable(s.Pipeline.Source); err == nil {
				tbl = t
			}
		}

		dml := exec.NewDMLExecutor(db.provider, db.walWriter, txID)
		dml.DeferCommit = currentTx != nil
		dml.Catalog = db.cat
		res, err := dml.Execute(s, params...)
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
					telemetry.Default.RecordError()
				}
			})
		}
		if currentTx != nil && len(dml.Touched) > 0 {
			currentTx.pinPages(dml.Touched)
		}
		db.maybeCheckpointSweep(false)
		return res, nil

	case *prql.DeleteStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		var tbl table.View
		if currentTx != nil {
			if t, err := db.provider.GetTable(s.Pipeline.Source); err == nil {
				tbl = t
			}
		}

		dml := exec.NewDMLExecutor(db.provider, db.walWriter, txID)
		dml.DeferCommit = currentTx != nil
		dml.Catalog = db.cat
		res, err := dml.Execute(s, params...)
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
					telemetry.Default.RecordError()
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
			if db.checkpointer != nil {
				if db.activeTxs.Load() > 0 {
					// An open transaction's pages hold uncommitted rows; a
					// checkpoint would persist them. Skip; a later checkpoint
					// after the transaction closes covers the durable state.
					return 0, nil
				}
				if _, err := db.checkpointer.MaybeCheckpoint(true); err != nil {
					return 0, err
				}
				db.sweepOrphans()
				return 0, nil
			}
			if db.walWriter != nil {
				if err := db.walWriter.Sync(); err != nil {
					return 0, err
				}
			}
			return 0, nil

		case "flush":
			db.mu.Lock()
			defer db.mu.Unlock()
			return 0, nil

		case "begin":
			if currentTx != nil {
				return 0, errors.New("transaction already active")
			}
			// Gate ownership transfers to the transaction on success: the tx
			// releases it at Commit/Rollback. On any failure the gate is
			// released here. db.mu is unlocked explicitly so the deferred
			// release of the enclosing statement cannot double-release.
			release, gerr := db.gate.acquireWrite(db.busyTimeout)
			if gerr != nil {
				return 0, gerr
			}
			db.mu.Lock()
			newTx, err := db.beginTxWithID(db.nextTxID.Add(1))
			if err != nil {
				db.mu.Unlock()
				release()
				return 0, err
			}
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

// beginTxWithID constructs a transaction. The caller must already hold the
// exclusive write gate (BeginTx and the admin begin statement acquire it);
// the transaction records gate ownership and releases it at Commit/Rollback.
func (db *Database) beginTxWithID(txID uint32) (*Tx, error) {
	var txnCtx *txn.Transaction
	if db.walWriter != nil {
		tl := txn.NewTransactionLog(db.walWriter)
		// The engine-assigned ID seeds the transaction so concurrent
		// transactions never share a WAL TxID.
		t := txn.NewTransactionWithID(tl, txID)
		if err := t.Begin(); err != nil {
			return nil, err
		}
		txnCtx = t
		txID = t.TxID()
	}
	tx := &Tx{
		db:        db,
		txID:      txID,
		txn:       txnCtx,
		holdsGate: true,
		done:      make(chan struct{}),
	}
	db.activeTxs.Add(1)
	return tx, nil
}
