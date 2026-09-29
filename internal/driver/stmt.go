package driver

import (
	"context"
	"database/sql/driver"

	"github.com/dgathogo/zenithdb/internal/engine"
)

// Stmt implements driver.Stmt.
type Stmt struct {
	conn   *Conn
	query  string
	closed bool
}

func (s *Stmt) Close() error {
	s.closed = true
	return nil
}

func (s *Stmt) NumInput() int {
	return -1 // dynamically bound
}

func (s *Stmt) Exec(args []driver.Value) (driver.Result, error) {
	if s.closed {
		return nil, engine.ErrDatabaseClosed
	}
	named := valuesToNamedValues(args)
	return s.conn.ExecContext(context.Background(), s.query, named)
}

func (s *Stmt) Query(args []driver.Value) (driver.Rows, error) {
	if s.closed {
		return nil, engine.ErrDatabaseClosed
	}
	named := valuesToNamedValues(args)
	return s.conn.QueryContext(context.Background(), s.query, named)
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
