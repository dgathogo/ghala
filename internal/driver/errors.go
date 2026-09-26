package driver

import (
	"github.com/dgathogo/zenithdb/internal/engine"
)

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

	// ErrUnknownType indicates an unknown or unmapped type reference.
	ErrUnknownType = engine.ErrUnknownType

	// ErrInvalidEnumLabel indicates a string is not a member of the target enum.
	ErrInvalidEnumLabel = engine.ErrInvalidEnumLabel

	// ErrTypeInUse indicates a type or enum is actively referenced by tables/types.
	ErrTypeInUse = engine.ErrTypeInUse

	// ErrSchemaMismatch indicates a schema or version mismatch.
	ErrSchemaMismatch = engine.ErrSchemaMismatch

	// ErrCorruptedRow indicates a corrupted row record.
	ErrCorruptedRow = engine.ErrCorruptedRow

	// ErrCorruptedCatalog indicates a corrupted catalog.
	ErrCorruptedCatalog = engine.ErrCorruptedCatalog

	// ErrTxClosed indicates an operation was executed on a closed transaction.
	ErrTxClosed = engine.ErrTxClosed

	// ErrDatabaseClosed indicates an operation was attempted on a closed database.
	ErrDatabaseClosed = engine.ErrDatabaseClosed
)
