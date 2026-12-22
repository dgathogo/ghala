// Package btree implements Ghala's Format v1 clustered int64 Table and secondary Index B+Trees
// with slotted page codecs, TOAST overflow chains, bulk loading, verification, and bidirectional cursors.
package btree

import (
	"errors"
	"fmt"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// Format v1 B+Tree structural limits.
const (
	MaxTreeDepth      = 32
	MaxInlineCellSize = record.DefaultInlineTargetBytes // 1,900 B
)

// Sentinel errors returned by internal/btree.
var (
	ErrDuplicateKey    = errors.New("btree: duplicate key")
	ErrKeyNotFound     = errors.New("btree: key not found")
	ErrCorruptTree     = errors.New("btree: corrupt B+Tree page or structure")
	ErrDepthExceeded   = errors.New("btree: maximum tree depth exceeded")
	ErrInvalidArgument = errors.New("btree: invalid argument")
	ErrCursorClosed    = errors.New("btree: cursor closed")
	ErrValueTooLarge   = errors.New("btree: value exceeds maximum byte length")
)

func wrapPageErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, page.ErrCorruptPage) ||
		errors.Is(err, page.ErrInvalidPageKind) ||
		errors.Is(err, page.ErrInvalidPageID) ||
		errors.Is(err, pager.ErrInvalidPageID) {
		return fmt.Errorf("%w: %w", ErrCorruptTree, err)
	}
	return err
}

func wrapToastVerifyErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, record.ErrCorruptToast) ||
		errors.Is(err, page.ErrCorruptPage) ||
		errors.Is(err, page.ErrInvalidPageKind) ||
		errors.Is(err, page.ErrInvalidPageID) ||
		errors.Is(err, pager.ErrInvalidPageID) {
		return fmt.Errorf("%w: %w", ErrCorruptTree, err)
	}
	return err
}

func resolveMaxValueBytes(maxValueBytes uint32) (uint32, error) {
	if maxValueBytes == 0 {
		return record.DefaultMaxValueBytes, nil
	}
	if maxValueBytes > record.MaxAllowedValueBytes {
		return 0, fmt.Errorf("%w: maxValueBytes %d exceeds %d",
			ErrInvalidArgument, maxValueBytes, record.MaxAllowedValueBytes)
	}
	return maxValueBytes, nil
}
