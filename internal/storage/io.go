package storage

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"

	"github.com/dgathogo/zenithdb/internal/page"
)

// ID represents a 32-bit unique page identifier.
type ID = page.ID

const (
	// PageSize is the fixed size in bytes of an 8KB ZenithDB page.
	PageSize = page.PageSize
)

var (
	// ErrInvalidPageSize indicates a buffer does not match PageSize (8192 bytes).
	ErrInvalidPageSize = page.ErrInvalidPageSize

	// ErrShortRead indicates fewer than PageSize bytes were read.
	ErrShortRead = errors.New("short read on page boundary")

	// ErrShortWrite indicates fewer than PageSize bytes were written.
	ErrShortWrite = errors.New("short write on page boundary")

	// ErrFileClosed indicates an operation was attempted on a closed file manager.
	ErrFileClosed = errors.New("file manager is closed")

	// ErrFileTooLarge indicates the database file size exceeds uint32 page capacity.
	ErrFileTooLarge = errors.New("database file size exceeds max 32-bit page limit")
)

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

// IO defines the interface for low-level 8KB page read/write operations.
type IO interface {
	ReadPage(id ID, buf []byte) error
	WritePage(id ID, buf []byte) error
	PageCount() (ID, error)
	Truncate(pageCount ID) error
	Sync() error
	Close() error
}

// FileManager manages low-level file I/O operations strictly aligned on 8KB page boundaries.
type FileManager struct {
	mu     sync.RWMutex
	file   *os.File
	closed bool
}

// OpenFileManager opens or creates a database file with standard file permissions (0600).
func OpenFileManager(path string, flag int) (*FileManager, error) {
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open file manager: %w", err)
	}
	return &FileManager{
		file: f,
	}, nil
}

// NewFileManager creates a FileManager from an existing open file handle.
func NewFileManager(f *os.File) *FileManager {
	return &FileManager{
		file: f,
	}
}

// ReadPage reads exactly 8192 bytes for the specified Page ID into buf.
// The caller must provide a slice of at least 8192 bytes.
func (fm *FileManager) ReadPage(id ID, buf []byte) error {
	if len(buf) < PageSize {
		return page.ErrInvalidPageSize
	}

	fm.mu.RLock()
	defer fm.mu.RUnlock()

	if fm.closed {
		return ErrFileClosed
	}

	offset := int64(id) * PageSize
	n, err := fm.file.ReadAt(buf[:PageSize], offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read page %d at offset %d: %w", id, offset, err)
	}
	if n < PageSize {
		return ErrShortRead
	}

	return nil
}

// WritePage writes exactly 8192 bytes for the specified Page ID from buf.
// The caller must provide a slice of at least 8192 bytes.
func (fm *FileManager) WritePage(id ID, buf []byte) error {
	if len(buf) < PageSize {
		return page.ErrInvalidPageSize
	}

	fm.mu.Lock()
	defer fm.mu.Unlock()

	if fm.closed {
		return ErrFileClosed
	}

	offset := int64(id) * PageSize
	n, err := fm.file.WriteAt(buf[:PageSize], offset)
	if err != nil {
		return fmt.Errorf("write page %d at offset %d: %w", id, offset, err)
	}
	if n < PageSize {
		return ErrShortWrite
	}

	return nil
}

// PageCount returns the total number of 8KB pages currently in the file.
func (fm *FileManager) PageCount() (ID, error) {
	fm.mu.RLock()
	defer fm.mu.RUnlock()

	if fm.closed {
		return 0, ErrFileClosed
	}

	fi, err := fm.file.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat file: %w", err)
	}

	return SafePageCount(fi.Size())
}

// Truncate resizes the file to the given number of pages.
func (fm *FileManager) Truncate(pageCount ID) error {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	if fm.closed {
		return ErrFileClosed
	}

	newSize := int64(pageCount) * PageSize
	if err := fm.file.Truncate(newSize); err != nil {
		return fmt.Errorf("truncate file to %d pages (%d bytes): %w", pageCount, newSize, err)
	}
	return nil
}

// Sync flushes all buffered file writes to durable storage.
func (fm *FileManager) Sync() error {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	if fm.closed {
		return ErrFileClosed
	}

	if err := fm.file.Sync(); err != nil {
		return fmt.Errorf("sync file: %w", err)
	}
	return nil
}

// Close closes the underlying file handle.
func (fm *FileManager) Close() error {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	if fm.closed {
		return nil
	}

	fm.closed = true
	if err := fm.file.Close(); err != nil {
		return fmt.Errorf("close file: %w", err)
	}
	return nil
}
