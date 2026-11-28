package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/engine"
)

func checkContext(ctx context.Context) error {
	done := ctx.Done()
	if done == nil {
		return nil
	}
	select {
	case <-done:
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
	return c.PrepareContext(context.Background(), query)
}

// PrepareContext returns a prepared statement bound to this connection.
func (c *Conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if c.session.IsClosed() {
		return nil, engine.ErrDatabaseClosed
	}
	return &Stmt{
		conn:  c,
		query: query,
	}, nil
}

// IsValid implements driver.Validator so database/sql discards closed sessions.
func (c *Conn) IsValid() bool {
	return c.session != nil && !c.session.IsClosed()
}

// ResetSession implements driver.SessionResetter, rolling back any uncommitted
// admin transaction before the connection is returned to the pool.
func (c *Conn) ResetSession(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if c.session == nil || c.session.Reset() != nil {
		return driver.ErrBadConn
	}
	return nil
}

// Close closes the connection and decrements engine references.
func (c *Conn) Close() error {
	return c.session.Close()
}

// Begin starts a transaction with default options.
func (c *Conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a transaction with context and validates TxOptions.
func (c *Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if opts.ReadOnly {
		return nil, errors.New("zenithdb: read-only transactions are not supported")
	}
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault, sql.LevelSerializable:
	default:
		return nil, fmt.Errorf("zenithdb: unsupported isolation level %v", sql.IsolationLevel(opts.Isolation))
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
