package driver

import (
	"context"
	"database/sql/driver"

	"github.com/dgathogo/zenithdb/internal/engine"
)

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

// Conn implements driver.Conn, driver.ExecerContext, driver.QueryerContext, and driver.Pinger.
type Conn struct {
	session *engine.Session
}

// Prepare returns a prepared statement bound to this connection.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	if c.session.IsClosed() {
		return nil, engine.ErrDatabaseClosed
	}
	return &Stmt{
		conn:  c,
		query: query,
	}, nil
}

// Close closes the connection and decrements engine references.
func (c *Conn) Close() error {
	return c.session.Close()
}

// Begin starts a transaction with default options.
func (c *Conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a transaction with context.
func (c *Conn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	tx, err := c.session.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	return &Tx{engineTx: tx, session: c.session}, nil
}

// Ping verifies connection connectivity.
func (c *Conn) Ping(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	return c.session.Ping()
}

// ExecContext executes a query without returning rows.
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	affected, err := c.session.Exec(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return execResult{affected: affected, lastInsertID: c.session.LastInsertID()}, nil
}

// execResult implements driver.Result with both RowsAffected and LastInsertId.
// LastInsertId is the value generated for an `autoincrement` identity column by
// the statement, or zero when it inserted no identity row. It never returns the
// physical rowid: a table whose primary key is caller-supplied (or non-integer)
// reports zero, matching MySQL and SQL Server. Use a `returning` clause to read
// back a primary key.
type execResult struct {
	affected     int64
	lastInsertID int64
}

func (r execResult) LastInsertId() (int64, error) { return r.lastInsertID, nil }
func (r execResult) RowsAffected() (int64, error) { return r.affected, nil }

// QueryContext executes a query that returns rows.
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return c.session.Query(ctx, query, args)
}
