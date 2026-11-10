// Package driver provides a database/sql driver for ZenithDB.
package driver

import (
	"database/sql"
	"database/sql/driver"

	"github.com/dgathogo/zenithdb/internal/engine"
)

func init() {
	sql.Register("zenith", &Driver{})
}

// Driver implements database/sql/driver.Driver.
type Driver struct{}

// Open opens a database connection to the specified DSN.
func (d *Driver) Open(name string) (driver.Conn, error) {
	cfg, err := ParseDSN(name)
	if err != nil {
		return nil, err
	}

	db, err := engine.GetOrCreateWithOptions(cfg.Path, engine.Options{
		BusyTimeout: cfg.BusyTimeout,
		Durability:  cfg.Durability,
	})
	if err != nil {
		return nil, err
	}

	return &Conn{session: db.NewSession()}, nil
}
