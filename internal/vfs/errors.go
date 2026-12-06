package vfs

import "errors"

var (
	// ErrNotExist indicates the target file or directory does not exist.
	ErrNotExist = errors.New("vfs: file does not exist")

	// ErrExist indicates a file already exists when exclusive creation was requested.
	ErrExist = errors.New("vfs: file already exists")

	// ErrClosed indicates an operation was attempted on a closed file handle.
	ErrClosed = errors.New("vfs: file is closed")

	// ErrReadOnly indicates a mutating operation was attempted on a read-only handle or filesystem.
	ErrReadOnly = errors.New("vfs: read-only")

	// ErrLocked indicates an advisory lock could not be acquired without blocking.
	ErrLocked = errors.New("vfs: file is locked")

	// ErrInvalidOptions indicates invalid open, path, lock, or sync arguments.
	ErrInvalidOptions = errors.New("vfs: invalid options")

	// ErrInvalidOffset indicates a negative file offset was passed to ReadAt or WriteAt.
	ErrInvalidOffset = errors.New("vfs: negative offset")

	// ErrInvalidSize indicates a negative size was passed to Truncate or NewReaderAtFile.
	ErrInvalidSize = errors.New("vfs: negative size")

	// ErrShortRead indicates an unexpected short read before reaching EOF.
	ErrShortRead = errors.New("vfs: short read")

	// ErrShortWrite indicates fewer bytes than requested were written.
	ErrShortWrite = errors.New("vfs: short write")

	// ErrNoSpace indicates the filesystem or simulated storage limit is full.
	ErrNoSpace = errors.New("vfs: no space left")

	// ErrIsDir indicates a regular-file operation targeted a directory.
	ErrIsDir = errors.New("vfs: is a directory")

	// ErrNotDir indicates a directory operation or ancestor traversal encountered a regular file.
	ErrNotDir = errors.New("vfs: not a directory")

	// ErrNotSupported indicates an unsupported operation such as in-place lock mode changes.
	ErrNotSupported = errors.New("vfs: operation not supported")
)
