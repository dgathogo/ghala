package page

import (
	"errors"
	"math"
	"sync"
)

const (
	// PageSize is the fixed size in bytes of an 8KB ZenithDB page.
	PageSize = 8192

	// MaxPayloadSize is the maximum payload space in an 8KB slotted page
	// (8192 - 24B Header - 4B Slot overhead).
	MaxPayloadSize = 8164

	// MaxRowSize is the hard maximum row boundary for a single record payload.
	MaxRowSize = 8100
)

var (
	// ErrInvalidPageSize indicates a buffer does not match PageSize (8192 bytes).
	ErrInvalidPageSize = errors.New("page buffer must be exactly 8192 bytes")

	// ErrRowTooLarge indicates a record exceeds the 8100-byte hard limit.
	ErrRowTooLarge = errors.New("record payload exceeds max 8100 bytes")

	// ErrShortRead indicates fewer than PageSize bytes were read.
	ErrShortRead = errors.New("short read on page boundary")

	// ErrShortWrite indicates fewer than PageSize bytes were written.
	ErrShortWrite = errors.New("short write on page boundary")

	// ErrFileClosed indicates an operation was attempted on a closed file manager.
	ErrFileClosed = errors.New("file manager is closed")

	// ErrFileTooLarge indicates the database file size exceeds uint32 page capacity.
	ErrFileTooLarge = errors.New("database file size exceeds max 32-bit page limit")
)

// ID represents a 32-bit unique page identifier.
type ID uint32

// Buffer is a fixed 8192-byte array representing an in-memory page.
type Buffer = [PageSize]byte

// bufferPool pools 8KB page byte arrays to achieve 0 allocations.
var bufferPool = sync.Pool{
	New: func() any {
		return new(Buffer)
	},
}

// GetBuffer retrieves an 8KB page buffer from the pool.
func GetBuffer() *Buffer {
	buf, ok := bufferPool.Get().(*Buffer)
	if !ok {
		return new(Buffer)
	}
	clear(buf[:])
	return buf
}

// PutBuffer returns an 8KB page buffer to the pool.
func PutBuffer(buf *Buffer) {
	if buf != nil {
		bufferPool.Put(buf)
	}
}

// SafePageCount converts a byte file size to a 32-bit page count safely without integer overflow.
func SafePageCount(size int64) (ID, error) {
	if size < 0 {
		return 0, nil
	}
	pages := size / PageSize
	if pages > math.MaxUint32 {
		return 0, ErrFileTooLarge
	}
	return ID(pages), nil
}
