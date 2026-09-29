package page

import (
	"errors"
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
