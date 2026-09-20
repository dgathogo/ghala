// Package storage manages physical database file I/O, Page 0 headers, and page allocation/freelist recycling.
package storage

import (
	"github.com/dgathogo/zenithdb/internal/page"
)

// ID represents a 32-bit unique page identifier.
type ID = page.ID

const (
	// PageSize is the fixed size in bytes of an 8KB ZenithDB page.
	PageSize = page.PageSize

	// MaxPayloadSize is the maximum payload space in an 8KB slotted page.
	MaxPayloadSize = page.MaxPayloadSize

	// MaxRowSize is the hard maximum row boundary for a single record payload.
	MaxRowSize = page.MaxRowSize
)

// Buffer is a fixed 8192-byte array representing an in-memory page.
type Buffer = page.Buffer

// EpochReclaimer manages memory reclamation for concurrent reader threads.
type EpochReclaimer = page.EpochReclaimer

// NewEpochReclaimer creates an initialized EpochReclaimer.
var NewEpochReclaimer = page.NewEpochReclaimer

var (
	// GetBuffer retrieves an 8KB page buffer from the pool.
	GetBuffer = page.GetBuffer

	// PutBuffer returns an 8KB page buffer to the pool.
	PutBuffer = page.PutBuffer
)

var (
	// ErrInvalidPageSize indicates a buffer does not match PageSize (8192 bytes).
	ErrInvalidPageSize = page.ErrInvalidPageSize

	// ErrShortRead indicates fewer than PageSize bytes were read.
	ErrShortRead = page.ErrShortRead

	// ErrShortWrite indicates fewer than PageSize bytes were written.
	ErrShortWrite = page.ErrShortWrite

	// ErrFileClosed indicates an operation was attempted on a closed file manager.
	ErrFileClosed = page.ErrFileClosed

	// ErrFileTooLarge indicates the database file size exceeds uint32 page capacity.
	ErrFileTooLarge = page.ErrFileTooLarge

	// SafePageCount converts a byte file size to a 32-bit page count safely without integer overflow.
	SafePageCount = page.SafePageCount
)
