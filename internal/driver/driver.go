// Package driver implements Go's database/sql/driver interface over *db.Engine.
package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"ghala.dev/internal/db"
)

var errorMapper atomic.Pointer[func(error) error]

// SetErrorMapper registers an optional mapper invoked on non-sentinel driver
// errors before they escape to database/sql callers.
func SetErrorMapper(fn func(error) error) {
	if fn == nil {
		errorMapper.Store(nil)
		return
	}
	errorMapper.Store(&fn)
}

func mapDriverErr(err error) error {
	if err == nil ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, driver.ErrSkip) ||
		errors.Is(err, driver.ErrRemoveArgument) {
		return err
	}
	if fn := errorMapper.Load(); fn != nil && *fn != nil {
		return (*fn)(err)
	}
	return err
}

func init() {
	sql.Register("ghala", &Driver{})
}

// Driver implements database/sql/driver.Driver and driver.DriverContext.
type Driver struct{}

var (
	_ driver.Driver        = (*Driver)(nil)
	_ driver.DriverContext = (*Driver)(nil)
)

// Open opens a new standalone connection to the database specified by name.
func (d *Driver) Open(name string) (driver.Conn, error) {
	cleanPath, opts, err := ParseDSN(name)
	defer clear(opts.EncryptionKey)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	eng, err := db.Open(context.Background(), cleanPath, opts)
	if err != nil {
		return nil, mapDriverErr(err)
	}
	return &conn{eng: eng, closeEng: true}, nil
}

// OpenConnector parses name and returns a reusable driver.Connector.
func (d *Driver) OpenConnector(name string) (driver.Connector, error) {
	return Connector(name)
}

// Connector parses pathOrDSN and returns a reusable driver.Connector that owns its engine.
func Connector(pathOrDSN string) (driver.Connector, error) {
	cleanPath, opts, err := ParseDSN(pathOrDSN)
	if err != nil {
		clear(opts.EncryptionKey)
		return nil, mapDriverErr(err)
	}
	return &dsnConnector{
		path:  cleanPath,
		opts:  opts,
		owned: true,
	}, nil
}

// NewEngineConnector returns a driver.Connector backed by eng.
// If owned is true, closing the connector closes eng.
func NewEngineConnector(eng *db.Engine, owned bool) driver.Connector {
	return &dsnConnector{
		eng:   eng,
		owned: owned,
	}
}

type dsnConnector struct {
	mu     sync.Mutex
	path   string
	opts   db.Options
	eng    *db.Engine
	owned  bool
	closed atomic.Bool
}

func (c *dsnConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, mapDriverErr(err)
		}
	}
	if c.closed.Load() {
		return nil, mapDriverErr(db.ErrClosed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, mapDriverErr(err)
		}
	}
	if c.closed.Load() {
		return nil, mapDriverErr(db.ErrClosed)
	}
	if c.eng == nil {
		if c.path == "" {
			return nil, mapDriverErr(db.ErrClosed)
		}
		eng, err := db.Open(ctx, c.path, c.opts)
		if err != nil {
			return nil, mapDriverErr(err)
		}
		clear(c.opts.EncryptionKey)
		c.opts.EncryptionKey = nil
		c.eng = eng
	}
	if c.eng.IsClosed() {
		return nil, mapDriverErr(db.ErrClosed)
	}
	return &conn{eng: c.eng, parentClosed: &c.closed}, nil
}

func (c *dsnConnector) Driver() driver.Driver {
	return &Driver{}
}

func (c *dsnConnector) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return nil
	}
	var err error
	if c.owned && c.eng != nil {
		err = c.eng.Close()
		// Keep c.eng intact and closed=false on retryable ErrTxState.
		if errors.Is(err, db.ErrTxState) {
			return mapDriverErr(err)
		}
	}
	c.closed.Store(true)
	c.eng = nil
	clear(c.opts.EncryptionKey)
	c.opts.EncryptionKey = nil
	return mapDriverErr(err)
}
