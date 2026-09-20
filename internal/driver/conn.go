package driver

import (
	"context"
	"database/sql/driver"

	"github.com/dgathogo/zenithdb/internal/engine"
)

// Conn implements driver.Conn, driver.ExecerContext, driver.QueryerContext, and driver.Pinger.
type Conn struct {
	session *engine.Session
}

// Prepare returns a prepared statement bound to this connection.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	if c.session.IsClosed() {
		return nil, ErrDatabaseClosed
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
	tx, err := c.session.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	return &Tx{engineTx: tx}, nil
}

// Ping verifies connection connectivity.
func (c *Conn) Ping(_ context.Context) error {
	return c.session.Ping()
}

// ExecContext executes a query without returning rows.
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	affected, err := c.session.Exec(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(affected), nil
}

// QueryContext executes a query that returns rows.
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.session.Query(ctx, query, args)
}
