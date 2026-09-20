package index

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func newUniqueQueue(t *testing.T) (*wal.Writer, *UniqueConstraint) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, "test.wal"))
	if err != nil {
		t.Fatalf("OpenWALWriter failed: %v", err)
	}
	q := NewDeferredIndexQueue(w)
	return w, NewUniqueConstraint(q)
}

func TestUniqueConstraint_InsertNullRejected(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	if err := uc.CheckInsert(nil, true, 0, false); !errors.Is(err, ErrNullNotAllowed) {
		t.Errorf("expected ErrNullNotAllowed for NULL insert, got %v", err)
	}
}

func TestUniqueConstraint_InsertDuplicateRejected(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	// Key already exists in the B+Tree
	if err := uc.CheckInsert([]byte("dup"), false, page.NewRowID(1, 0), true); !errors.Is(err, ErrConstraintViolation) {
		t.Errorf("expected ErrConstraintViolation for duplicate insert, got %v", err)
	}
}

func TestUniqueConstraint_InsertNewKeyAllowed(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	if err := uc.CheckInsert([]byte("new-key"), false, 0, false); err != nil {
		t.Errorf("expected no error for new key insert, got %v", err)
	}
}

func TestUniqueConstraint_InsertDuplicateInSessionRejected(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	// Key inserted in the session queue (not yet in B+Tree)
	_ = uc.q.EnqueueInsert([]byte("pending"), page.NewRowID(2, 0))

	// A second insert of the same key must be rejected (session queue inspected)
	if err := uc.CheckInsert([]byte("pending"), false, 0, false); !errors.Is(err, ErrConstraintViolation) {
		t.Errorf("expected ErrConstraintViolation for session-queue duplicate, got %v", err)
	}
}

func TestUniqueConstraint_InsertDuplicateInCommittedRejected(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	// Key committed but not yet flushed
	_ = uc.q.EnqueueInsert([]byte("committed"), page.NewRowID(3, 0))
	_ = uc.q.Commit(1)

	if err := uc.CheckInsert([]byte("committed"), false, 0, false); !errors.Is(err, ErrConstraintViolation) {
		t.Errorf("expected ErrConstraintViolation for committed-queue duplicate, got %v", err)
	}
}

func TestUniqueConstraint_UpdateSameRowAllowed(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	// Updating row 5 to a key it already owns is allowed
	if err := uc.CheckUpdate([]byte("key"), false, page.NewRowID(5, 0), true, page.NewRowID(5, 0)); err != nil {
		t.Errorf("expected no error updating same row, got %v", err)
	}
}

func TestUniqueConstraint_UpdateDifferentRowRejected(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	// Updating row 6 to a key owned by row 5 must be rejected
	if err := uc.CheckUpdate(
		[]byte("key"),
		false,
		page.NewRowID(5, 0),
		true,
		page.NewRowID(6, 0),
	); !errors.Is(
		err,
		ErrConstraintViolation,
	) {
		t.Errorf("expected ErrConstraintViolation updating to another row's key, got %v", err)
	}
}

func TestUniqueConstraint_UpdateNullRejected(t *testing.T) {
	wal, uc := newUniqueQueue(t)
	defer wal.Close()

	if err := uc.CheckUpdate(nil, true, 0, false, page.NewRowID(1, 0)); !errors.Is(err, ErrNullNotAllowed) {
		t.Errorf("expected ErrNullNotAllowed for NULL update, got %v", err)
	}
}
