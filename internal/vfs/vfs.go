// Package vfs defines Ghala's composable filesystem, file locking, and durability abstractions.
package vfs

import (
	"fmt"
	"path"
	"strings"
)

// LockMode specifies the advisory lock mode held or requested on a File.
type LockMode uint8

const (
	// LockNone acquires or holds no advisory lock.
	LockNone LockMode = iota
	// LockShared acquires or holds a shared read lock.
	LockShared
	// LockExclusive acquires or holds an exclusive write lock.
	LockExclusive
)

// Valid reports whether m is a defined LockMode.
func (m LockMode) Valid() bool {
	return m <= LockExclusive
}

// SyncMode specifies the durability barrier applied by File.Sync.
type SyncMode uint8

const (
	// SyncOS flushes file writes to the operating system cache (fsync).
	SyncOS SyncMode = iota
	// SyncFull flushes file writes to physical media (F_FULLFSYNC on macOS; fsync elsewhere).
	SyncFull
)

// Valid reports whether m is a defined SyncMode.
func (m SyncMode) Valid() bool {
	return m <= SyncFull
}

// OpenOptions configures FS.Open behavior.
type OpenOptions struct {
	ReadOnly  bool
	Create    bool
	Exclusive bool // requires Create: true; fails with ErrExist if the file already exists
	Truncate  bool // invalid with ReadOnly
	Lock      LockMode
}

// ValidateOpenOptions checks that opts obeys the normative VFS open rules.
func ValidateOpenOptions(opts OpenOptions) error {
	if !opts.Lock.Valid() {
		return fmt.Errorf("%w: unknown lock mode %d", ErrInvalidOptions, opts.Lock)
	}
	if opts.ReadOnly {
		if opts.Create || opts.Exclusive || opts.Truncate {
			return fmt.Errorf("%w: cannot create or truncate in read-only mode", ErrReadOnly)
		}
		if opts.Lock == LockExclusive {
			return fmt.Errorf("%w: cannot take exclusive lock on read-only handle", ErrReadOnly)
		}
	}
	if opts.Exclusive && !opts.Create {
		return fmt.Errorf("%w: Exclusive requires Create", ErrInvalidOptions)
	}
	return nil
}

// CleanVirtualPath normalizes a virtual slash-separated path for MemFS,
// FSAdapter, and SimFS, rejecting empty paths and parent escapes.
func CleanVirtualPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	trimmed := strings.TrimLeft(p, "/")
	if trimmed == "" {
		return ".", nil
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: path escapes root: %q", ErrInvalidOptions, p)
	}
	return cleaned, nil
}

// FileInfo describes metadata returned by FS.Stat.
type FileInfo interface {
	Size() int64
	ReadOnly() bool
}

// ReadOnlyFile provides random-access read operations on an open file.
type ReadOnlyFile interface {
	ReadAt(p []byte, off int64) (int, error)
	Size() (int64, error)
	Close() error
}

// File provides random-access read/write, sync, and advisory lock operations.
type File interface {
	ReadOnlyFile
	WriteAt(p []byte, off int64) (int, error)
	Truncate(size int64) error
	Sync(mode SyncMode) error
	Lock(mode LockMode) error
	Unlock() error
	ReadOnly() bool
}

// FS provides file, directory, rename, and directory-sync operations.
type FS interface {
	Open(name string, opts OpenOptions) (File, error)
	Stat(name string) (FileInfo, error)
	Remove(name string) error
	Rename(oldPath, newPath string) error
	SyncDir(dir string) error
	MkdirAll(dir string) error
}
