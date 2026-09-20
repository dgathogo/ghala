package driver

import (
	"context"
	"database/sql/driver"

	"zenithdb/internal/engine"
	"zenithdb/telemetry"
)

// Conn implements driver.Conn, driver.ExecerContext, driver.QueryerContext, and driver.Pinger.
type Conn struct {
	db       *engine.Database
	closed   bool
	activeTx *Tx
}

func (c *Conn) isClosed() bool {
	return c.closed || c.db == nil || c.db.IsClosed()
}

// Prepare returns a prepared statement bound to this connection.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}
	return &Stmt{
		conn:  c,
		query: query,
	}, nil
}

// Close closes the connection and decrements engine references.
func (c *Conn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true

	if c.db != nil {
		return c.db.Release()
	}
	return nil
}

// Begin starts a transaction with default options.
func (c *Conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a transaction with context.
func (c *Conn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}

	tx, err := c.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}

	driverTx := &Tx{
		conn:     c,
		engineTx: tx,
	}
	c.activeTx = driverTx
	return driverTx, nil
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

// Ping verifies connection connectivity.
func (c *Conn) Ping(_ context.Context) error {
	if c.isClosed() {
		return ErrDatabaseClosed
	}
	return nil
}

// ExecContext executes a query without returning rows.
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}

	params := namedValuesToAny(args)
	var activeEngineTx *engine.Tx
	if c.activeTx != nil {
		activeEngineTx = c.activeTx.engineTx
	}

	affected, err := c.db.ExecStatements(ctx, &activeEngineTx, query, params)
	if err != nil {
		return nil, err
	}

	if activeEngineTx != nil {
		if c.activeTx == nil {
			c.activeTx = &Tx{conn: c, engineTx: activeEngineTx}
		} else {
			c.activeTx.engineTx = activeEngineTx
		}
	} else {
		c.activeTx = nil
	}

	return &Result{rowsAffected: affected}, nil
}

// QueryContext executes a query that returns rows.
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.isClosed() {
		return nil, ErrDatabaseClosed
	}

	params := namedValuesToAny(args)
	plan, err := c.db.Query(ctx, query, params...)
	if err != nil {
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
