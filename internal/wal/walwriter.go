package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"sync"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// MaxWALFrameSize is the maximum size of a WAL frame (WALFrameHeaderSize header + page.PageSize payload).
const MaxWALFrameSize = WALFrameHeaderSize + page.PageSize

var walBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, MaxWALFrameSize)
		return &buf
	},
}

// ErrWALClosed indicates an operation was attempted on a closed WAL writer.
var ErrWALClosed = errors.New("WAL writer is closed")

// WriterHooks carries the callbacks a Writer invokes after each successful
// durable log event. The writer is the single choke point for frame appends
// and commit/abort marks, so hooking it observes every transaction outcome
// regardless of which package issued the call. Nil callbacks report nothing.
type WriterHooks struct {
	// FrameAppended fires after one frame is successfully appended.
	FrameAppended func()
	// Committed fires after a commit mark is written (whether or not a barrier
	// is configured), so it counts committed transactions rather than barriers.
	Committed func()
	// Aborted fires after an abort mark is written.
	Aborted func()
}

// Writer appends WAL frames to a companion `<dbname>.wal` file and enforces the
// durability guarantee: a transaction is committed if and only if a Commit Mark (FrameTypeCommitMark)
// frame is written and flushed with the configured commit barrier.
type Writer struct {
	mu            sync.Mutex
	inFlightSyncs sync.WaitGroup
	file          *os.File
	lsn           uint64
	durable       uint64 // highest LSN known to be fsynced
	offset        int64
	closed        bool
	hooks         WriterHooks
	batchBuf      []byte

	// commitSync is the barrier Commit applies to make a commit mark durable.
	// nil defers durability to the next Sync (a checkpoint): the mark reaches
	// the OS but is not flushed, so the commit survives a process crash but not
	// an OS crash or power loss.
	commitSync func(*os.File) error
}

// OpenWriter opens or creates a WAL file for append-only frame writes.
// If the file already exists with frames, it streams existing frames, recovers
// the highest LSN and write offset, and truncates any torn or corrupted trailing frames.
func OpenWriter(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open WAL writer: %w", err)
	}

	w := &Writer{
		file: f,
	}

	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat WAL file: %w", err)
	}

	if fi.Size() == 0 {
		return w, nil
	}

	rec, err := analyzeWALStream(f, fi.Size())
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("read WAL file: %w", err)
	}
	if rec.TruncatedOffset() != -1 {
		if err := f.Truncate(rec.TruncatedOffset()); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("truncate torn WAL: %w", err)
		}
		if err := storage.SyncFile(f); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("sync truncated WAL: %w", err)
		}
		w.offset = rec.TruncatedOffset()
	} else {
		w.offset = fi.Size()
	}
	w.lsn = rec.MaxLSN()
	// The recovered maximum is treated as durable: the frames are on disk and
	// the startup checkpoint flushes the log before any page can be written
	// back, so seeding the watermark here is safe even under deferred
	// durability.
	w.durable = w.lsn

	return w, nil
}

// SetHooks installs the writer's durable-event callbacks. It must be called
// before the writer is used; a zero WriterHooks reports nothing.
func (w *Writer) SetHooks(hooks WriterHooks) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.hooks = hooks
}

// SetCommitSync installs the durability barrier Commit applies to the WAL. A
// nil function defers durability to the next Sync (a checkpoint). It must be
// called before the writer is used.
func (w *Writer) SetCommitSync(fn func(*os.File) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.commitSync = fn
}

// HasCommitBarrier reports whether a commit barrier is configured. It is false
// under deferred durability, where there is no barrier to apply or batch.
func (w *Writer) HasCommitBarrier() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.commitSync != nil
}

// LSN returns the current frame sequence number (number of frames appended).
func (w *Writer) LSN() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lsn
}

// DurableLSN returns the highest LSN known to be fsynced. Appending frames
// does not advance it; Sync and Commit do, because both fsync the file. The
// buffer pool's flush gate compares page LSNs against this value so no page
// image reaches storage ahead of its WAL frame.
func (w *Writer) DurableLSN() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.durable
}

// Offset returns the current write offset in bytes.
func (w *Writer) Offset() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.offset
}

// AppendFrame writes a WAL frame (header + payload) to the end of the WAL file and
// returns the assigned LSN. The caller must hold no locks.
func (w *Writer) AppendFrame(frame *Frame, payload []byte) (uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, ErrWALClosed
	}

	nextLSN := w.lsn + 1
	frame.lsn = nextLSN

	bufPtr, ok := walBufferPool.Get().(*[]byte)
	if !ok {
		b := make([]byte, MaxWALFrameSize)
		bufPtr = &b
	}
	defer walBufferPool.Put(bufPtr)
	buf := *bufPtr

	if err := frame.Encode(buf, payload); err != nil {
		return 0, fmt.Errorf("encode WAL frame: %w", err)
	}

	total := frame.TotalSize()
	n, err := w.file.WriteAt(buf[:total], w.offset)
	if err != nil {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return 0, fmt.Errorf("write WAL frame: %w", err)
	}
	if n < total {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return 0, fmt.Errorf("short WAL write: %d of %d bytes", n, total)
	}

	w.lsn = nextLSN
	w.offset += int64(total)
	if w.hooks.FrameAppended != nil {
		w.hooks.FrameAppended()
	}
	return w.lsn, nil
}

// PageWriteEntry pairs a page ID with its post-image bytes for batched WAL
// framing in AppendPageWriteBatch.
type PageWriteEntry struct {
	PageID page.ID
	Image  []byte
}

// AppendPageWriteBatch encodes and appends all page-write frames in entries in
// one contiguous WriteAt call, returning the LSN assigned to entries[0] (the
// remaining entries take firstLSN+1 .. firstLSN+len(entries)-1). An empty slice
// is a no-op returning (0, nil).
func (w *Writer) AppendPageWriteBatch(txID uint32, entries []PageWriteEntry) (uint64, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	totalBytes := 0
	for _, entry := range entries {
		if len(entry.Image) > page.PageSize {
			return 0, fmt.Errorf(
				"page write image of %d bytes exceeds the %d-byte page size",
				len(entry.Image),
				page.PageSize,
			)
		}
		totalBytes += WALFrameHeaderSize + len(entry.Image)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, ErrWALClosed
	}

	if cap(w.batchBuf) < totalBytes {
		w.batchBuf = make([]byte, totalBytes)
	}
	buf := w.batchBuf[:totalBytes]

	firstLSN := w.lsn + 1
	off := 0
	for i, entry := range entries {
		frame := Frame{
			lsn:           firstLSN + uint64(i),
			txID:          txID,
			pageID:        entry.PageID,
			frameType:     FrameTypePageWrite,
			payloadLength: uint16(len(entry.Image)),
		}
		if err := frame.Encode(buf[off:], entry.Image); err != nil {
			return 0, fmt.Errorf("encode WAL frame: %w", err)
		}
		off += WALFrameHeaderSize + len(entry.Image)
	}

	n, err := w.file.WriteAt(buf, w.offset)
	if err != nil {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return 0, fmt.Errorf("write WAL frame batch: %w", err)
	}
	if n < totalBytes {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return 0, fmt.Errorf("short WAL batch write: %d of %d bytes", n, totalBytes)
	}

	w.lsn = firstLSN + uint64(len(entries)) - 1
	w.offset += int64(totalBytes)
	if w.hooks.FrameAppended != nil {
		for range entries {
			w.hooks.FrameAppended()
		}
	}
	return firstLSN, nil
}

// AppendPageWrite appends a Page Write frame for pageID carrying the page
// image and returns the assigned LSN. It is the single place that constructs
// a page-write frame, so every producer of a page post-image shares one
// frame shape. The image must be at most one page; a larger image is
// rejected rather than truncated.
func (w *Writer) AppendPageWrite(txID uint32, pageID page.ID, img []byte) (uint64, error) {
	if len(img) > page.PageSize {
		return 0, fmt.Errorf("page write image of %d bytes exceeds the %d-byte page size", len(img), page.PageSize)
	}
	return w.AppendFrame(NewFrame(0, txID, pageID, FrameTypePageWrite, len(img)), img)
}

// encodeMarkerFrame writes a zero-payload marker frame (Commit/Abort) header into buf and
// computes its CRC32-IEEE checksum. The caller must hold w.mu.
func encodeMarkerFrame(buf []byte, lsn uint64, txID uint32, frameType uint16) {
	binary.LittleEndian.PutUint64(buf[0:8], lsn)
	binary.LittleEndian.PutUint32(buf[8:12], txID)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(InvalidPageIDMarker))
	binary.LittleEndian.PutUint16(buf[16:18], frameType)
	binary.LittleEndian.PutUint16(buf[18:20], 0) // payload length
	binary.LittleEndian.PutUint32(buf[20:24], 0) // CRC zeroed during calculation
	binary.LittleEndian.PutUint64(buf[24:32], 0) // reserved

	// The CRC field is zeroed above, so the header is checksummed in one call.
	crc := crc32.ChecksumIEEE(buf[:WALFrameHeaderSize])
	binary.LittleEndian.PutUint32(buf[20:24], crc)
}

// WriteCommitMark appends a Commit Mark (FrameTypeCommitMark) frame for txID and
// returns its LSN. It does not apply a durability barrier: the caller decides
// when the mark becomes durable — Commit applies the configured barrier, and a
// group commit batches one barrier across several marks.
func (w *Writer) WriteCommitMark(txID uint32) (uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, ErrWALClosed
	}

	nextLSN := w.lsn + 1

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	encodeMarkerFrame(buf[:], nextLSN, txID, FrameTypeCommitMark)

	n, err := w.file.WriteAt(buf[:WALFrameHeaderSize], w.offset)
	if err != nil {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return 0, fmt.Errorf("write commit mark: %w", err)
	}
	if n < WALFrameHeaderSize {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return 0, fmt.Errorf("short commit mark write: %d of %d bytes", n, WALFrameHeaderSize)
	}

	w.lsn = nextLSN
	w.offset += int64(WALFrameHeaderSize)
	if w.hooks.Committed != nil {
		w.hooks.Committed()
	}
	return w.lsn, nil
}

// Commit writes a Commit Mark (FrameTypeCommitMark) frame for the given
// transaction and applies the configured commit barrier, making the commit
// durable. With no barrier configured the mark is written but not flushed, so
// durability is deferred to the next Sync (a checkpoint).
func (w *Writer) Commit(txID uint32) error {
	if _, err := w.WriteCommitMark(txID); err != nil {
		return err
	}
	return w.ApplyCommitBarrier()
}

// ApplyCommitBarrier flushes the WAL with the configured commit barrier so that
// every frame written so far is durable. A nil barrier is a no-op: the frames
// reach the OS but are not flushed, and durability is established by the next
// Sync. It is exported so a group commit can make several marks durable with
// one barrier.
//
// The fsync runs without w.mu so concurrent commits keep writing marks while it
// is in flight; those marks are not covered by this barrier and batch into the
// next one. The durable watermark advances only to the LSN captured before the
// flush, so a mark written during the flush is never reported durable early.
func (w *Writer) ApplyCommitBarrier() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return ErrWALClosed
	}
	fn := w.commitSync
	target := w.lsn
	file := w.file
	if fn != nil {
		w.inFlightSyncs.Add(1)
	}
	w.mu.Unlock()

	if fn == nil {
		return nil
	}
	defer w.inFlightSyncs.Done()
	if err := fn(file); err != nil {
		return fmt.Errorf("sync WAL on commit: %w", err)
	}

	w.mu.Lock()
	if target > w.durable {
		w.durable = target
	}
	w.mu.Unlock()
	return nil
}

// Abort writes an Abort Mark (FrameTypeAbortMark) frame for the given transaction.
func (w *Writer) Abort(txID uint32) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrWALClosed
	}

	nextLSN := w.lsn + 1

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	encodeMarkerFrame(buf[:], nextLSN, txID, FrameTypeAbortMark)

	n, err := w.file.WriteAt(buf[:WALFrameHeaderSize], w.offset)
	if err != nil {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return fmt.Errorf("write abort mark: %w", err)
	}
	if n < WALFrameHeaderSize {
		if n > 0 {
			_ = w.file.Truncate(w.offset)
		}
		return fmt.Errorf("short abort mark write: %d of %d bytes", n, WALFrameHeaderSize)
	}

	w.lsn = nextLSN
	w.offset += int64(WALFrameHeaderSize)
	if w.hooks.Aborted != nil {
		w.hooks.Aborted()
	}
	return nil
}

// Truncate resizes the WAL file to the specified byte offset and updates the writer's offset.
// If offset is 0, LSN is reset to 0. If offset > 0, LSN is recalibrated to match the highest
// valid frame sequence number up to that offset.
func (w *Writer) Truncate(offset int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrWALClosed
	}
	if offset < 0 {
		return errors.New("negative WAL truncate offset")
	}

	if err := w.file.Truncate(offset); err != nil {
		return fmt.Errorf("truncate WAL to offset %d: %w", offset, err)
	}
	if err := storage.SyncFile(w.file); err != nil {
		return fmt.Errorf("sync WAL after truncate: %w", err)
	}

	w.offset = offset
	if offset == 0 {
		w.lsn = 0
		w.durable = 0
		return nil
	}

	rec, err := analyzeWALStream(w.file, offset)
	if err != nil {
		return err
	}
	w.lsn = rec.MaxLSN()
	w.durable = w.lsn

	return nil
}

// Clear discards the WAL file's contents while keeping the frame sequence
// monotonic: the LSN watermark continues from the highest frame ever written,
// so page PageLSN stamps and the persisted checkpoint watermark stay
// comparable across the reset and replay after a crash still applies every
// frame newer than a page. Call it only when the log's frames are fully
// captured by the base file (after a checkpoint that flushed every live page);
// the durable watermark rises to the current LSN because that capture is
// durable.
func (w *Writer) Clear() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrWALClosed
	}

	if err := w.file.Truncate(0); err != nil {
		return fmt.Errorf("clear WAL: %w", err)
	}
	if err := storage.SyncFile(w.file); err != nil {
		return fmt.Errorf("sync cleared WAL: %w", err)
	}
	w.offset = 0
	w.durable = w.lsn
	return nil
}

// ClearIfAt clears the WAL only when no frames have been appended past
// expectedLSN, returning whether the clear ran. This lets an asynchronous
// checkpoint truncate a log it fully captured without dropping newer commits.
func (w *Writer) ClearIfAt(expectedLSN uint64) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return false, ErrWALClosed
	}
	if w.lsn != expectedLSN {
		return false, nil
	}
	if err := w.file.Truncate(0); err != nil {
		return false, fmt.Errorf("clear WAL: %w", err)
	}
	if err := storage.SyncFile(w.file); err != nil {
		return false, fmt.Errorf("sync cleared WAL: %w", err)
	}
	w.offset = 0
	w.durable = w.lsn
	return true, nil
}

// ContinueFrom seeds the writer's frame sequence from a known watermark and
// returns the resulting LSN. An empty or cleared log recovers LSN 0 at open,
// but the base file's page stamps and the checkpoint watermark are ahead of
// it; seeding from that watermark keeps new frames strictly newer than every
// page the base file carries. The durable watermark rises with it: frames up
// to the watermark were captured by the checkpoint that cleared the log. A
// watermark below the current LSN is ignored.
func (w *Writer) ContinueFrom(watermark uint64) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()

	if watermark > w.lsn {
		w.lsn = watermark
		w.durable = watermark
	}
	return w.lsn
}

// Sync flushes all buffered WAL writes to durable storage. Like
// ApplyCommitBarrier it runs the fsync without w.mu, so a concurrent commit can
// keep writing marks while the checkpoint flushes the log.
func (w *Writer) Sync() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return ErrWALClosed
	}
	target := w.lsn
	file := w.file
	w.inFlightSyncs.Add(1)
	w.mu.Unlock()
	defer w.inFlightSyncs.Done()

	if err := storage.SyncFile(file); err != nil {
		return fmt.Errorf("fsync WAL: %w", err)
	}

	w.mu.Lock()
	if target > w.durable {
		w.durable = target
	}
	w.mu.Unlock()
	return nil
}

// Close closes the underlying WAL file handle after waiting for any in-flight
// fsync operations to complete so the file descriptor is never closed under
// an active sync.
func (w *Writer) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	file := w.file
	w.mu.Unlock()

	w.inFlightSyncs.Wait()
	if err := file.Close(); err != nil {
		return fmt.Errorf("close WAL writer: %w", err)
	}
	return nil
}
