// Package driver implements Go's database/sql/driver interface over *db.Engine.
package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"sync/atomic"

	"ghala.dev/internal/db"
)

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
		return nil, err
	}
	eng, err := db.Open(context.Background(), cleanPath, opts)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	return &dsnConnector{
		path:  cleanPath,
		opts:  opts,
		owned: true,
	}, nil
}

// NewConnectorForEngine returns a non-owning driver.Connector backed by eng.
// Calling Close on the returned connector does not close eng.
func NewConnectorForEngine(eng *db.Engine) driver.Connector {
	return NewEngineConnector(eng, false)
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
	if c.closed.Load() {
		return nil, db.ErrClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return nil, db.ErrClosed
	}
	if c.eng == nil {
		if c.path == "" {
			return nil, db.ErrClosed
		}
		eng, err := db.Open(ctx, c.path, c.opts)
		if err != nil {
			return nil, err
		}
		clear(c.opts.EncryptionKey)
		c.opts.EncryptionKey = nil
		c.eng = eng
	}
	return &conn{eng: c.eng}, nil
}

func (c *dsnConnector) Driver() driver.Driver {
	return &Driver{}
}

func (c *dsnConnector) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.mu.Lock()
	eng := c.eng
	owned := c.owned
	c.eng = nil
	clear(c.opts.EncryptionKey)
	c.opts.EncryptionKey = nil
	c.mu.Unlock()

	if owned && eng != nil {
		return eng.Close()
	}
	return nil
}
