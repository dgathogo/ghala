// Package ghala provides a pure Go embedded database engine with PRQL support.
package ghala

import (
	"database/sql"

	driverpkg "ghala.dev/internal/driver"
	"ghala.dev/internal/engine"
)

// Driver is the Ghala database/sql driver.
type Driver = driverpkg.Driver

// IntegrityReport summarizes structural verification checks run by VerifyFile.
type IntegrityReport = engine.IntegrityReport

// ScanStruct maps query row columns into flat or nested struct fields using ghala struct tags.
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

	// ErrDatabaseBusy indicates a writer waited longer than BusyTimeout for
	// the write lock or exclusive gate.
	ErrDatabaseBusy = engine.ErrDatabaseBusy

	// ErrRowsInvalidated indicates a row stream was invalidated by its
	// transaction ending or starting a new statement.
	ErrRowsInvalidated = engine.ErrRowsInvalidated

	// ErrSavepointNotFound indicates a rollback/release of an unknown savepoint.
	ErrSavepointNotFound = engine.ErrSavepointNotFound

	// ErrSavepointExists indicates a duplicate savepoint name in the same tx.
	ErrSavepointExists = engine.ErrSavepointExists

	// ErrImportSource indicates an invalid or unreadable import source.
	ErrImportSource = engine.ErrImportSource

	// ErrBackupUnsupported indicates backup is not supported for this database.
	ErrBackupUnsupported = engine.ErrBackupUnsupported

	// ErrInvalidBackupPath indicates an invalid backup destination path.
	ErrInvalidBackupPath = engine.ErrInvalidBackupPath

	// ErrReadOnly indicates a write, DDL, or mutating admin operation was
	// attempted on a read-only database handle or read-only transaction.
	ErrReadOnly = engine.ErrReadOnly
)

// Open opens a Ghala database handle via database/sql.
func Open(dsn string) (*sql.DB, error) {
	return sql.Open("ghala", dsn)
}

// VerifyFile opens the file-backed database at path, runs full structural
// integrity verification (headers, CRC32 checksums, B+Tree structure, heap/index
// bijection, overflow chains, foreign keys, and page ownership accounting), and
// closes the handle before returning the report.
func VerifyFile(path string) (*IntegrityReport, error) {
	db, err := engine.Open(path)
	if err != nil {
		return nil, err
	}
	rep, verr := db.VerifyIntegrity()
	if cerr := db.Close(); cerr != nil && verr == nil {
		return rep, cerr
	}
	return rep, verr
}
