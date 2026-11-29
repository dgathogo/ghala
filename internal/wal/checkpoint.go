package wal

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

const (
	// PassiveFlushThreshold is the number of WAL frames written since the last checkpoint
	// that triggers a passive checkpoint: dirty database pages are flushed from the buffer
	// cache to the main file when the WAL reaches PassiveFlushThreshold frames.
	PassiveFlushThreshold uint64 = 1000
)

var (
	// ErrCheckpointerClosed indicates an operation was attempted on a closed checkpointer.
	ErrCheckpointerClosed = errors.New("checkpointer is closed")

	// ErrNilDirtySource indicates the checkpointer was created without a dirty page source.
	ErrNilDirtySource = errors.New("dirty page source must not be nil")
)

// DirtyPageSource provides the set of dirty pages and their latest images for checkpointing.
// Writers register dirty pages explicitly via this interface; the checkpoint trigger logic is
// independent of the source.
type DirtyPageSource interface {
	// DirtyPages returns the page IDs modified since the last checkpoint.
	DirtyPages() []page.ID

	// PageImage copies the latest committed image of the given page into dst (len >= PageSize).
	// Returns false if the page is unknown or no longer dirty.
	PageImage(id page.ID, dst []byte) bool

	// Clear removes the given pages from the dirty set (called after a successful flush).
	Clear(ids []page.ID)
}

// ReaderRetentionSource checks whether any active readers require older WAL frames or pages.
type ReaderRetentionSource interface {
	// RequiresWALRetention reports whether active readers are currently reading older snapshots.
	RequiresWALRetention() bool
}

// Checkpointer implements the passive checkpoint trigger:
// when the WAL reaches PassiveFlushThreshold frames since the last checkpoint (Header0.CheckpointLSN),
// dirty pages are flushed to the main file via page.IO and the checkpoint LSN is persisted.
//
// Trigger semantics:
//   - MaybeCheckpoint is called after WAL appends/commits; it flushes only when
//     LSN - Header0.CheckpointLSN >= PassiveFlushThreshold (or force is set).
//   - The flush writes page images via page.IO, fsyncs, then persists the updated
//     Header0 (CheckpointLSN = current WAL LSN) to Page 0 and fsyncs the main file.
//   - Flushing pages before persisting the header guarantees crash-safety: if the
//     process dies mid-checkpoint, recovery still replays frames with
//     LSN > disk Page LSN (pages) or LSN > Header0.CheckpointLSN.
type Checkpointer struct {
	mu               sync.Mutex
	io               storage.IO
	w                *Writer
	dirty            DirtyPageSource
	retention        ReaderRetentionSource
	headerMu         *sync.Mutex
	header           *storage.Header0
	checkpoint       uint64 // in-memory mirror of Header0.CheckpointLSN
	checkpointAtomic atomic.Uint64
	lastLSN          uint64 // last WAL LSN observed
	closed           bool
}

// NewCheckpointer creates a passive checkpoint trigger bound to a WAL writer, main-file
// page I/O, a dirty page source, and the database header (Header0) whose CheckpointLSN
// is persisted on each checkpoint.
func NewCheckpointer(w *Writer, io storage.IO, dirty DirtyPageSource, header *storage.Header0) (*Checkpointer, error) {
	if w == nil {
		return nil, ErrNilDirtySource
	}
	if io == nil {
		return nil, ErrNilDirtySource
	}
	if dirty == nil {
		return nil, ErrNilDirtySource
	}
	if header == nil {
		return nil, ErrNilDirtySource
	}

	cp := &Checkpointer{
		io:         io,
		w:          w,
		dirty:      dirty,
		header:     header,
		checkpoint: header.CheckpointLSN,
		lastLSN:    w.LSN(),
	}
	cp.checkpointAtomic.Store(header.CheckpointLSN)
	return cp, nil
}

// SetHeaderLock installs the mutex synchronizing reads and writes of header.
func (c *Checkpointer) SetHeaderLock(mu *sync.Mutex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.headerMu = mu
}

func (c *Checkpointer) copyHeader() storage.Header0 {
	if c.headerMu != nil {
		c.headerMu.Lock()
		h := *c.header
		c.headerMu.Unlock()
		return h
	}
	return *c.header
}

func (c *Checkpointer) updateHeaderCheckpoint(lsn uint64) {
	if c.headerMu != nil {
		c.headerMu.Lock()
		c.header.CheckpointLSN = lsn
		c.headerMu.Unlock()
		return
	}
	c.header.CheckpointLSN = lsn
}

// SetRetentionSource associates a ReaderRetentionSource with the checkpointer.
func (c *Checkpointer) SetRetentionSource(retention ReaderRetentionSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retention = retention
}

// FrameDelta returns the number of WAL frames written since the last checkpoint.
func (c *Checkpointer) FrameDelta() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frameDeltaLocked()
}

func (c *Checkpointer) frameDeltaLocked() uint64 {
	lsn := c.w.LSN()
	c.lastLSN = lsn
	if lsn <= c.checkpoint {
		return 0
	}
	return lsn - c.checkpoint
}

// ShouldCheckpoint reports whether the passive threshold has been reached
// without contending with an in-flight checkpoint's disk I/O.
func (c *Checkpointer) ShouldCheckpoint() bool {
	lsn := c.w.LSN()
	cp := c.checkpointAtomic.Load()
	return lsn > cp && lsn-cp >= PassiveFlushThreshold
}

// SnapshotAndFlush captures dirty page images during the brief acquireSnap
// window (with zero disk I/O inside it), then syncs the WAL, writes and syncs
// the captured images and header outside the snapshot lock.
func (c *Checkpointer) SnapshotAndFlush(
	force bool,
	acquireSnap func() (release func(), ok bool),
) (bool, uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return false, 0, ErrCheckpointerClosed
	}
	if c.retention != nil && c.retention.RequiresWALRetention() {
		return false, 0, nil
	}
	if !force && c.frameDeltaLocked() < PassiveFlushThreshold {
		return false, 0, nil
	}
	release, ok := acquireSnap()
	if !ok {
		return false, 0, nil
	}

	snapLSN := c.w.LSN()
	ids := c.dirty.DirtyPages()
	type snapPage struct {
		id  page.ID
		buf *page.Buffer
	}
	snaps := make([]snapPage, 0, len(ids))
	for _, id := range ids {
		buf := page.GetBuffer()
		if !c.dirty.PageImage(id, buf[:]) {
			page.PutBuffer(buf)
			continue
		}
		snaps = append(snaps, snapPage{id: id, buf: buf})
	}
	nextHeader := c.copyHeader()
	release()

	defer func() {
		for _, s := range snaps {
			page.PutBuffer(s.buf)
		}
	}()

	if c.retention != nil && c.retention.RequiresWALRetention() {
		return false, 0, nil
	}
	if c.w.DurableLSN() < snapLSN {
		if err := c.w.Sync(); err != nil {
			return false, 0, err
		}
	}

	flushedIDs := make([]page.ID, 0, len(snaps))
	for _, s := range snaps {
		image := s.buf[:]
		if sp, wrapErr := page.WrapSlottedPage(image); wrapErr == nil {
			if sp.PageLSN() > snapLSN {
				continue
			}
			sp.StampChecksum()
		}
		if err := c.io.WritePage(s.id, image); err != nil {
			return false, 0, err
		}
		flushedIDs = append(flushedIDs, s.id)
	}
	if err := c.io.Sync(); err != nil {
		return false, 0, err
	}

	nextHeader.CheckpointLSN = snapLSN
	headerBuf := make([]byte, page.PageSize)
	if err := nextHeader.Encode(headerBuf); err != nil {
		return false, 0, err
	}
	if err := c.io.WritePage(0, headerBuf); err != nil {
		return false, 0, err
	}
	if err := c.io.Sync(); err != nil {
		return false, 0, err
	}

	c.updateHeaderCheckpoint(snapLSN)
	c.checkpoint = snapLSN
	c.checkpointAtomic.Store(snapLSN)
	if aware, ok := c.dirty.(interface {
		ClearUpTo([]page.ID, uint64)
	}); ok {
		aware.ClearUpTo(flushedIDs, snapLSN)
	} else {
		c.dirty.Clear(flushedIDs)
	}
	return true, snapLSN, nil
}

// MaybeCheckpoint runs a passive checkpoint if the 1,000-frame threshold has been reached.
// force=true flushes regardless of the threshold (explicit `PRAGMA checkpoint` semantics).
// Returns true if a checkpoint was executed.
func (c *Checkpointer) MaybeCheckpoint(force bool) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return false, ErrCheckpointerClosed
	}

	if c.retention != nil && c.retention.RequiresWALRetention() {
		return false, nil
	}

	if !force && c.frameDeltaLocked() < PassiveFlushThreshold {
		return false, nil
	}

	if err := c.checkpointLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// checkpointLocked flushes all dirty pages, fsyncs the main file, and persists
// Header0.CheckpointLSN = current WAL LSN. The caller must hold c.mu.
func (c *Checkpointer) checkpointLocked() error {
	// Make the WAL durable before any page reaches the base file: a page image
	// must never be persisted ahead of the log record that justifies it. In
	// deferred-durability mode this is the only barrier between commits; in the
	// synced modes the last commit already flushed the log, so this is a cheap
	// redundant sync.
	if err := c.w.Sync(); err != nil {
		return err
	}

	// Sample the durable LSN established by Sync() so no unsynced WAL frame
	// appended after Sync() is ever claimed as checkpointed or flushed ahead
	// of its WAL record.
	newCheckpointLSN := c.w.DurableLSN()
	ids := c.dirty.DirtyPages()
	flushedIDs := make([]page.ID, 0, len(ids))

	// Flush dirty page images first; header persistence is the commit point.
	for _, id := range ids {
		buf := page.GetBuffer()
		image := (*buf)[:]
		if !c.dirty.PageImage(id, image) {
			page.PutBuffer(buf)
			continue
		}
		// Never flush a page image whose LSN exceeds the durable WAL watermark.
		if sp, wrapErr := page.WrapSlottedPage(image); wrapErr == nil {
			if sp.PageLSN() > newCheckpointLSN {
				page.PutBuffer(buf)
				continue
			}
			sp.StampChecksum()
		}
		err := c.io.WritePage(id, image)
		page.PutBuffer(buf)
		if err != nil {
			return err
		}
		flushedIDs = append(flushedIDs, id)
	}

	// Fsync main file so flushed pages are durable before advancing the checkpoint LSN.
	if err := c.io.Sync(); err != nil {
		return err
	}

	// Persist the advanced checkpoint LSN on Page 0 and fsync before updating
	// in-memory state or clearing the dirty set.
	nextHeader := c.copyHeader()
	nextHeader.CheckpointLSN = newCheckpointLSN
	headerBuf := make([]byte, page.PageSize)
	if err := nextHeader.Encode(headerBuf); err != nil {
		return err
	}
	if err := c.io.WritePage(0, headerBuf); err != nil {
		return err
	}
	if err := c.io.Sync(); err != nil {
		return err
	}

	c.updateHeaderCheckpoint(newCheckpointLSN)
	c.checkpoint = newCheckpointLSN
	c.checkpointAtomic.Store(newCheckpointLSN)
	if aware, ok := c.dirty.(interface {
		ClearUpTo([]page.ID, uint64)
	}); ok {
		aware.ClearUpTo(flushedIDs, newCheckpointLSN)
	} else {
		c.dirty.Clear(flushedIDs)
	}

	return nil
}

// CheckpointLSN returns the last checkpointed WAL frame sequence number.
func (c *Checkpointer) CheckpointLSN() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checkpoint
}

// Close marks the checkpointer closed. Shutdown checkpoint (flush all + persist) should be
// performed via MaybeCheckpoint(true) before Close.
func (c *Checkpointer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
}
