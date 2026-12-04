// Package driver provides a database/sql driver for Ghala.
package driver

import (
	"database/sql"
	"database/sql/driver"

	"ghala.dev/internal/engine"
)

func init() {
	sql.Register("ghala", &Driver{})
}

// Driver implements database/sql/driver.Driver.
type Driver struct{}

// Open opens a database connection to the specified DSN.
func (d *Driver) Open(name string) (driver.Conn, error) {
	cfg, err := ParseDSN(name)
	if err != nil {
		return nil, err
	}

	sess, err := engine.OpenSessionWithOptions(cfg.Path, engine.Options{
		BusyTimeout:         cfg.BusyTimeout,
		StagedRowLimit:      cfg.StagedRowLimit,
		BufferPoolFrames:    cfg.BufferPoolFrames,
		MaxBufferPoolFrames: cfg.MaxBufferPoolFrames,
		Durability:          cfg.Durability,
		ReadOnly:            cfg.ReadOnly,
	})
	if err != nil {
		return nil, err
	}
	return &Conn{session: sess}, nil
}
