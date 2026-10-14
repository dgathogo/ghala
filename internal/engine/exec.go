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
			newTable.RootPageID = tbl.RootPageID
		}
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
					if tbl, err := db.provider.GetTable(tblName); err == nil && tbl != nil {
						tbl.WriteLock()
						delete(tbl.IndexTrees, idxName)
						kept := tbl.Indexes[:0]
						for _, im := range tbl.Indexes {
							if im.Name != idxName {
								kept = append(kept, im)
							}
						}
						tbl.Indexes = kept
						tbl.WriteUnlock()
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

		var startLen int
		var tbl *table.Table
		if currentTx != nil {
			if t, err := db.provider.GetTable(s.Table); err == nil {
				tbl = t
				tbl.ReadLock()
				startLen = len(tbl.Rows)
				tbl.ReadUnlock()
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

		if currentTx != nil && tbl != nil {
			tbl.ReadLock()
			var insertedRows [][]any
			if len(tbl.Rows) > startLen {
				insertedRows = make([][]any, len(tbl.Rows)-startLen)
				for i, r := range tbl.Rows[startLen:] {
					copied := make([]any, len(r))
					copy(copied, r)
					insertedRows[i] = copied
				}
			}
			tbl.ReadUnlock()

			if len(insertedRows) > 0 {
				currentTx.onRollback = append(currentTx.onRollback, func() {
					tbl.WriteLock()
					defer tbl.WriteUnlock()
					filtered := make([][]any, 0, len(tbl.Rows))
					for _, r := range tbl.Rows {
						isIns := false
						for _, ins := range insertedRows {
							if sameRow(r, ins) {
								isIns = true
								break
							}
						}
						if !isIns {
							filtered = append(filtered, r)
						}
					}
					tbl.Rows = filtered
					// Rebuild the heap page from the surviving rows: the aborted
					// WAL frame is discarded at recovery, so the page image that
					// reaches disk must not retain the uncommitted slots.
					exec.RebuildPage(tbl)
				})
			}
		}

		db.maybeCheckpointSweep(false)
		return res, nil

	case *prql.UpdateStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		if currentTx != nil {
			if tbl, err := db.provider.GetTable(s.Pipeline.Source); err == nil {
				tbl.ReadLock()
				orig := copyRows(tbl.Rows)
				tbl.ReadUnlock()
				currentTx.onRollback = append(currentTx.onRollback, func() {
					tbl.WriteLock()
					defer tbl.WriteUnlock()
					tbl.Rows = orig
					exec.RebuildPage(tbl)
				})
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
		db.maybeCheckpointSweep(false)
		return res, nil

	case *prql.DeleteStmt:
		db.mu.Lock()
		defer db.mu.Unlock()

		if currentTx != nil {
			if tbl, err := db.provider.GetTable(s.Pipeline.Source); err == nil {
				tbl.ReadLock()
				orig := copyRows(tbl.Rows)
				tbl.ReadUnlock()
				currentTx.onRollback = append(currentTx.onRollback, func() {
					tbl.WriteLock()
					defer tbl.WriteUnlock()
					tbl.Rows = orig
					exec.RebuildPage(tbl)
				})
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
		db.maybeCheckpointSweep(false)
		return res, nil

	case *prql.AdminStmt:
		switch s.Kind {
		case "checkpoint":
			db.mu.Lock()
			defer db.mu.Unlock()
			if db.checkpointer != nil {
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
			db.mu.Lock()
			defer db.mu.Unlock()
			if currentTx != nil {
				return 0, errors.New("transaction already active")
			}
			newTx, err := db.beginTxWithID(db.nextTxID.Add(1))
			if err != nil {
				return 0, err
			}
			if activeTx != nil {
				*activeTx = newTx
			}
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
	return &Tx{
		db:   db,
		txID: txID,
		txn:  txnCtx,
	}, nil
}

func copyRows(rows [][]any) [][]any {
	out := make([][]any, len(rows))
	for i, r := range rows {
		out[i] = append([]any(nil), r...)
	}
	return out
}

func sameRow(r1, r2 []any) bool {
	if len(r1) != len(r2) {
		return false
	}
	if len(r1) > 0 && &r1[0] == &r2[0] {
		return true
	}
	for i := range r1 {
		if r1[i] != r2[i] {
			return false
		}
	}
	return true
}
