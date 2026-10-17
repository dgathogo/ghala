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

	// ErrRowTooLarge indicates the row binary payload exceeds the maximum row size.
	ErrRowTooLarge = engine.ErrRowTooLarge

	// ErrTableNotFound indicates a reference to an undefined table.
	ErrTableNotFound = engine.ErrTableNotFound

	// ErrColumnNotFound indicates a reference to an undefined column or struct field.
	ErrColumnNotFound = engine.ErrColumnNotFound

	// ErrTypeMismatch indicates an expression type mismatch.
	ErrTypeMismatch = engine.ErrTypeMismatch

	// ErrUnknownType indicates an unmapped or unresolvable type reference.
	ErrUnknownType = engine.ErrUnknownType

	// ErrInvalidEnumLabel indicates a string does not match any declared enum label.
	ErrInvalidEnumLabel = engine.ErrInvalidEnumLabel

	// ErrTypeInUse indicates a type or enum is actively referenced and cannot be dropped.
	ErrTypeInUse = engine.ErrTypeInUse

	// ErrSchemaMismatch indicates a schema or version mismatch.
	ErrSchemaMismatch = engine.ErrSchemaMismatch

	// ErrCorruptedRow indicates a structurally corrupted row binary record.
	ErrCorruptedRow = engine.ErrCorruptedRow

	// ErrCorruptedCatalog indicates a corrupted catalog slotted page.
	ErrCorruptedCatalog = engine.ErrCorruptedCatalog

	// ErrTxClosed indicates an operation was executed on a closed transaction.
	ErrTxClosed = engine.ErrTxClosed

	// ErrDatabaseClosed indicates an operation was attempted on a closed database.
	ErrDatabaseClosed = engine.ErrDatabaseClosed

	// ErrDatabaseLocked indicates the database file is already locked by another
	// process. Concurrent multi-process access is not supported.
	ErrDatabaseLocked = engine.ErrDatabaseLocked

	// ErrTransactionActive indicates an admin `begin` while a transaction is
	// already open on the session.
	ErrTransactionActive = engine.ErrTransactionActive

	// ErrNoTransaction indicates an admin `commit` or `rollback` without an
	// open transaction on the session.
	ErrNoTransaction = engine.ErrNoTransaction

	// ErrUnsupportedAdminStmt indicates an unrecognized admin statement kind.
	ErrUnsupportedAdminStmt = engine.ErrUnsupportedAdminStmt
)

// Open opens a Zenith database handle via database/sql.
func Open(dsn string) (*sql.DB, error) {
	return sql.Open("zenith", dsn)
}
