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
		BusyTimeout:         cfg.BusyTimeout,
		BufferPoolFrames:    cfg.BufferPoolFrames,
		MaxBufferPoolFrames: cfg.MaxBufferPoolFrames,
		Durability:          cfg.Durability,
	})
	if err != nil {
		return nil, err
	}

	sess := db.NewSession()
	// GetOrCreateWithOptions acquired a reference and NewSession acquired one
	// for the session; release the opener's reference so Conn.Close drops the
	// count to zero when the last connection closes.
	_ = db.Release()
	return &Conn{session: sess}, nil
}
