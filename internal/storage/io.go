package storage

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"

	"ghala.dev/internal/page"
)

var (
	// ErrShortRead indicates fewer than page.PageSize bytes were read.
	ErrShortRead = errors.New("short read on page boundary")

	// ErrShortWrite indicates fewer than page.PageSize bytes were written.
	ErrShortWrite = errors.New("short write on page boundary")

	// ErrFileClosed indicates an operation was attempted on a closed file manager.
	ErrFileClosed = errors.New("file manager is closed")

	// ErrFileTooLarge indicates the database file size exceeds uint32 page capacity.
	ErrFileTooLarge = errors.New("database file size exceeds max 32-bit page limit")

	// ErrDatabaseLocked indicates the database file is already locked by another
	// process. Concurrent multi-process access is not supported.
	ErrDatabaseLocked = errors.New("database is locked by another process")

	// ErrReadOnly indicates a write, truncate, or sync was attempted on a
	// read-only FileManager.
	ErrReadOnly = errors.New("storage: file is read-only")
)

// SyncFile flushes a file handle to physical media. It is a package-level
// variable so tests that do not exercise durability (e.g. recovery fuzzing) can
// substitute a no-op and avoid fsync cost. Production always uses the real
// os.File.Sync, which on macOS is the F_FULLFSYNC barrier.
var SyncFile = func(f *os.File) error { return f.Sync() }

// SyncFileData flushes a file handle to the operating system's write cache
// without the physical-media barrier SyncFile applies on macOS. It is the
// barrier a commit uses when it must survive an OS crash but not power loss.
// Like SyncFile it is a package-level variable so tests can substitute a no-op.
// On platforms where fsync already reaches media it is equivalent to SyncFile.
var SyncFileData = func(f *os.File) error { return fsyncData(f) }

// SafePageCount converts a byte file size to a 32-bit page count safely without integer overflow.
func SafePageCount(size int64) (page.ID, error) {
	if size < 0 {
		return 0, nil
	}
	pages := size / page.PageSize
	if pages > math.MaxUint32 {
		return 0, ErrFileTooLarge
	}
	return page.ID(pages), nil
}

// IO defines the interface for low-level page read/write operations.
type IO interface {
	ReadPage(id page.ID, buf []byte) error
	WritePage(id page.ID, buf []byte) error
	PageCount() (page.ID, error)
	Truncate(pageCount page.ID) error
	Sync() error
	Close() error
}

// BatchReader is an optional IO extension that reads a contiguous run of pages
// starting at start into dst in a single underlying storage call, returning the
// number of complete pages read.
type BatchReader interface {
	ReadPages(start page.ID, dst []byte) (int, error)
}

// FileManager manages low-level file I/O operations strictly aligned on page.PageSize boundaries.
type FileManager struct {
	mu       sync.RWMutex
	file     *os.File
	closed   bool
	readOnly bool
}

// OpenFileManager opens or creates a database file with standard file permissions (0600)
// and acquires an exclusive advisory lock on it. It returns ErrDatabaseLocked if
// another process already holds the lock.
func OpenFileManager(path string, flag int) (*FileManager, error) {
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open file manager: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock file manager: %w", err)
	}
	return &FileManager{
		file: f,
	}, nil
}

// OpenFileManagerReadOnly opens an existing database file in read-only mode
// (os.O_RDONLY, never creating a missing file) and acquires a shared advisory
// lock on it. Multiple read-only openers may run concurrently; an active
// exclusive writer lock causes ErrDatabaseLocked.
func OpenFileManagerReadOnly(path string) (*FileManager, error) {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("open file manager read-only: %w", err)
	}
	if err := lockFileShared(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock file manager: %w", err)
	}
	return &FileManager{
		file:     f,
		readOnly: true,
	}, nil
}

// NewFileManager creates a FileManager from an existing open file handle.
func NewFileManager(f *os.File) *FileManager {
	return &FileManager{
		file: f,
	}
}

// ReadPage reads exactly page.PageSize bytes for the specified Page ID into buf.
// The caller must provide a slice of at least page.PageSize bytes.
func (fm *FileManager) ReadPage(id page.ID, buf []byte) error {
	if len(buf) < page.PageSize {
		return page.ErrInvalidPageSize
	}

	fm.mu.RLock()
	defer fm.mu.RUnlock()

	if fm.closed {
		return ErrFileClosed
	}

	offset := int64(id) * page.PageSize
	n, err := fm.file.ReadAt(buf[:page.PageSize], offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read page %d at offset %d: %w", id, offset, err)
	}
	if n < page.PageSize {
		return ErrShortRead
	}

	return nil
}

// ReadPages reads up to len(dst)/page.PageSize contiguous pages starting at start
// in one ReadAt call, returning the number of complete pages loaded.
func (fm *FileManager) ReadPages(start page.ID, dst []byte) (int, error) {
	if len(dst) < page.PageSize || len(dst)%page.PageSize != 0 {
		return 0, page.ErrInvalidPageSize
	}

	fm.mu.RLock()
	defer fm.mu.RUnlock()

	if fm.closed {
		return 0, ErrFileClosed
	}

	offset := int64(start) * page.PageSize
	n, err := fm.file.ReadAt(dst, offset)
	pagesRead := n / page.PageSize
	if pagesRead == 0 {
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("read pages starting %d at offset %d: %w", start, offset, err)
		}
		return 0, ErrShortRead
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return pagesRead, fmt.Errorf("read pages starting %d at offset %d: %w", start, offset, err)
	}
	return pagesRead, nil
}

// WritePage writes exactly page.PageSize bytes for the specified Page ID from buf.
// The caller must provide a slice of at least page.PageSize bytes.
func (fm *FileManager) WritePage(id page.ID, buf []byte) error {
	if len(buf) < page.PageSize {
		return page.ErrInvalidPageSize
	}

	fm.mu.Lock()
	defer fm.mu.Unlock()

	if fm.closed {
		return ErrFileClosed
	}
	if fm.readOnly {
		return ErrReadOnly
	}

	offset := int64(id) * page.PageSize
	n, err := fm.file.WriteAt(buf[:page.PageSize], offset)
	if err != nil {
		return fmt.Errorf("write page %d at offset %d: %w", id, offset, err)
	}
	if n < page.PageSize {
		return ErrShortWrite
	}

	return nil
}

// PageCount returns the total number of pages currently in the file.
func (fm *FileManager) PageCount() (page.ID, error) {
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
func (fm *FileManager) Truncate(pageCount page.ID) error {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	if fm.closed {
		return ErrFileClosed
	}
	if fm.readOnly {
		return ErrReadOnly
	}

	newSize := int64(pageCount) * page.PageSize
	if err := fm.file.Truncate(newSize); err != nil {
		return fmt.Errorf("truncate file to %d pages (%d bytes): %w", pageCount, newSize, err)
	}
	return nil
}

// Sync flushes all buffered file writes to durable storage. Holds RLock so
// concurrent ReadPage calls are not blocked by fsync while Close still waits.
func (fm *FileManager) Sync() error {
	fm.mu.RLock()
	defer fm.mu.RUnlock()

	if fm.closed {
		return ErrFileClosed
	}
	if fm.readOnly {
		return ErrReadOnly
	}

	if err := SyncFile(fm.file); err != nil {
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
	// Release the advisory lock explicitly before closing. Closing the handle
	// would also release it, but being explicit keeps the intent clear.
	_ = unlockFile(fm.file)
	if err := fm.file.Close(); err != nil {
		return fmt.Errorf("close file: %w", err)
	}
	return nil
}
