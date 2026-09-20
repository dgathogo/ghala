// Package zenith provides a pure Go embedded database engine with PRQL support.
package zenith

import (
	"database/sql"

	driverpkg "github.com/dgathogo/zenithdb/internal/driver"
	"github.com/dgathogo/zenithdb/internal/engine"
)

// Driver is the Zenith database/sql driver.
type Driver = driverpkg.Driver

// ScanStruct maps query row columns into flat or nested struct fields using zenithdb struct tags.
var ScanStruct = driverpkg.ScanStruct

// Sentinel errors for errors.Is comparisons.
var (
	// ErrConstraintViolation indicates a primary key or unique index constraint collision.
	ErrConstraintViolation = engine.ErrConstraintViolation

	// ErrRowTooLarge indicates row binary payload exceeds 8100 bytes.
	ErrRowTooLarge = engine.ErrRowTooLarge

	// ErrTableNotFound indicates a reference to an undefined table.
	ErrTableNotFound = engine.ErrTableNotFound

	// ErrColumnNotFound indicates a reference to an undefined column or struct field.
	ErrColumnNotFound = engine.ErrColumnNotFound

	// ErrTypeMismatch indicates an expression type mismatch.
	ErrTypeMismatch = engine.ErrTypeMismatch

	// ErrTxClosed indicates an operation was executed on a closed transaction.
	ErrTxClosed = engine.ErrTxClosed

	// ErrDatabaseClosed indicates an operation was attempted on a closed database.
	ErrDatabaseClosed = engine.ErrDatabaseClosed
)

// Open opens a Zenith database handle via database/sql.
func Open(dsn string) (*sql.DB, error) {
	return sql.Open("zenith", dsn)
}
