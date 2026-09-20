package index

import (
	"errors"

	"github.com/dgathogo/zenithdb/internal/page"
)

var (
	// ErrConstraintViolation indicates a unique/PK constraint would be violated by an insert or update.
	ErrConstraintViolation = errors.New("unique constraint violation")

	// ErrNullNotAllowed indicates a NULL value was supplied for a unique/PK indexed column.
	ErrNullNotAllowed = errors.New("NULL value not allowed in unique index")
)

// UniqueConstraint enforces synchronous Primary Key / UNIQUE constraint validation.
//
// Unique/PK validations cannot be asynchronously deferred. Before an INSERT or UPDATE succeeds,
// the engine must synchronously inspect both the B+Tree and all active session queues
// (Uncommitted Session Queue + Global Committed Index Queue) to confirm no duplicate key exists.
// NULL values are rejected in unique indexes (NULLs are never indexed).
type UniqueConstraint struct {
	q *DeferredIndexQueue
}

// NewUniqueConstraint creates a unique constraint checker bound to the given index queue.
func NewUniqueConstraint(q *DeferredIndexQueue) *UniqueConstraint {
	return &UniqueConstraint{q: q}
}

// CheckInsert validates that inserting a new row with the given key is allowed.
// Returns ErrNullNotAllowed if the key is NULL, or ErrConstraintViolation if the key already
// exists in the B+Tree or any pending queue.
func (uc *UniqueConstraint) CheckInsert(key []byte, keyIsNull bool, treeRowID page.RowID, treeFound bool) error {
	if keyIsNull {
		return ErrNullNotAllowed
	}
	_, found := uc.q.Lookup(key, treeRowID, treeFound)
	if found {
		return ErrConstraintViolation
	}
	return nil
}

// CheckUpdate validates that updating a row to the given key is allowed.
// Updating a row to a key it already owns is permitted; updating to a key owned by a different
// row is rejected. NULL keys are rejected.
func (uc *UniqueConstraint) CheckUpdate(
	key []byte,
	keyIsNull bool,
	treeRowID page.RowID,
	treeFound bool,
	currentRowID page.RowID,
) error {
	if keyIsNull {
		return ErrNullNotAllowed
	}
	rowID, found := uc.q.Lookup(key, treeRowID, treeFound)
	if found && rowID != currentRowID {
		return ErrConstraintViolation
	}
	return nil
}
