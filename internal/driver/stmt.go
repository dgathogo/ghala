package driver

import (
	"context"
	"database/sql/driver"
	"sync/atomic"

	"github.com/dgathogo/zenithdb/internal/engine"
)

// Stmt implements driver.Stmt, driver.StmtExecContext, and driver.StmtQueryContext.
type Stmt struct {
	conn   *Conn
	query  string
	closed atomic.Bool
}

func (s *Stmt) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *Stmt) NumInput() int {
	return -1 // dynamically bound
}

func (s *Stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamedValues(args))
}

func (s *Stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.closed.Load() {
		return nil, engine.ErrDatabaseClosed
	}
	return s.conn.ExecContext(ctx, s.query, args)
}

func (s *Stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamedValues(args))
}

func (s *Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.closed.Load() {
		return nil, engine.ErrDatabaseClosed
	}
	return s.conn.QueryContext(ctx, s.query, args)
}

func valuesToNamedValues(vals []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(vals))
	for i, v := range vals {
		out[i] = driver.NamedValue{
			Ordinal: i + 1,
			Value:   v,
		}
	}
	return out
}
