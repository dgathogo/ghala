// Package engine provides the core embedded database engine, managing storage, transactions, catalog, WAL, and execution.
package engine

import (
	"errors"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/page"
)

var (
	// ErrConstraintViolation indicates a primary key or unique index constraint collision.
	ErrConstraintViolation = exec.ErrConstraintViolation

	// ErrRowTooLarge indicates row binary payload exceeds 8100 bytes.
	ErrRowTooLarge = page.ErrRowTooLarge

	// ErrTableNotFound indicates a reference to an undefined table.
	ErrTableNotFound = errors.New("zenithdb: table not found")

	// ErrColumnNotFound indicates a reference to an undefined column or struct field.
	ErrColumnNotFound = errors.New("zenithdb: column not found")

	// ErrTypeMismatch indicates an expression type mismatch.
	ErrTypeMismatch = errors.New("zenithdb: type mismatch")

	// ErrTxClosed indicates an operation was executed on a closed transaction.
	ErrTxClosed = errors.New("zenithdb: transaction closed")

	// ErrDatabaseClosed indicates an operation was attempted on a closed database.
	ErrDatabaseClosed = errors.New("zenithdb: database closed")
)
