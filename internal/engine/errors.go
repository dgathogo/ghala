package engine

import (
	"errors"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/storage"
)

var (
	// ErrConstraintViolation indicates a primary key or unique index constraint collision.
	ErrConstraintViolation = exec.ErrConstraintViolation

	// ErrRowTooLarge indicates the row binary payload exceeds page.MaxRowSize.
	ErrRowTooLarge = page.ErrRowTooLarge

	// ErrTableNotFound indicates a reference to an undefined table.
	ErrTableNotFound = errors.New("ghala: table not found")

	// ErrColumnNotFound indicates a reference to an undefined column or struct field.
	ErrColumnNotFound = exec.ErrColumnNotFound

	// ErrTypeMismatch indicates an expression or value type mismatch.
	ErrTypeMismatch = exec.ErrTypeMismatch

	// ErrUnknownType indicates an unmapped or unresolvable type reference.
	ErrUnknownType = catalog.ErrUnknownType

	// ErrInvalidEnumLabel indicates a string does not match any declared enum label.
	ErrInvalidEnumLabel = exec.ErrInvalidEnumLabel

	// ErrTypeInUse indicates a type or enum is actively referenced and cannot be dropped.
	ErrTypeInUse = catalog.ErrTypeInUse

	// ErrSchemaMismatch indicates a schema or version mismatch.
	ErrSchemaMismatch = encoding.ErrSchemaMismatch

	// ErrCorruptedRow indicates a structurally corrupted row binary record.
	ErrCorruptedRow = encoding.ErrCorruptedRow

	// ErrCorruptedCatalog indicates a corrupted catalog slotted page.
	ErrCorruptedCatalog = catalog.ErrCorruptedCatalog

	// ErrTxClosed indicates an operation was executed on a closed transaction.
	ErrTxClosed = errors.New("ghala: transaction closed")

	// ErrDatabaseClosed indicates an operation was attempted on a closed database.
	ErrDatabaseClosed = errors.New("ghala: database closed")

	// ErrDatabaseBusy indicates a writer could not take the database's exclusive
	// write gate within the configured busy timeout because another transaction
	// holds it. The wait is bounded by the DSN's busy_timeout option (default
	// 5s); retrying is safe.
	ErrDatabaseBusy = errors.New("ghala: database busy")

	// ErrRowsInvalidated indicates an open read stream was closed because its
	// transaction ended or a new statement ran in the same transaction. The
	// stream must not be read further; Close is still safe.
	ErrRowsInvalidated = errors.New("ghala: rows invalidated")

	// ErrTransactionActive indicates an admin `begin` while a transaction is
	// already open on the session.
	ErrTransactionActive = errors.New("ghala: transaction already active")

	// ErrNoTransaction indicates an admin `commit` or `rollback` without an
	// open transaction on the session.
	ErrNoTransaction = errors.New("ghala: no active transaction")

	// ErrSavepointNotFound indicates `rollback to <name>` named a savepoint that
	// does not exist in the current transaction.
	ErrSavepointNotFound = errors.New("ghala: savepoint not found")

	// ErrSavepointExists indicates `savepoint <name>` reused a name already
	// active in the current transaction.
	ErrSavepointExists = errors.New("ghala: savepoint already exists")

	// ErrUnsupportedAdminStmt indicates an unrecognized admin statement kind.
	// The parser only emits the known kinds, so this guards the dispatch's
	// default case.
	ErrUnsupportedAdminStmt = errors.New("ghala: unsupported admin statement")

	// ErrDatabaseLocked indicates the database file is already locked by another
	// process. Concurrent multi-process access is not supported.
	ErrDatabaseLocked = storage.ErrDatabaseLocked

	// ErrImportSource indicates a `create table … from_csv/from_text` import's
	// CSV source could not be read or parsed.
	ErrImportSource = errors.New("ghala: invalid import source")

	// ErrBackupUnsupported indicates `backup to` was issued against an in-memory
	// database, which has no base file to copy.
	ErrBackupUnsupported = errors.New("ghala: backup requires a file-backed database")

	// ErrInvalidBackupPath indicates a backup destination that is empty, cannot be
	// resolved, or names the source database itself.
	ErrInvalidBackupPath = errors.New("ghala: invalid backup path")

	// ErrReadOnly indicates a write, DDL, or mutating administrative operation
	// was attempted on a read-only database handle or read-only transaction.
	ErrReadOnly = errors.New("ghala: database or transaction is read-only")
)
