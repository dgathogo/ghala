package vfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

const (
	osFileMode = 0o600
	osDirMode  = 0o700
)

// OSFS implements FS backed by the host operating system filesystem.
type OSFS struct{}

var _ FS = (*OSFS)(nil)

// NewOSFS returns a VFS backed by the host operating system filesystem.
func NewOSFS() *OSFS {
	return &OSFS{}
}

type osFileInfo struct {
	size     int64
	readOnly bool
}

func (i osFileInfo) Size() int64    { return i.size }
func (i osFileInfo) ReadOnly() bool { return i.readOnly }

// Open opens or creates a file on the OS filesystem according to opts.
// When both Truncate and Lock are specified, the advisory lock is acquired
// before truncating so contended opens never wipe another holder's file.
func (fs *OSFS) Open(name string, opts OpenOptions) (File, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	if err := ValidateOpenOptions(opts); err != nil {
		return nil, err
	}
	if err := checkOSNonDirPath(name); err != nil {
		return nil, err
	}

	flags := os.O_RDWR
	if opts.ReadOnly {
		flags = os.O_RDONLY
	}
	if opts.Create {
		flags |= os.O_CREATE
		if opts.Exclusive {
			flags |= os.O_EXCL
		}
	}

	f, err := os.OpenFile(name, flags, osFileMode)
	if err != nil {
		return nil, mapOSOpenError(name, err)
	}

	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, mapOSError(err)
	}
	if fi.IsDir() {
		_ = f.Close()
		return nil, ErrIsDir
	}

	if opts.Lock != LockNone {
		if err := lockFileOS(f, opts.Lock); err != nil {
			_ = f.Close()
			return nil, mapOSError(err)
		}
	}

	if opts.Truncate {
		if err := f.Truncate(0); err != nil {
			if opts.Lock != LockNone {
				_ = unlockFileOS(f)
			}
			_ = f.Close()
			return nil, mapOSError(err)
		}
	}

	return &OSFile{
		file:     f,
		readOnly: opts.ReadOnly,
		held:     opts.Lock,
	}, nil
}

// Stat returns size and read-only metadata for the named regular file.
func (fs *OSFS) Stat(name string) (FileInfo, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	if err := checkOSNonDirPath(name); err != nil {
		return nil, err
	}
	fi, err := os.Stat(name)
	if err != nil {
		return nil, mapOSPathError(name, err)
	}
	if fi.IsDir() {
		return nil, ErrIsDir
	}
	return osFileInfo{
		size:     fi.Size(),
		readOnly: fi.Mode().Perm()&0o200 == 0,
	}, nil
}

// Remove deletes the named regular file.
func (fs *OSFS) Remove(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	if err := checkOSNonDirPath(name); err != nil {
		return err
	}
	fi, err := os.Stat(name)
	if err != nil {
		return mapOSPathError(name, err)
	}
	if fi.IsDir() {
		return ErrIsDir
	}
	return mapOSPathError(name, os.Remove(name))
}

// Rename atomically renames oldPath to newPath, replacing an existing regular file.
func (fs *OSFS) Rename(oldPath, newPath string) error {
	if oldPath == "" || newPath == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	if err := checkOSNonDirPath(oldPath); err != nil {
		return err
	}
	if err := checkOSNonDirPath(newPath); err != nil {
		return err
	}

	oldFi, err := os.Stat(oldPath)
	if err != nil {
		return mapOSPathError(oldPath, err)
	}
	if oldFi.IsDir() {
		return ErrIsDir
	}

	newFi, err := os.Stat(newPath)
	if err == nil {
		if newFi.IsDir() {
			return ErrIsDir
		}
		if filepath.Clean(oldPath) == filepath.Clean(newPath) {
			return nil
		}
	} else {
		mapped := mapOSPathError(newPath, err)
		if !errors.Is(mapped, ErrNotExist) {
			return mapped
		}
		if strings.HasSuffix(newPath, "/") || strings.HasSuffix(newPath, string(filepath.Separator)) {
			// Return ErrNotExist directly on non-existent trailing-slash targets: Linux renameat2 returns ENOTDIR.
			return mapped
		}
	}

	return mapOSPathError(newPath, os.Rename(oldPath, newPath))
}

// SyncDir flushes directory metadata for dir to disk.
func (fs *OSFS) SyncDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	if err := checkOSNonDirPath(dir); err != nil {
		return err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return mapOSPathError(dir, err)
	}
	if !fi.IsDir() {
		return ErrNotDir
	}
	return syncDirOS(dir)
}

// MkdirAll creates dir and any missing parent directories.
func (fs *OSFS) MkdirAll(dir string) error {
	if dir == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	if needsNonDirAncestorCheck(dir) {
		if err := inspectOSPathAncestors(dir, false); err != nil {
			return err
		}
	}
	return mapOSPathError(dir, os.MkdirAll(dir, osDirMode))
}

// OSFile is an open File backed by *os.File.
type OSFile struct {
	mu       sync.RWMutex
	file     *os.File
	readOnly bool
	held     LockMode
	closed   bool
}

var _ File = (*OSFile)(nil)

// ReadAt reads up to len(p) bytes starting at byte offset off.
func (f *OSFile) ReadAt(p []byte, off int64) (int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return 0, ErrClosed
	}
	if off < 0 {
		return 0, ErrInvalidOffset
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := f.file.ReadAt(p, off)
	if err != nil {
		return n, mapOSError(err)
	}
	return n, nil
}

// WriteAt writes len(p) bytes starting at byte offset off.
func (f *OSFile) WriteAt(p []byte, off int64) (int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return 0, ErrClosed
	}
	if f.readOnly {
		return 0, ErrReadOnly
	}
	if off < 0 {
		return 0, ErrInvalidOffset
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := f.file.WriteAt(p, off)
	if err != nil {
		return n, mapOSError(err)
	}
	return n, nil
}

// Size returns the current file size in bytes.
func (f *OSFile) Size() (int64, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return 0, ErrClosed
	}
	fi, err := f.file.Stat()
	if err != nil {
		return 0, mapOSError(err)
	}
	return fi.Size(), nil
}

// Truncate resizes the file to size bytes.
func (f *OSFile) Truncate(size int64) error {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return ErrClosed
	}
	if f.readOnly {
		return ErrReadOnly
	}
	if size < 0 {
		return ErrInvalidSize
	}
	return mapOSError(f.file.Truncate(size))
}

// Sync flushes file data according to mode.
func (f *OSFile) Sync(mode SyncMode) error {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return ErrClosed
	}
	if f.readOnly {
		return ErrReadOnly
	}
	if !mode.Valid() {
		return fmt.Errorf("%w: unknown sync mode %d", ErrInvalidOptions, mode)
	}
	if mode == SyncOS {
		return mapOSError(syncOSCache(f.file))
	}
	return mapOSError(syncFullMedia(f.file))
}

// Lock acquires a non-blocking advisory lock on the file.
func (f *OSFile) Lock(mode LockMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	if !mode.Valid() {
		return fmt.Errorf("%w: unknown lock mode %d", ErrInvalidOptions, mode)
	}
	if f.readOnly && mode == LockExclusive {
		return ErrReadOnly
	}
	if mode == LockNone {
		return f.unlockLocked()
	}
	if f.held == mode {
		return nil
	}
	if f.held != LockNone {
		return ErrNotSupported
	}
	if err := lockFileOS(f.file, mode); err != nil {
		return mapOSError(err)
	}
	f.held = mode
	return nil
}

// Unlock releases any advisory lock held by this handle.
func (f *OSFile) Unlock() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	return f.unlockLocked()
}

func (f *OSFile) unlockLocked() error {
	if f.held == LockNone {
		return nil
	}
	err := unlockFileOS(f.file)
	if err != nil {
		return mapOSError(err)
	}
	f.held = LockNone
	return nil
}

// ReadOnly reports whether this handle was opened read-only.
func (f *OSFile) ReadOnly() bool {
	return f.readOnly
}

// Close releases any held advisory lock and closes the underlying file handle.
func (f *OSFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return nil
	}
	f.closed = true
	if f.held != LockNone {
		_ = unlockFileOS(f.file)
		f.held = LockNone
	}
	return mapOSError(f.file.Close())
}

func mapOSOpenError(path string, err error) error {
	if err == nil {
		return nil
	}
	// On Windows, opening a directory read-write fails with ERROR_ACCESS_DENIED
	// (os.ErrPermission) rather than EISDIR, so check whether path itself is a directory.
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrExist) && !errors.Is(err, syscall.EISDIR) {
		if fi, serr := os.Stat(path); serr == nil && fi.IsDir() {
			return fmt.Errorf("%w: %w", ErrIsDir, err)
		}
	}
	return mapOSPathError(path, err)
}

func mapOSPathError(path string, err error) error {
	if err == nil {
		return nil
	}
	// On Windows, syscall.ENOTDIR == ERROR_PATH_NOT_FOUND, which also matches os.ErrNotExist.
	// Inspect existing ancestors before mapping ENOTDIR so missing directories stay ErrNotExist.
	if errors.Is(err, os.ErrNotExist) {
		if hasNonDirAncestor(path) || (errors.Is(err, syscall.ENOTDIR) && isExistingNonDir(path)) {
			return fmt.Errorf("%w: %w", ErrNotDir, err)
		}
		return fmt.Errorf("%w: %w", ErrNotExist, err)
	}
	if errors.Is(err, syscall.EISDIR) && hasNonDirAncestor(path) {
		return fmt.Errorf("%w: %w", ErrNotDir, err)
	}
	return mapOSError(err)
}

func checkOSNonDirPath(path string) error {
	if needsNonDirAncestorCheck(path) {
		return inspectOSPathAncestors(path, true)
	}
	return nil
}

func needsNonDirAncestorCheck(p string) bool {
	if strings.HasSuffix(p, "/") || strings.HasSuffix(p, "/.") {
		return true
	}
	if filepath.Separator != '/' {
		sep := string(filepath.Separator)
		if strings.HasSuffix(p, sep) || strings.HasSuffix(p, sep+".") {
			return true
		}
	}
	if !strings.Contains(p, "..") {
		return false
	}
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	if filepath.Separator != '/' {
		rest = strings.ReplaceAll(rest, string(filepath.Separator), "/")
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isExistingNonDir(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(filepath.Clean(path))
	return err == nil && !fi.IsDir()
}

func hasNonDirAncestor(p string) bool {
	return errors.Is(inspectOSPathAncestors(p, false), ErrNotDir)
}

func inspectOSPathAncestors(p string, rejectMissingDotDot bool) error {
	if p == "" {
		return nil
	}
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	if filepath.Separator != '/' {
		rest = strings.ReplaceAll(rest, string(filepath.Separator), "/")
	}
	isAbs := strings.HasPrefix(rest, "/")
	mustBeDir := strings.HasSuffix(rest, "/") || rest == "." || strings.HasSuffix(rest, "/.")
	var parts []string
	buildPath := func() string {
		joined := strings.Join(parts, string(filepath.Separator))
		if isAbs {
			return vol + string(filepath.Separator) + joined
		}
		if joined == "" {
			if vol != "" {
				return vol + "."
			}
			return "."
		}
		return vol + joined
	}
	var missingErr error
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if missingErr != nil {
			if seg == ".." {
				return fmt.Errorf("%w: %w", ErrNotExist, missingErr)
			}
			continue
		}
		if len(parts) > 0 {
			fi, err := os.Stat(buildPath())
			if err != nil {
				if rejectMissingDotDot && errors.Is(err, os.ErrNotExist) {
					if seg == ".." {
						return fmt.Errorf("%w: %w", ErrNotExist, err)
					}
					missingErr = err
					continue
				}
				return nil
			}
			if !fi.IsDir() {
				return ErrNotDir
			}
		}
		if seg == ".." && isAbs && len(parts) == 0 {
			continue
		}
		parts = append(parts, seg)
	}
	if missingErr != nil {
		return nil
	}
	if mustBeDir && len(parts) > 0 {
		if fi, err := os.Stat(buildPath()); err == nil && !fi.IsDir() {
			return ErrNotDir
		}
	}
	return nil
}

func mapOSError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%w: %w", ErrNotExist, err)
	case errors.Is(err, os.ErrExist):
		return fmt.Errorf("%w: %w", ErrExist, err)
	case errors.Is(err, os.ErrClosed):
		return fmt.Errorf("%w: %w", ErrClosed, err)
	case errors.Is(err, syscall.EISDIR):
		return fmt.Errorf("%w: %w", ErrIsDir, err)
	case errors.Is(err, syscall.ENOTDIR), isOSNotDirError(err):
		return fmt.Errorf("%w: %w", ErrNotDir, err)
	case errors.Is(err, syscall.ENOSPC):
		return fmt.Errorf("%w: %w", ErrNoSpace, err)
	case errors.Is(err, syscall.EROFS):
		return fmt.Errorf("%w: %w", ErrReadOnly, err)
	default:
		return err
	}
}
