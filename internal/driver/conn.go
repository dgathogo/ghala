package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"ghala.dev/internal/db"
)

type conn struct {
	eng          *db.Engine
	closeEng     bool
	parentClosed *atomic.Bool
	closeMu      sync.Mutex
	closed       atomic.Bool
	tx           atomic.Pointer[tx]
}

var (
	_ driver.Conn               = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.Pinger             = (*conn)(nil)
	_ driver.NamedValueChecker  = (*conn)(nil)
	_ driver.SessionResetter    = (*conn)(nil)
	_ driver.Validator          = (*conn)(nil)
)

func (c *conn) checkOpen() error {
	if c == nil || c.closed.Load() || (c.parentClosed != nil && c.parentClosed.Load()) ||
		c.eng == nil || c.eng.IsClosed() {
		return mapDriverErr(db.ErrClosed)
	}
	return nil
}

func (c *conn) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed.Load() {
		return nil
	}
	if activeTx := c.tx.Swap(nil); activeTx != nil {
		_ = activeTx.Rollback()
	}
	if c.closeEng && c.eng != nil {
		err := c.eng.Close()
		// Keep c.closed false on retryable ErrTxState so callers can retry after rows drain.
		if errors.Is(err, db.ErrTxState) {
			return mapDriverErr(err)
		}
		c.closed.Store(true)
		return mapDriverErr(err)
	}
	c.closed.Store(true)
	return nil
}

func (c *conn) Ping(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return mapDriverErr(err)
		}
	}
	if err := c.checkOpen(); err != nil {
		return err
	}
	rtx, err := c.eng.BeginRead(ctx)
	if err != nil {
		return mapDriverErr(err)
	}
	return mapDriverErr(rtx.Close())
}

func (c *conn) ResetSession(_ context.Context) error {
	if err := c.checkOpen(); err != nil {
		return driver.ErrBadConn
	}
	if activeTx := c.tx.Swap(nil); activeTx != nil {
		_ = activeTx.Rollback()
	}
	return nil
}

func (c *conn) IsValid() bool {
	return c != nil && !c.closed.Load() &&
		(c.parentClosed == nil || !c.parentClosed.Load()) &&
		c.eng != nil && !c.eng.IsClosed()
}

func (c *conn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv == nil {
		return nil
	}
	val, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return mapDriverErr(fmt.Errorf("%w: %w", db.ErrInvalidArgument, err))
	}
	nv.Value = val
	return nil
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	if c.tx.Load() != nil {
		return nil, mapDriverErr(db.ErrTxState)
	}
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault, sql.LevelSnapshot, sql.LevelSerializable:
	default:
		return nil, mapDriverErr(
			fmt.Errorf("%w: unsupported isolation level %v", db.ErrInvalidArgument, opts.Isolation),
		)
	}
	if opts.ReadOnly {
		rtx, err := c.eng.BeginRead(ctx)
		if err != nil {
			return nil, mapDriverErr(err)
		}
		t := &tx{conn: c, rtx: rtx, readOnly: true}
		if !c.tx.CompareAndSwap(nil, t) {
			_ = rtx.Close()
			return nil, mapDriverErr(db.ErrTxState)
		}
		return t, nil
	}
	wtx, err := c.eng.BeginWrite(ctx)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	t := &tx{conn: c, wtx: wtx}
	if !c.tx.CompareAndSwap(nil, t) {
		_ = wtx.Rollback()
		return nil, mapDriverErr(db.ErrTxState)
	}
	return t, nil
}

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, mapDriverErr(err)
		}
	}
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	ps, err := c.eng.Prepare(ctx, query)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	return &stmt{conn: c, ps: ps}, nil
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	var argBuf [8]any
	goArgs, err := convertNamedValuesInto(args, &argBuf)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	var res db.ExecResult
	if curTx := c.tx.Load(); curTx != nil {
		if curTx.readOnly {
			res, err = curTx.rtx.Exec(ctx, query, goArgs...)
		} else {
			res, err = curTx.wtx.Exec(ctx, query, goArgs...)
		}
	} else {
		res, err = c.eng.Exec(ctx, query, goArgs...)
	}
	if err != nil {
		return nil, mapDriverErr(err)
	}
	return result{lastInsertID: res.LastInsertID, rowsAffected: res.RowsAffected}, nil
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	var argBuf [8]any
	goArgs, err := convertNamedValuesInto(args, &argBuf)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	var r *db.Rows
	if curTx := c.tx.Load(); curTx != nil {
		if curTx.readOnly {
			r, err = curTx.rtx.Query(ctx, query, goArgs...)
		} else {
			r, err = curTx.wtx.Query(ctx, query, goArgs...)
		}
	} else {
		r, err = c.eng.Query(ctx, query, goArgs...)
	}
	if err != nil {
		return nil, mapDriverErr(err)
	}
	return &rows{rows: r}, nil
}

func convertNamedValues(args []driver.NamedValue) ([]any, error) {
	var buf [8]any
	return convertNamedValuesInto(args, &buf)
}

func convertNamedValuesInto(args []driver.NamedValue, buf *[8]any) ([]any, error) {
	if len(args) == 0 {
		return nil, nil
	}
	if len(args) > db.MaxParamIndex {
		return nil, fmt.Errorf(
			"%w: parameter count %d exceeds maximum %d",
			db.ErrInvalidArgument,
			len(args),
			db.MaxParamIndex,
		)
	}
	hasNamed := false
	hasPos := false
	sequential := true
	maxOrd := 0
	for i, nv := range args {
		if nv.Name != "" {
			hasNamed = true
		} else {
			hasPos = true
			if nv.Ordinal < 0 {
				return nil, fmt.Errorf("%w: negative parameter ordinal %d", db.ErrInvalidArgument, nv.Ordinal)
			}
			if nv.Ordinal > db.MaxParamIndex {
				return nil, fmt.Errorf(
					"%w: parameter ordinal %d exceeds maximum %d",
					db.ErrInvalidArgument,
					nv.Ordinal,
					db.MaxParamIndex,
				)
			}
			if nv.Ordinal > 0 && nv.Ordinal != i+1 {
				sequential = false
			}
			if nv.Ordinal > maxOrd {
				maxOrd = nv.Ordinal
			}
		}
	}
	if hasNamed && hasPos {
		return nil, fmt.Errorf("%w: cannot mix positional and named parameters", db.ErrInvalidArgument)
	}
	if hasNamed {
		out := make([]any, len(args))
		for i, nv := range args {
			out[i] = db.NamedParam{Name: nv.Name, Value: nv.Value}
		}
		return out, nil
	}
	if maxOrd > len(args) {
		return nil, fmt.Errorf(
			"%w: sparse parameter ordinal %d exceeds argument count %d",
			db.ErrInvalidArgument,
			maxOrd,
			len(args),
		)
	}
	n := len(args)
	var out []any
	if n <= len(buf) {
		out = buf[:n]
	} else {
		out = make([]any, n)
	}
	if sequential {
		for i, nv := range args {
			out[i] = nv.Value
		}
		return out, nil
	}
	var seenBuf [8]bool
	var seen []bool
	if n <= len(seenBuf) {
		seen = seenBuf[:n]
	} else {
		seen = make([]bool, n)
	}
	for i, nv := range args {
		idx := i
		if nv.Ordinal > 0 {
			idx = nv.Ordinal - 1
		}
		if seen[idx] {
			return nil, fmt.Errorf("%w: duplicate parameter ordinal %d", db.ErrInvalidArgument, idx+1)
		}
		seen[idx] = true
		out[idx] = nv.Value
	}
	for j, ok := range seen {
		if !ok {
			return nil, fmt.Errorf("%w: missing parameter ordinal %d", db.ErrInvalidArgument, j+1)
		}
	}
	return out, nil
}

type txState uint8

const (
	txActive txState = iota
	txCommitted
	txRolledBack
)

type tx struct {
	conn     *conn
	rtx      *db.ReadTx
	wtx      *db.WriteTx
	readOnly bool
	mu       sync.Mutex
	state    txState
}

func (t *tx) Commit() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state != txActive {
		return mapDriverErr(db.ErrTxState)
	}
	if t.conn != nil {
		t.conn.tx.CompareAndSwap(t, nil)
	}
	if t.readOnly {
		if err := t.rtx.Close(); err != nil {
			t.state = txRolledBack
			return mapDriverErr(err)
		}
		t.state = txCommitted
		return nil
	}
	if err := t.wtx.Commit(context.Background()); err != nil {
		// Release writer serialization if Commit left the WriteTx active (e.g. ErrPinnedPages).
		_ = t.wtx.Rollback()
		t.state = txRolledBack
		return mapDriverErr(err)
	}
	t.state = txCommitted
	return nil
}

func (t *tx) Rollback() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch t.state {
	case txCommitted:
		return mapDriverErr(db.ErrTxState)
	case txRolledBack:
		return nil
	}
	t.state = txRolledBack
	if t.conn != nil {
		t.conn.tx.CompareAndSwap(t, nil)
	}
	if t.readOnly {
		return mapDriverErr(t.rtx.Close())
	}
	return mapDriverErr(t.wtx.Rollback())
}

type stmt struct {
	conn   *conn
	ps     *db.PreparedStmt
	closed atomic.Bool
}

var (
	_ driver.Stmt              = (*stmt)(nil)
	_ driver.StmtExecContext   = (*stmt)(nil)
	_ driver.StmtQueryContext  = (*stmt)(nil)
	_ driver.NamedValueChecker = (*stmt)(nil)
)

func (s *stmt) Close() error {
	s.closed.Store(true)
	if s.ps != nil {
		return mapDriverErr(s.ps.Close())
	}
	return nil
}

func (s *stmt) NumInput() int {
	return -1
}

func (s *stmt) CheckNamedValue(nv *driver.NamedValue) error {
	return s.conn.CheckNamedValue(nv)
}

func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamedValues(args))
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.closed.Load() {
		return nil, mapDriverErr(db.ErrClosed)
	}
	if err := s.conn.checkOpen(); err != nil {
		return nil, err
	}
	if s.ps == nil {
		return nil, mapDriverErr(db.ErrClosed)
	}
	var argBuf [8]any
	goArgs, err := convertNamedValuesInto(args, &argBuf)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	var res db.ExecResult
	if curTx := s.conn.tx.Load(); curTx != nil {
		if curTx.readOnly {
			res, err = s.ps.ExecReadTx(ctx, curTx.rtx, goArgs...)
		} else {
			res, err = s.ps.ExecWriteTx(ctx, curTx.wtx, goArgs...)
		}
	} else {
		res, err = s.ps.Exec(ctx, goArgs...)
	}
	if err != nil {
		return nil, mapDriverErr(err)
	}
	return result{lastInsertID: res.LastInsertID, rowsAffected: res.RowsAffected}, nil
}

func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamedValues(args))
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.closed.Load() {
		return nil, mapDriverErr(db.ErrClosed)
	}
	if err := s.conn.checkOpen(); err != nil {
		return nil, err
	}
	if s.ps == nil {
		return nil, mapDriverErr(db.ErrClosed)
	}
	var argBuf [8]any
	goArgs, err := convertNamedValuesInto(args, &argBuf)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	var r *db.Rows
	if curTx := s.conn.tx.Load(); curTx != nil {
		if curTx.readOnly {
			r, err = s.ps.QueryReadTx(ctx, curTx.rtx, goArgs...)
		} else {
			r, err = s.ps.QueryWriteTx(ctx, curTx.wtx, goArgs...)
		}
	} else {
		r, err = s.ps.Query(ctx, goArgs...)
	}
	if err != nil {
		return nil, mapDriverErr(err)
	}
	return &rows{rows: r}, nil
}

func valuesToNamedValues(args []driver.Value) []driver.NamedValue {
	if len(args) == 0 {
		return nil
	}
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

type result struct {
	lastInsertID int64
	rowsAffected int64
}

func (r result) LastInsertId() (int64, error) {
	return r.lastInsertID, nil
}

func (r result) RowsAffected() (int64, error) {
	return r.rowsAffected, nil
}

type rows struct {
	rows *db.Rows
	cols []string
}

var (
	_ driver.Rows                           = (*rows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*rows)(nil)
	_ driver.RowsColumnTypeNullable         = (*rows)(nil)
)

func (r *rows) Columns() []string {
	if r.cols == nil && r.rows != nil {
		r.cols = r.rows.Columns()
	}
	return r.cols
}

func (r *rows) Close() error {
	if r.rows == nil {
		return nil
	}
	return mapDriverErr(r.rows.Close())
}

func (r *rows) Next(dest []driver.Value) error {
	if r.rows == nil {
		return io.EOF
	}
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return mapDriverErr(err)
		}
		return io.EOF
	}
	return mapDriverErr(r.rows.ScanDriverRow(dest))
}

func (r *rows) ColumnTypeDatabaseTypeName(index int) string {
	if r.rows == nil {
		return ""
	}
	tn, _, _ := r.rows.ColumnTypeInfo(index)
	return tn
}

func (r *rows) ColumnTypeNullable(index int) (nullable, ok bool) {
	if r.rows == nil {
		return false, false
	}
	_, nullable, ok = r.rows.ColumnTypeInfo(index)
	return nullable, ok
}
