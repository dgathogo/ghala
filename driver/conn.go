package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"

	"zenithdb/internal/exec"
	"zenithdb/internal/prql"
	"zenithdb/internal/txn"
	"zenithdb/telemetry"
)

// Conn implements driver.Conn, driver.ExecerContext, driver.QueryerContext, and driver.Pinger.
type Conn struct {
	db       *Database
	closed   bool
	activeTx *Tx
}

func (c *Conn) isClosed() bool {
	return c.closed || c.db == nil || c.db.isClosed()
}

func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}
	return &Stmt{
		conn:  c,
		query: query,
	}, nil
}

func (c *Conn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true

	if c.db != nil {
		if c.db.connCount.Add(-1) <= 0 {
			_ = c.db.Close()
		}
	}
	return nil
}

func (c *Conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *Conn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}
	txID := c.db.nextTxID.Add(1)
	var session *txn.Session
	if c.db != nil && c.db.walWriter != nil {
		tl := txn.NewTransactionLog(c.db.walWriter)
		s := txn.NewSession(tl)
		if err := s.Begin(); err == nil {
			session = s
			txID = s.TxID()
		}
	}
	tx := &Tx{
		conn:    c,
		txID:    txID,
		session: session,
	}
	c.activeTx = tx
	return tx, nil
}

// Snapshot returns a copy of current telemetry metrics.
func (c *Conn) Snapshot() telemetry.Snapshot {
	if c.db != nil {
		return c.db.Snapshot()
	}
	return telemetry.Snapshot{}
}

// ResetTelemetry zeroes all metrics counters and gauges.
func (c *Conn) ResetTelemetry() {
	if c.db != nil {
		c.db.ResetTelemetry()
	}
}

func (c *Conn) Ping(_ context.Context) error {
	if c.isClosed() {
		return ErrDatabaseClosed
	}
	return nil
}

func (c *Conn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}

	params := namedValuesToAny(args)
	stmts, err := prql.ParseStatements(query)
	if err != nil {
		return nil, err
	}

	var totalAffected int64
	for _, stmt := range stmts {
		affected, err := c.executeSingleStmt(stmt, params)
		if err != nil {
			return nil, err
		}
		totalAffected += affected
	}

	return &Result{rowsAffected: totalAffected}, nil
}

func (c *Conn) executeSingleStmt(stmt prql.Statement, params []any) (int64, error) {
	txID := c.db.nextTxID.Add(1)

	switch s := stmt.(type) {
	case *prql.CreateTableStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()

		ddl := exec.NewDDLExecutor(c.db.cat, c.db.walWriter, c.db.fm, txID)
		if err := ddl.Execute(s); err != nil {
			return 0, err
		}
		if c.db.fm != nil {
			_ = c.db.cat.Save(c.db.fm)
		}

		cols := make([]string, len(s.Columns))
		colMetas := make([]exec.ColumnMeta, len(s.Columns))
		for i, col := range s.Columns {
			cols[i] = col.Name
			colMetas[i] = exec.ColumnMeta{
				Name:       col.Name,
				IsNullable: !col.NotNull && !col.PrimaryKey,
				IsPrimary:  col.PrimaryKey,
			}
		}
		c.db.provider.addTableWithMeta(s.Name, cols, colMetas)
		return 0, nil

	case *prql.CreateEnumStmt, *prql.CreateTypeStmt, *prql.CreateIndexStmt, *prql.DropTableStmt, *prql.DropIndexStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()

		ddl := exec.NewDDLExecutor(c.db.cat, c.db.walWriter, c.db.fm, txID)
		if err := ddl.Execute(s); err != nil {
			return 0, err
		}
		if c.db.fm != nil {
			_ = c.db.cat.Save(c.db.fm)
		}
		return 0, nil

	case *prql.InsertStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()

		var startLen int
		var tbl *exec.TableData
		if c.activeTx != nil {
			if t, err := c.db.provider.GetTable(s.Table); err == nil {
				tbl = t
				tbl.ReadLock()
				startLen = len(tbl.Rows)
				tbl.ReadUnlock()
			}
		}

		dml := exec.NewDMLExecutor(c.db.provider, c.db.walWriter, txID)
		res, err := dml.Execute(s, params...)
		if err != nil {
			if errors.Is(err, exec.ErrConstraintViolation) {
				return 0, ErrConstraintViolation
			}
			return 0, err
		}

		if c.activeTx != nil && tbl != nil {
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
				c.activeTx.onRollback = append(c.activeTx.onRollback, func() {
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
				})
			}
		}

		if c.db.checkpointer != nil {
			_, _ = c.db.checkpointer.MaybeCheckpoint(false)
		}
		return res, nil

	case *prql.UpdateStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()

		if c.activeTx != nil {
			if tbl, err := c.db.provider.GetTable(s.Source.Source); err == nil {
				tbl.ReadLock()
				orig := copyRows(tbl.Rows)
				tbl.ReadUnlock()
				c.activeTx.onRollback = append(c.activeTx.onRollback, func() {
					tbl.WriteLock()
					defer tbl.WriteUnlock()
					tbl.Rows = orig
				})
			}
		}

		dml := exec.NewDMLExecutor(c.db.provider, c.db.walWriter, txID)
		res, err := dml.Execute(s, params...)
		if err != nil {
			if errors.Is(err, exec.ErrConstraintViolation) {
				return 0, ErrConstraintViolation
			}
			return 0, err
		}
		if c.db.checkpointer != nil {
			_, _ = c.db.checkpointer.MaybeCheckpoint(false)
		}
		return res, nil

	case *prql.DeleteStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()

		if c.activeTx != nil {
			if tbl, err := c.db.provider.GetTable(s.Source.Source); err == nil {
				tbl.ReadLock()
				orig := copyRows(tbl.Rows)
				tbl.ReadUnlock()
				c.activeTx.onRollback = append(c.activeTx.onRollback, func() {
					tbl.WriteLock()
					defer tbl.WriteUnlock()
					tbl.Rows = orig
				})
			}
		}

		dml := exec.NewDMLExecutor(c.db.provider, c.db.walWriter, txID)
		res, err := dml.Execute(s, params...)
		if err != nil {
			if errors.Is(err, exec.ErrConstraintViolation) {
				return 0, ErrConstraintViolation
			}
			return 0, err
		}
		if c.db.checkpointer != nil {
			_, _ = c.db.checkpointer.MaybeCheckpoint(false)
		}
		return res, nil

	case *prql.CheckpointStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		if c.db.checkpointer != nil {
			if _, err := c.db.checkpointer.MaybeCheckpoint(true); err != nil {
				return 0, err
			}
			return 0, nil
		}
		if c.db.walWriter != nil {
			if err := c.db.walWriter.Sync(); err != nil {
				return 0, err
			}
		}
		return 0, nil

	case *prql.FlushStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		return 0, nil

	case *prql.BeginStmt:
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		if c.activeTx != nil {
			return 0, errors.New("transaction already active")
		}
		var session *txn.Session
		if c.db != nil && c.db.walWriter != nil {
			tl := txn.NewTransactionLog(c.db.walWriter)
			s := txn.NewSession(tl)
			if err := s.Begin(); err == nil {
				session = s
				txID = s.TxID()
			}
		}
		c.activeTx = &Tx{conn: c, txID: txID, session: session}
		return 0, nil

	case *prql.CommitStmt:
		if c.activeTx == nil {
			return 0, errors.New("no active transaction to commit")
		}
		return 0, c.activeTx.Commit()

	case *prql.RollbackStmt:
		if c.activeTx == nil {
			return 0, errors.New("no active transaction to rollback")
		}
		return 0, c.activeTx.Rollback()

	default:
		return 0, errors.New("cannot execute query with Exec, use Query instead")
	}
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

func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}

	stmt, err := prql.ParsePipeline(query)
	if err != nil {
		return nil, err
	}

	params := namedValuesToAny(args)
	plan, err := exec.BuildPlan(stmt, c.db.provider, params)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "table not found") {
			return nil, ErrTableNotFound
		}
		return nil, err
	}

	if err := plan.Init(ctx); err != nil {
		return nil, err
	}

	return &Rows{
		plan:   plan,
		schema: plan.Schema(),
	}, nil
}

func namedValuesToAny(args []driver.NamedValue) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		out[i] = arg.Value
	}
	return out
}

func valuesToNamedValues(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, arg := range args {
		out[i] = driver.NamedValue{
			Ordinal: i + 1,
			Value:   arg,
		}
	}
	return out
}
