package wal

import (
	"errors"
	"sync"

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
	mu         sync.Mutex
	io         storage.IO
	w          *Writer
	dirty      DirtyPageSource
	retention  ReaderRetentionSource
	header     *storage.Header0
	checkpoint uint64 // in-memory mirror of Header0.CheckpointLSN
	lastLSN    uint64 // last WAL LSN observed
	closed     bool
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

	return &Checkpointer{
		io:         io,
		w:          w,
		dirty:      dirty,
		header:     header,
		checkpoint: header.CheckpointLSN,
		lastLSN:    w.LSN(),
	}, nil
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

// ShouldCheckpoint reports whether the passive threshold has been reached.
func (c *Checkpointer) ShouldCheckpoint() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frameDeltaLocked() >= PassiveFlushThreshold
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
	nextHeader := *c.header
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

	c.header.CheckpointLSN = newCheckpointLSN
	c.checkpoint = newCheckpointLSN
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
