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

// ResolveVirtualPath normalizes a virtual slash-separated path while checking
// intermediate ancestors via lookup before collapsing ".." segments. It also
// reports mustBeDir when p ends with "/" or "/." (or equals ".").
func ResolveVirtualPath(
	p string,
	lookup func(path string) (exists, isDir bool),
) (clean string, mustBeDir bool, err error) {
	if p == "" {
		return "", false, fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	trimmed := strings.TrimLeft(p, "/")
	if trimmed == "" {
		return ".", true, nil
	}
	mustBeDir = strings.HasSuffix(trimmed, "/") || trimmed == "." || strings.HasSuffix(trimmed, "/.")
	var parts []string
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(parts) == 0 {
				return "", false, fmt.Errorf("%w: path escapes root: %q", ErrInvalidOptions, p)
			}
			if lookup != nil {
				cur := strings.Join(parts, "/")
				exists, isDir := lookup(cur)
				if !exists {
					return "", false, ErrNotExist
				}
				if !isDir {
					return "", false, ErrNotDir
				}
			}
			parts = parts[:len(parts)-1]
			continue
		}
		if len(parts) > 0 && lookup != nil {
			cur := strings.Join(parts, "/")
			if exists, isDir := lookup(cur); exists && !isDir {
				return "", false, ErrNotDir
			}
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return ".", mustBeDir, nil
	}
	return strings.Join(parts, "/"), mustBeDir, nil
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

// AdvisoryLock tracks shared/exclusive advisory locks on a backing inode.
// Its zero value represents an unlocked state.
type AdvisoryLock struct {
	sharedCount int
	exclusive   bool
}

// TryLock attempts to acquire mode on l.
func (l *AdvisoryLock) TryLock(mode LockMode) error {
	switch mode {
	case LockShared:
		if l.exclusive {
			return ErrLocked
		}
		l.sharedCount++
		return nil
	case LockExclusive:
		if l.exclusive || l.sharedCount > 0 {
			return ErrLocked
		}
		l.exclusive = true
		return nil
	default:
		return fmt.Errorf("%w: unknown lock mode %d", ErrInvalidOptions, mode)
	}
}

// Unlock releases mode on l.
func (l *AdvisoryLock) Unlock(mode LockMode) {
	switch mode {
	case LockShared:
		if l.sharedCount > 0 {
			l.sharedCount--
		}
	case LockExclusive:
		l.exclusive = false
	}
}

// Transition updates a file handle's held lock mode to target.
func (l *AdvisoryLock) Transition(readOnly bool, held *LockMode, target LockMode) error {
	if !target.Valid() {
		return fmt.Errorf("%w: unknown lock mode %d", ErrInvalidOptions, target)
	}
	if readOnly && target == LockExclusive {
		return ErrReadOnly
	}
	if target == LockNone {
		l.Unlock(*held)
		*held = LockNone
		return nil
	}
	if *held == target {
		return nil
	}
	if *held != LockNone {
		return ErrNotSupported
	}
	if err := l.TryLock(target); err != nil {
		return err
	}
	*held = target
	return nil
}
