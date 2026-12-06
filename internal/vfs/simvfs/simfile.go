package simvfs

import (
	"fmt"
	"io"
	"math"

	"ghala.dev/internal/vfs"
)

type simInode struct {
	id               uint64
	openCount        int
	sharedCount      int
	exclusive        bool
	osCache          []byte
	osSize           int64
	osSynced         []byte
	osSyncedSize     int64
	dirtyFromOS      map[uint64]struct{}
	mediaDurable     []byte
	mediaDurableSize int64
	dirtyFromMedia   map[uint64]struct{}
}

func newSimInode(id uint64) *simInode {
	return &simInode{
		id:             id,
		dirtyFromOS:    make(map[uint64]struct{}),
		dirtyFromMedia: make(map[uint64]struct{}),
	}
}

func (n *simInode) tryLock(mode vfs.LockMode) error {
	switch mode {
	case vfs.LockShared:
		if n.exclusive {
			return vfs.ErrLocked
		}
		n.sharedCount++
		return nil
	case vfs.LockExclusive:
		if n.exclusive || n.sharedCount > 0 {
			return vfs.ErrLocked
		}
		n.exclusive = true
		return nil
	default:
		return fmt.Errorf("%w: unknown lock mode %d", vfs.ErrInvalidOptions, mode)
	}
}

func (n *simInode) unlock(mode vfs.LockMode) {
	switch mode {
	case vfs.LockShared:
		if n.sharedCount > 0 {
			n.sharedCount--
		}
	case vfs.LockExclusive:
		n.exclusive = false
	}
}

func (n *simInode) markDirtyRange(start, end int64, sectorSize int) {
	if end <= start {
		return
	}
	sec := int64(sectorSize)
	first := uint64(start / sec)
	last := uint64((end - 1) / sec)
	for s := first; s <= last; s++ {
		n.dirtyFromOS[s] = struct{}{}
		n.dirtyFromMedia[s] = struct{}{}
	}
}

func (n *simInode) writeLocked(p []byte, off int64, sectorSize int) {
	oldSize := n.osSize
	end := off + int64(len(p))
	if end > oldSize {
		if int64(cap(n.osCache)) < end {
			grown := make([]byte, end)
			copy(grown, n.osCache)
			n.osCache = grown
		} else {
			clear(n.osCache[len(n.osCache):end])
			n.osCache = n.osCache[:end]
		}
		n.osSize = end
	}
	copy(n.osCache[off:end], p)
	dirtyStart := min(off, oldSize)
	n.markDirtyRange(dirtyStart, end, sectorSize)
}

func (n *simInode) truncateLocked(size int64, sectorSize int) {
	oldSize := n.osSize
	switch {
	case size < oldSize:
		clear(n.osCache[size:])
		n.osCache = n.osCache[:size]
		n.osSize = size
		n.markDirtyRange(size, oldSize, sectorSize)
	case size > oldSize:
		grown := make([]byte, size)
		copy(grown, n.osCache)
		n.osCache = grown
		n.osSize = size
		n.markDirtyRange(oldSize, size, sectorSize)
	}
}

// SimFile is an open handle to a file inside a SimFS.
type SimFile struct {
	fs       *SimFS
	inode    *simInode
	readOnly bool
	held     vfs.LockMode
	closed   bool
}

var _ vfs.File = (*SimFile)(nil)

// ReadAt reads up to len(p) bytes starting at off, subject to fault injection.
func (f *SimFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return 0, vfs.ErrClosed
	}
	if off < 0 {
		return 0, vfs.ErrInvalidOffset
	}
	if len(p) == 0 {
		return 0, nil
	}

	f.fs.metrics.Reads++
	if f.fs.triggerCountdown(&f.fs.faults.FailAfterReads) {
		return 0, ErrInjected
	}
	if f.fs.faults.ReadErrProb > 0 || f.fs.faults.ShortReadProb > 0 {
		u := f.fs.faultRNG.Float64()
		if u < f.fs.faults.ReadErrProb {
			return 0, ErrInjected
		}
		if u < f.fs.faults.ReadErrProb+f.fs.faults.ShortReadProb &&
			off <= f.inode.osSize && int64(len(p)) <= f.inode.osSize-off {
			if len(p) == 1 {
				return 0, vfs.ErrShortRead
			}
			n := 1 + f.fs.faultRNG.IntN(len(p)-1)
			copy(p[:n], f.inode.osCache[off:off+int64(n)])
			f.fs.metrics.BytesRead += uint64(n)
			return n, vfs.ErrShortRead
		}
	}

	if off >= f.inode.osSize {
		return 0, io.EOF
	}
	n := copy(p, f.inode.osCache[off:f.inode.osSize])
	f.fs.metrics.BytesRead += uint64(n)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// WriteAt writes len(p) bytes starting at off, subject to capacity and fault injection.
func (f *SimFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return 0, vfs.ErrClosed
	}
	if f.readOnly {
		return 0, vfs.ErrReadOnly
	}
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return 0, vfs.ErrInvalidOffset
	}
	if len(p) == 0 {
		return 0, nil
	}

	f.fs.metrics.Writes++
	if f.fs.triggerCountdown(&f.fs.faults.FailAfterWrites) {
		return 0, ErrInjected
	}
	if f.fs.faults.WriteErrProb > 0 || f.fs.faults.ShortWriteProb > 0 {
		u := f.fs.faultRNG.Float64()
		if u < f.fs.faults.WriteErrProb {
			return 0, ErrInjected
		}
		if u < f.fs.faults.WriteErrProb+f.fs.faults.ShortWriteProb {
			if len(p) == 1 {
				return 0, vfs.ErrShortWrite
			}
			n := 1 + f.fs.faultRNG.IntN(len(p)-1)
			if err := f.fs.checkCapacityLocked(f.inode, off+int64(n)); err != nil {
				return 0, err
			}
			f.inode.writeLocked(p[:n], off, f.fs.sectorSize)
			f.fs.metrics.BytesWritten += uint64(n)
			return n, vfs.ErrShortWrite
		}
	}

	end := off + int64(len(p))
	if err := f.fs.checkCapacityLocked(f.inode, end); err != nil {
		return 0, err
	}
	f.inode.writeLocked(p, off, f.fs.sectorSize)
	f.fs.metrics.BytesWritten += uint64(len(p))
	return len(p), nil
}

// Size returns the current file size in bytes.
func (f *SimFile) Size() (int64, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return 0, vfs.ErrClosed
	}
	return f.inode.osSize, nil
}

// Truncate resizes the file to size bytes.
func (f *SimFile) Truncate(size int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return vfs.ErrClosed
	}
	if f.readOnly {
		return vfs.ErrReadOnly
	}
	if size < 0 {
		return vfs.ErrInvalidSize
	}

	f.fs.metrics.Truncates++
	if f.fs.triggerCountdown(&f.fs.faults.FailAfterTruncates) {
		return ErrInjected
	}
	if f.fs.faults.TruncateErrProb > 0 && f.fs.faultRNG.Float64() < f.fs.faults.TruncateErrProb {
		return ErrInjected
	}
	if err := f.fs.checkCapacityLocked(f.inode, size); err != nil {
		return err
	}
	f.inode.truncateLocked(size, f.fs.sectorSize)
	return nil
}

// Sync promotes dirty writes to OS-synced or physical-media-durable tiers.
func (f *SimFile) Sync(mode vfs.SyncMode) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return vfs.ErrClosed
	}
	if f.readOnly {
		return vfs.ErrReadOnly
	}
	if !mode.Valid() {
		return fmt.Errorf("%w: unknown sync mode %d", vfs.ErrInvalidOptions, mode)
	}

	if mode == vfs.SyncOS {
		f.fs.metrics.SyncOS++
	} else {
		f.fs.metrics.SyncFull++
	}
	if f.fs.shouldFailSyncLocked() {
		return ErrInjected
	}

	f.inode.osSynced = dupBytes(f.inode.osCache)
	f.inode.osSyncedSize = f.inode.osSize
	clear(f.inode.dirtyFromOS)

	if mode == vfs.SyncFull {
		f.inode.mediaDurable = dupBytes(f.inode.osCache)
		f.inode.mediaDurableSize = f.inode.osSize
		clear(f.inode.dirtyFromMedia)
	}
	return nil
}

// Lock acquires a non-blocking advisory lock on the backing inode.
func (f *SimFile) Lock(mode vfs.LockMode) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return vfs.ErrClosed
	}
	if !mode.Valid() {
		return fmt.Errorf("%w: unknown lock mode %d", vfs.ErrInvalidOptions, mode)
	}
	if f.readOnly && mode == vfs.LockExclusive {
		return vfs.ErrReadOnly
	}
	if mode == vfs.LockNone {
		f.inode.unlock(f.held)
		f.held = vfs.LockNone
		return nil
	}
	if f.held == mode {
		return nil
	}
	if f.held != vfs.LockNone {
		return vfs.ErrNotSupported
	}
	if err := f.inode.tryLock(mode); err != nil {
		return err
	}
	f.held = mode
	return nil
}

// Unlock releases any advisory lock held by this handle.
func (f *SimFile) Unlock() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return vfs.ErrClosed
	}
	f.inode.unlock(f.held)
	f.held = vfs.LockNone
	return nil
}

// ReadOnly reports whether this handle was opened read-only.
func (f *SimFile) ReadOnly() bool {
	return f.readOnly
}

// Close releases any held lock, decrements the open count, and closes the handle.
func (f *SimFile) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()

	if f.closed {
		return nil
	}
	f.closed = true
	f.inode.unlock(f.held)
	f.held = vfs.LockNone
	if f.inode.openCount > 0 {
		f.inode.openCount--
	}
	return nil
}

func dupBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
