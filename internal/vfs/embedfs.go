package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
)

type roFileInfo struct {
	size int64
}

func (i roFileInfo) Size() int64    { return i.size }
func (i roFileInfo) ReadOnly() bool { return true }

// FSAdapter exposes a read-only io/fs.FS (such as embed.FS) as a VFS.
type FSAdapter struct {
	fsys fs.FS
}

var _ FS = (*FSAdapter)(nil)

// FromFS wraps fsys as a strictly read-only VFS.
func FromFS(fsys fs.FS) *FSAdapter {
	return &FSAdapter{fsys: fsys}
}

func (a *FSAdapter) resolvePath(name string) (clean string, mustBeDir bool, err error) {
	var statErr error
	lookup := func(p string) (exists, isDir bool) {
		fi, serr := fs.Stat(a.fsys, p)
		if serr != nil {
			if !errors.Is(serr, fs.ErrNotExist) && statErr == nil {
				statErr = serr
			}
			return false, false
		}
		return true, fi.IsDir()
	}
	clean, mustBeDir, err = ResolveVirtualPath(name, lookup)
	if err != nil {
		if statErr != nil && errors.Is(err, ErrNotExist) {
			return "", false, mapFSError(statErr)
		}
		return "", false, err
	}
	return clean, mustBeDir, nil
}

// Open opens a read-only file from the underlying fs.FS.
func (a *FSAdapter) Open(name string, opts OpenOptions) (File, error) {
	if a == nil || a.fsys == nil {
		return nil, fmt.Errorf("%w: nil fs.FS", ErrInvalidOptions)
	}
	if _, err := CleanVirtualPath(name); err != nil {
		return nil, err
	}
	if !opts.ReadOnly {
		return nil, fmt.Errorf("%w: fs.FS adapter requires ReadOnly open", ErrReadOnly)
	}
	if err := ValidateOpenOptions(opts); err != nil {
		return nil, err
	}
	clean, mustBeDir, err := a.resolvePath(name)
	if err != nil {
		return nil, err
	}
	if clean == "." {
		return nil, ErrIsDir
	}
	if mustBeDir {
		fi, serr := fs.Stat(a.fsys, clean)
		if serr != nil {
			return nil, mapFSError(serr)
		}
		if !fi.IsDir() {
			return nil, ErrNotDir
		}
		return nil, ErrIsDir
	}

	f, err := a.fsys.Open(clean)
	if err != nil {
		return nil, mapFSError(err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, mapFSError(err)
	}
	if fi.IsDir() {
		_ = f.Close()
		return nil, ErrIsDir
	}

	if ra, ok := f.(io.ReaderAt); ok {
		return &ReaderAtFile{
			r:      ra,
			size:   fi.Size(),
			closer: f,
			held:   opts.Lock,
		}, nil
	}

	data, rerr := io.ReadAll(f)
	cerr := f.Close()
	if rerr != nil {
		return nil, mapFSError(rerr)
	}
	if cerr != nil {
		return nil, mapFSError(cerr)
	}
	return &ReaderAtFile{
		r:    bytes.NewReader(data),
		size: int64(len(data)),
		held: opts.Lock,
	}, nil
}

// Stat returns size and read-only metadata for the named regular file.
func (a *FSAdapter) Stat(name string) (FileInfo, error) {
	if a == nil || a.fsys == nil {
		return nil, fmt.Errorf("%w: nil fs.FS", ErrInvalidOptions)
	}
	clean, mustBeDir, err := a.resolvePath(name)
	if err != nil {
		return nil, err
	}
	if clean == "." {
		return nil, ErrIsDir
	}
	fi, err := fs.Stat(a.fsys, clean)
	if err != nil {
		return nil, mapFSError(err)
	}
	if fi.IsDir() {
		return nil, ErrIsDir
	}
	if mustBeDir {
		return nil, ErrNotDir
	}
	return roFileInfo{size: fi.Size()}, nil
}

// Remove is unsupported on a read-only FSAdapter and returns ErrReadOnly.
func (a *FSAdapter) Remove(string) error { return ErrReadOnly }

// Rename is unsupported on a read-only FSAdapter and returns ErrReadOnly.
func (a *FSAdapter) Rename(string, string) error { return ErrReadOnly }

// SyncDir is unsupported on a read-only FSAdapter and returns ErrReadOnly.
func (a *FSAdapter) SyncDir(string) error { return ErrReadOnly }

// MkdirAll is unsupported on a read-only FSAdapter and returns ErrReadOnly.
func (a *FSAdapter) MkdirAll(string) error { return ErrReadOnly }

// ReaderAtFile adapts an io.ReaderAt with a known size to the read-only subset of File.
type ReaderAtFile struct {
	mu     sync.RWMutex
	r      io.ReaderAt
	size   int64
	closer io.Closer // set only when owned by FSAdapter
	held   LockMode
	closed bool
}

var _ File = (*ReaderAtFile)(nil)

// NewReaderAtFile wraps r with fixed size as a read-only File without taking ownership of r.
func NewReaderAtFile(r io.ReaderAt, size int64) (*ReaderAtFile, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil io.ReaderAt", ErrInvalidOptions)
	}
	if size < 0 {
		return nil, ErrInvalidSize
	}
	return &ReaderAtFile{
		r:    r,
		size: size,
	}, nil
}

// ReadAt reads up to len(p) bytes starting at off.
func (f *ReaderAtFile) ReadAt(p []byte, off int64) (int, error) {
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
	if off >= f.size {
		return 0, io.EOF
	}
	maxRead := f.size - off
	if int64(len(p)) > maxRead {
		p = p[:maxRead]
		n, err := f.r.ReadAt(p, off)
		if err == nil {
			return n, io.EOF
		}
		return n, mapFSError(err)
	}
	n, err := f.r.ReadAt(p, off)
	if err != nil {
		return n, mapFSError(err)
	}
	return n, nil
}

// WriteAt returns ErrReadOnly (or ErrClosed if closed).
func (f *ReaderAtFile) WriteAt(_ []byte, _ int64) (int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return 0, ErrClosed
	}
	return 0, ErrReadOnly
}

// Size returns the file size in bytes.
func (f *ReaderAtFile) Size() (int64, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return 0, ErrClosed
	}
	return f.size, nil
}

// Truncate returns ErrReadOnly (or ErrClosed if closed).
func (f *ReaderAtFile) Truncate(int64) error {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return ErrClosed
	}
	return ErrReadOnly
}

// Sync returns ErrReadOnly (or ErrClosed if closed).
func (f *ReaderAtFile) Sync(SyncMode) error {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if f.closed {
		return ErrClosed
	}
	return ErrReadOnly
}

// Lock allows LockShared/LockNone as no-ops and rejects LockExclusive with ErrReadOnly.
func (f *ReaderAtFile) Lock(mode LockMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	if !mode.Valid() {
		return fmt.Errorf("%w: unknown lock mode %d", ErrInvalidOptions, mode)
	}
	if mode == LockExclusive {
		return ErrReadOnly
	}
	if mode == LockNone {
		f.held = LockNone
		return nil
	}
	if f.held == mode {
		return nil
	}
	f.held = mode
	return nil
}

// Unlock releases the handle's shared lock state.
func (f *ReaderAtFile) Unlock() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	f.held = LockNone
	return nil
}

// ReadOnly always returns true.
func (f *ReaderAtFile) ReadOnly() bool { return true }

// Close marks the handle closed and closes any owned underlying fs.File.
func (f *ReaderAtFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return nil
	}
	f.closed = true
	f.held = LockNone
	if f.closer != nil {
		return mapFSError(f.closer.Close())
	}
	return nil
}

func mapFSError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: %w", ErrNotExist, err)
	case errors.Is(err, fs.ErrInvalid):
		return fmt.Errorf("%w: %w", ErrInvalidOptions, err)
	case errors.Is(err, fs.ErrClosed):
		return fmt.Errorf("%w: %w", ErrClosed, err)
	default:
		return err
	}
}
