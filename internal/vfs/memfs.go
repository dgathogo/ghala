package vfs

import (
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"sync"
)

type memInode struct {
	data []byte
	AdvisoryLock
}

type memFileInfo struct {
	size int64
}

func (i memFileInfo) Size() int64    { return i.size }
func (i memFileInfo) ReadOnly() bool { return false }

// MemFS is a thread-safe in-memory implementation of FS.
type MemFS struct {
	mu    sync.Mutex
	dirs  map[string]struct{}
	files map[string]*memInode
}

var _ FS = (*MemFS)(nil)

// NewMemFS creates an empty in-memory filesystem rooted at ".".
func NewMemFS() *MemFS {
	return &MemFS{
		dirs:  map[string]struct{}{".": {}},
		files: make(map[string]*memInode),
	}
}

func (m *MemFS) checkAncestorsLocked(clean string) error {
	cur := path.Dir(clean)
	for cur != "." {
		if _, isFile := m.files[cur]; isFile {
			return ErrNotDir
		}
		cur = path.Dir(cur)
	}
	return nil
}

func (m *MemFS) lookupPathLocked(p string) (exists, isDir bool) {
	if _, ok := m.dirs[p]; ok {
		return true, true
	}
	if _, ok := m.files[p]; ok {
		return true, false
	}
	return false, false
}

func (m *MemFS) checkFilePathLocked(clean string, mustBeDir, forCreate bool) error {
	if _, isDir := m.dirs[clean]; isDir {
		return ErrIsDir
	}
	if mustBeDir && clean != "." {
		if _, isFile := m.files[clean]; isFile {
			return ErrNotDir
		}
		if forCreate {
			if _, ok := m.dirs[path.Dir(clean)]; !ok {
				return ErrNotExist
			}
			return ErrIsDir
		}
		return ErrNotExist
	}
	return nil
}

// Open opens or creates an in-memory file according to opts.
func (m *MemFS) Open(name string, opts OpenOptions) (File, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidOptions)
	}
	if err := ValidateOpenOptions(opts); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	clean, mustBeDir, err := ResolveVirtualPath(name, m.lookupPathLocked)
	if err != nil {
		return nil, err
	}
	if err := m.checkFilePathLocked(clean, mustBeDir, opts.Create); err != nil {
		return nil, err
	}

	inode, exists := m.files[clean]
	if exists && opts.Create && opts.Exclusive {
		return nil, ErrExist
	}
	if !exists {
		if !opts.Create {
			return nil, ErrNotExist
		}
		parent := path.Dir(clean)
		if _, ok := m.dirs[parent]; !ok {
			return nil, ErrNotExist
		}
		inode = &memInode{}
		m.files[clean] = inode
	}

	if opts.Lock != LockNone {
		if err := inode.TryLock(opts.Lock); err != nil {
			return nil, err
		}
	}
	if opts.Truncate {
		clear(inode.data)
		inode.data = inode.data[:0]
	}

	return &MemFile{
		fs:       m,
		inode:    inode,
		readOnly: opts.ReadOnly,
		held:     opts.Lock,
	}, nil
}

// Stat returns size metadata for the named regular file.
func (m *MemFS) Stat(name string) (FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	clean, mustBeDir, err := ResolveVirtualPath(name, m.lookupPathLocked)
	if err != nil {
		return nil, err
	}
	if err := m.checkFilePathLocked(clean, mustBeDir, false); err != nil {
		return nil, err
	}
	inode, ok := m.files[clean]
	if !ok {
		return nil, ErrNotExist
	}
	return memFileInfo{size: int64(len(inode.data))}, nil
}

// Remove unlinks the named regular file (open handles stay valid until closed).
func (m *MemFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	clean, mustBeDir, err := ResolveVirtualPath(name, m.lookupPathLocked)
	if err != nil {
		return err
	}
	if err := m.checkFilePathLocked(clean, mustBeDir, false); err != nil {
		return err
	}
	if _, ok := m.files[clean]; !ok {
		return ErrNotExist
	}
	delete(m.files, clean)
	return nil
}

// Rename atomically renames oldPath to newPath, replacing any existing regular file.
func (m *MemFS) Rename(oldPath, newPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cleanOld, oldMustBeDir, err := ResolveVirtualPath(oldPath, m.lookupPathLocked)
	if err != nil {
		return err
	}
	cleanNew, newMustBeDir, err := ResolveVirtualPath(newPath, m.lookupPathLocked)
	if err != nil {
		return err
	}

	if err := m.checkFilePathLocked(cleanOld, oldMustBeDir, false); err != nil {
		return err
	}
	inode, ok := m.files[cleanOld]
	if !ok {
		return ErrNotExist
	}
	if err := m.checkFilePathLocked(cleanNew, newMustBeDir, false); err != nil {
		return err
	}
	if cleanOld == cleanNew {
		return nil
	}
	parent := path.Dir(cleanNew)
	if _, ok := m.dirs[parent]; !ok {
		return ErrNotExist
	}

	m.files[cleanNew] = inode
	delete(m.files, cleanOld)
	return nil
}

// SyncDir validates that dir exists and is a directory.
func (m *MemFS) SyncDir(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	clean, _, err := ResolveVirtualPath(dir, m.lookupPathLocked)
	if err != nil {
		return err
	}

	if _, isFile := m.files[clean]; isFile {
		return ErrNotDir
	}
	if err := m.checkAncestorsLocked(clean); err != nil {
		return err
	}
	if _, isDir := m.dirs[clean]; !isDir {
		return ErrNotExist
	}
	return nil
}

// MkdirAll creates dir and any missing parent directories.
func (m *MemFS) MkdirAll(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	clean, _, err := ResolveVirtualPath(dir, m.lookupPathLocked)
	if err != nil {
		return err
	}

	if clean == "." {
		return nil
	}
	var prefixes []string
	cur := clean
	for cur != "." {
		if _, isFile := m.files[cur]; isFile {
			return ErrNotDir
		}
		prefixes = append(prefixes, cur)
		cur = path.Dir(cur)
	}
	for _, p := range slices.Backward(prefixes) {
		m.dirs[p] = struct{}{}
	}
	return nil
}

// MemFile is an open handle to a MemFS file.
type MemFile struct {
	fs       *MemFS
	inode    *memInode
	readOnly bool
	held     LockMode
	closed   bool
}

var _ File = (*MemFile)(nil)

// ReadAt reads up to len(p) bytes starting at off.
func (f *MemFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return 0, ErrClosed
	}
	if off < 0 {
		return 0, ErrInvalidOffset
	}
	if len(p) == 0 {
		return 0, nil
	}
	sz := int64(len(f.inode.data))
	if off >= sz {
		return 0, io.EOF
	}
	n := copy(p, f.inode.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// WriteAt writes len(p) bytes starting at off, extending and zero-filling gaps if needed.
func (f *MemFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return 0, ErrClosed
	}
	if f.readOnly {
		return 0, ErrReadOnly
	}
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return 0, ErrInvalidOffset
	}
	if len(p) == 0 {
		return 0, nil
	}
	end := off + int64(len(p))
	if end > int64(len(f.inode.data)) {
		if int64(cap(f.inode.data)) >= end {
			clear(f.inode.data[len(f.inode.data):end])
			f.inode.data = f.inode.data[:end]
		} else {
			newCap := max(end, int64(cap(f.inode.data))*2)
			grown := make([]byte, end, newCap)
			copy(grown, f.inode.data)
			f.inode.data = grown
		}
	}
	copy(f.inode.data[off:end], p)
	return len(p), nil
}

// Size returns the file size in bytes.
func (f *MemFile) Size() (int64, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return 0, ErrClosed
	}
	return int64(len(f.inode.data)), nil
}

// Truncate resizes the file to size bytes.
func (f *MemFile) Truncate(size int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	if f.readOnly {
		return ErrReadOnly
	}
	if size < 0 {
		return ErrInvalidSize
	}
	cur := int64(len(f.inode.data))
	switch {
	case size < cur:
		clear(f.inode.data[size:])
		f.inode.data = f.inode.data[:size]
	case size > cur:
		grown := make([]byte, size)
		copy(grown, f.inode.data)
		f.inode.data = grown
	}
	return nil
}

// Sync validates handle state and sync mode; in-memory writes are already visible.
func (f *MemFile) Sync(mode SyncMode) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	if f.readOnly {
		return ErrReadOnly
	}
	if !mode.Valid() {
		return fmt.Errorf("%w: unknown sync mode %d", ErrInvalidOptions, mode)
	}
	return nil
}

// Lock acquires a non-blocking advisory lock on the backing inode.
func (f *MemFile) Lock(mode LockMode) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	return f.inode.Transition(f.readOnly, &f.held, mode)
}

// Unlock releases any advisory lock held by this handle.
func (f *MemFile) Unlock() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return ErrClosed
	}
	f.inode.Unlock(f.held)
	f.held = LockNone
	return nil
}

// ReadOnly reports whether this handle was opened read-only.
func (f *MemFile) ReadOnly() bool {
	return f.readOnly
}

// Close releases any held advisory lock and closes the handle.
func (f *MemFile) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return nil
	}
	f.closed = true
	f.inode.Unlock(f.held)
	f.held = LockNone
	return nil
}
