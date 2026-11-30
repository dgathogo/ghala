//go:build cgosqlite

package main

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>

static sqlite3_destructor_type zenith_sqlite_transient(void) {
	return SQLITE_TRANSIENT;
}
*/
import "C"

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"unsafe"
)

func init() {
	sql.Register("cgosqlite", &cgoSQLiteDriver{})
}

type cgoSQLiteDriver struct{}

func (d *cgoSQLiteDriver) Open(dsn string) (driver.Conn, error) {
	path, _, _ := strings.Cut(dsn, "?")
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))

	var db *C.sqlite3
	flags := C.SQLITE_OPEN_READWRITE | C.SQLITE_OPEN_CREATE | C.SQLITE_OPEN_NOMUTEX
	if rc := C.sqlite3_open_v2(cpath, &db, C.int(flags), nil); rc != C.SQLITE_OK {
		msg := "open error"
		if db != nil {
			msg = C.GoString(C.sqlite3_errmsg(db))
			_ = C.sqlite3_close(db)
		}
		return nil, fmt.Errorf("cgosqlite open %q: %s", path, msg)
	}
	C.sqlite3_busy_timeout(db, 5000)
	return &cgoSQLiteConn{db: db}, nil
}

type cgoSQLiteConn struct {
	db *C.sqlite3
}

func (c *cgoSQLiteConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *cgoSQLiteConn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	stmt, tail, err := c.prepareOne(query)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(tail) != "" {
		_ = C.sqlite3_finalize(stmt)
		return nil, errors.New("cgosqlite: Prepare supports a single SQL statement")
	}
	nParams := int(C.sqlite3_bind_parameter_count(stmt))
	return &cgoSQLiteStmt{conn: c, stmt: stmt, numInput: nParams}, nil
}

func (c *cgoSQLiteConn) prepareOne(query string) (*C.sqlite3_stmt, string, error) {
	cquery := C.CString(query)
	defer C.free(unsafe.Pointer(cquery))
	var stmt *C.sqlite3_stmt
	var ctail *C.char
	if rc := C.sqlite3_prepare_v2(c.db, cquery, C.int(len(query)), &stmt, &ctail); rc != C.SQLITE_OK {
		return nil, "", c.lastErr(rc)
	}
	var tail string
	if ctail != nil {
		tail = C.GoString(ctail)
	}
	return stmt, tail, nil
}

func (c *cgoSQLiteConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) == 0 {
		cquery := C.CString(query)
		defer C.free(unsafe.Pointer(cquery))
		var cerr *C.char
		if rc := C.sqlite3_exec(c.db, cquery, nil, nil, &cerr); rc != C.SQLITE_OK {
			msg := fmt.Sprintf("sqlite error %d", rc)
			if cerr != nil {
				msg = C.GoString(cerr)
				C.sqlite3_free(unsafe.Pointer(cerr))
			}
			return nil, fmt.Errorf("cgosqlite exec: %s", msg)
		}
		changes := int64(C.sqlite3_changes64(c.db))
		lastID := int64(C.sqlite3_last_insert_rowid(c.db))
		return cgoSQLiteResult{lastID: lastID, affected: changes}, nil
	}
	stmt, tail, err := c.prepareOne(query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = C.sqlite3_finalize(stmt) }()
	if strings.TrimSpace(tail) != "" {
		return nil, errors.New("cgosqlite: parameterized Exec supports a single statement")
	}
	if err := bindNamedValues(c, stmt, args); err != nil {
		return nil, err
	}
	for {
		rc := C.sqlite3_step(stmt)
		switch rc {
		case C.SQLITE_ROW:
			continue
		case C.SQLITE_DONE:
			return cgoSQLiteResult{
				lastID:   int64(C.sqlite3_last_insert_rowid(c.db)),
				affected: int64(C.sqlite3_changes64(c.db)),
			}, nil
		default:
			return nil, c.lastErr(rc)
		}
	}
}

func (c *cgoSQLiteConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	stmt, _, err := c.prepareOne(query)
	if err != nil {
		return nil, err
	}
	if err := bindNamedValues(c, stmt, args); err != nil {
		_ = C.sqlite3_finalize(stmt)
		return nil, err
	}
	nCols := int(C.sqlite3_column_count(stmt))
	cols := make([]string, nCols)
	for i := range nCols {
		cols[i] = C.GoString(C.sqlite3_column_name(stmt, C.int(i)))
	}
	return &cgoSQLiteRows{conn: c, stmt: stmt, cols: cols, finalizeOnClose: true}, nil
}

func (c *cgoSQLiteConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *cgoSQLiteConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if _, err := c.ExecContext(ctx, "BEGIN", nil); err != nil {
		return nil, err
	}
	return &cgoSQLiteTx{conn: c}, nil
}

func (c *cgoSQLiteConn) Close() error {
	if c.db == nil {
		return nil
	}
	rc := C.sqlite3_close(c.db)
	c.db = nil
	if rc != C.SQLITE_OK {
		return fmt.Errorf("cgosqlite close: code %d", rc)
	}
	return nil
}

func (c *cgoSQLiteConn) lastErr(rc C.int) error {
	if c.db != nil {
		return fmt.Errorf("cgosqlite (%d): %s", int(rc), C.GoString(C.sqlite3_errmsg(c.db)))
	}
	return fmt.Errorf("cgosqlite (%d)", int(rc))
}

type cgoSQLiteTx struct {
	conn *cgoSQLiteConn
}

func (t *cgoSQLiteTx) Commit() error {
	_, err := t.conn.ExecContext(context.Background(), "COMMIT", nil)
	return err
}

func (t *cgoSQLiteTx) Rollback() error {
	_, err := t.conn.ExecContext(context.Background(), "ROLLBACK", nil)
	return err
}

type cgoSQLiteStmt struct {
	conn     *cgoSQLiteConn
	stmt     *C.sqlite3_stmt
	numInput int
}

func (s *cgoSQLiteStmt) Close() error {
	if s.stmt != nil {
		_ = C.sqlite3_finalize(s.stmt)
		s.stmt = nil
	}
	return nil
}

func (s *cgoSQLiteStmt) NumInput() int {
	return s.numInput
}

func (s *cgoSQLiteStmt) Exec(args []driver.Value) (driver.Result, error) {
	nv := valuesToNamed(args)
	return s.ExecContext(context.Background(), nv)
}

func (s *cgoSQLiteStmt) ExecContext(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
	_ = C.sqlite3_reset(s.stmt)
	_ = C.sqlite3_clear_bindings(s.stmt)
	if err := bindNamedValues(s.conn, s.stmt, args); err != nil {
		return nil, err
	}
	for {
		rc := C.sqlite3_step(s.stmt)
		switch rc {
		case C.SQLITE_ROW:
			continue
		case C.SQLITE_DONE:
			_ = C.sqlite3_reset(s.stmt)
			return cgoSQLiteResult{
				lastID:   int64(C.sqlite3_last_insert_rowid(s.conn.db)),
				affected: int64(C.sqlite3_changes64(s.conn.db)),
			}, nil
		default:
			_ = C.sqlite3_reset(s.stmt)
			return nil, s.conn.lastErr(rc)
		}
	}
}

func (s *cgoSQLiteStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *cgoSQLiteStmt) QueryContext(_ context.Context, args []driver.NamedValue) (driver.Rows, error) {
	_ = C.sqlite3_reset(s.stmt)
	_ = C.sqlite3_clear_bindings(s.stmt)
	if err := bindNamedValues(s.conn, s.stmt, args); err != nil {
		return nil, err
	}
	nCols := int(C.sqlite3_column_count(s.stmt))
	cols := make([]string, nCols)
	for i := range nCols {
		cols[i] = C.GoString(C.sqlite3_column_name(s.stmt, C.int(i)))
	}
	return &cgoSQLiteRows{conn: s.conn, stmt: s.stmt, cols: cols, finalizeOnClose: false}, nil
}

type cgoSQLiteRows struct {
	conn            *cgoSQLiteConn
	stmt            *C.sqlite3_stmt
	cols            []string
	finalizeOnClose bool
	closed          bool
}

func (r *cgoSQLiteRows) Columns() []string { return r.cols }

func (r *cgoSQLiteRows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.finalizeOnClose {
		_ = C.sqlite3_finalize(r.stmt)
	} else {
		_ = C.sqlite3_reset(r.stmt)
	}
	return nil
}

func (r *cgoSQLiteRows) Next(dest []driver.Value) error {
	if r.closed {
		return io.EOF
	}
	rc := C.sqlite3_step(r.stmt)
	switch rc {
	case C.SQLITE_DONE:
		return io.EOF
	case C.SQLITE_ROW:
		for i := range r.cols {
			ci := C.int(i)
			switch C.sqlite3_column_type(r.stmt, ci) {
			case C.SQLITE_NULL:
				dest[i] = nil
			case C.SQLITE_INTEGER:
				dest[i] = int64(C.sqlite3_column_int64(r.stmt, ci))
			case C.SQLITE_FLOAT:
				dest[i] = float64(C.sqlite3_column_double(r.stmt, ci))
			case C.SQLITE_TEXT:
				ptr := C.sqlite3_column_text(r.stmt, ci)
				n := C.sqlite3_column_bytes(r.stmt, ci)
				dest[i] = C.GoStringN((*C.char)(unsafe.Pointer(ptr)), n)
			case C.SQLITE_BLOB:
				ptr := C.sqlite3_column_blob(r.stmt, ci)
				n := C.sqlite3_column_bytes(r.stmt, ci)
				if ptr == nil || n == 0 {
					dest[i] = []byte{}
				} else {
					dest[i] = C.GoBytes(ptr, n)
				}
			}
		}
		return nil
	default:
		return r.conn.lastErr(rc)
	}
}

type cgoSQLiteResult struct {
	lastID   int64
	affected int64
}

func (r cgoSQLiteResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r cgoSQLiteResult) RowsAffected() (int64, error) { return r.affected, nil }

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

func bindNamedValues(conn *cgoSQLiteConn, stmt *C.sqlite3_stmt, args []driver.NamedValue) error {
	for idx, a := range args {
		pos := C.int(a.Ordinal)
		if pos <= 0 {
			pos = C.int(idx + 1)
		}
		var rc C.int
		switch v := a.Value.(type) {
		case nil:
			rc = C.sqlite3_bind_null(stmt, pos)
		case int64:
			rc = C.sqlite3_bind_int64(stmt, pos, C.sqlite3_int64(v))
		case float64:
			rc = C.sqlite3_bind_double(stmt, pos, C.double(v))
		case bool:
			if v {
				rc = C.sqlite3_bind_int64(stmt, pos, 1)
			} else {
				rc = C.sqlite3_bind_int64(stmt, pos, 0)
			}
		case string:
			cs := C.CString(v)
			rc = C.sqlite3_bind_text(stmt, pos, cs, C.int(len(v)), C.zenith_sqlite_transient())
			C.free(unsafe.Pointer(cs))
		case []byte:
			if len(v) == 0 {
				rc = C.sqlite3_bind_blob(stmt, pos, nil, 0, nil)
			} else {
				rc = C.sqlite3_bind_blob(stmt, pos, unsafe.Pointer(&v[0]), C.int(len(v)), C.zenith_sqlite_transient())
			}
		default:
			return fmt.Errorf("cgosqlite: unsupported bind type %T", v)
		}
		if rc != C.SQLITE_OK {
			return conn.lastErr(rc)
		}
	}
	return nil
}
