//go:build !cgosqlite

package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
)

func init() {
	sql.Register("cgosqlite", &cgoSQLiteStubDriver{})
}

type cgoSQLiteStubDriver struct{}

func (d *cgoSQLiteStubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("cgosqlite backend requires building/running with CGO_ENABLED=1 -tags cgosqlite")
}

func (d *cgoSQLiteStubDriver) CheckHealth(_ context.Context) error {
	return nil
}
