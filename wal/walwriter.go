package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"sync"

	"zenithdb/page"
)

// ErrWALClosed indicates an operation was attempted on a closed WAL writer.
var ErrWALClosed = errors.New("WAL writer is closed")

// Writer appends WAL frames to a companion `<dbname>.wal` file and enforces the
// durability guarantee: a transaction is committed if and only if a Commit Mark (Type 3)
// frame is written and flushed with fsync (SPEC.md Section 5).
type Writer struct {
	mu     sync.Mutex
	file   *os.File
	lsn    uint32
	offset int64
	closed bool
}

// OpenWriter opens or creates a WAL file for append-only frame writes.
func OpenWriter(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open WAL writer: %w", err)
	}
	return &Writer{
		file: f,
	}, nil
}

// LSN returns the current frame sequence number (number of frames appended).
func (w *Writer) LSN() uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lsn
}

// Offset returns the current write offset in bytes.
func (w *Writer) Offset() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.offset
}

// AppendFrame writes a WAL frame (header + payload) to the end of the WAL file and
// returns the assigned LSN. The caller must hold no locks.
func (w *Writer) AppendFrame(frame *Frame, payload []byte) (uint32, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, ErrWALClosed
	}

	w.lsn++
	frame.lsn = w.lsn

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	if err := frame.Encode(buf[:], payload); err != nil {
		return 0, fmt.Errorf("encode WAL frame: %w", err)
	}

	total := frame.TotalSize()
	n, err := w.file.WriteAt(buf[:total], w.offset)
	if err != nil {
		return 0, fmt.Errorf("write WAL frame: %w", err)
	}
	if n < total {
		return 0, fmt.Errorf("short WAL write: %d of %d bytes", n, total)
	}

	w.offset += int64(total)
	return w.lsn, nil
}

// encodeMarkerFrame writes a zero-payload marker frame (Commit/Abort) header into buf and
// computes its CRC32-IEEE checksum. The caller must hold w.mu.
func encodeMarkerFrame(buf []byte, lsn, txID uint32, frameType uint16) {
	binary.LittleEndian.PutUint32(buf[0:4], lsn)
	binary.LittleEndian.PutUint32(buf[4:8], txID)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(InvalidPageIDMarker))
	binary.LittleEndian.PutUint16(buf[12:14], frameType)
	binary.LittleEndian.PutUint16(buf[14:16], 0) // payload length
	binary.LittleEndian.PutUint32(buf[16:20], 0) // CRC zeroed during calculation
	binary.LittleEndian.PutUint32(buf[20:24], 0) // reserved

	crc := crc32.ChecksumIEEE(buf[0:16])
	crc = crc32.Update(crc, crc32.IEEETable, zeroCRCBytes[:])
	crc = crc32.Update(crc, crc32.IEEETable, buf[20:24])
	binary.LittleEndian.PutUint32(buf[16:20], crc)
}

// Commit writes a Commit Mark (Type 3) frame for the given transaction and fsyncs the
// WAL file to make the commit durable.
func (w *Writer) Commit(txID uint32) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrWALClosed
	}

	w.lsn++

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	encodeMarkerFrame(buf[:], w.lsn, txID, FrameTypeCommitMark)

	n, err := w.file.WriteAt(buf[:WALFrameHeaderSize], w.offset)
	if err != nil {
		return fmt.Errorf("write commit mark: %w", err)
	}
	if n < WALFrameHeaderSize {
		return fmt.Errorf("short commit mark write: %d of %d bytes", n, WALFrameHeaderSize)
	}

	w.offset += int64(WALFrameHeaderSize)

	// fsync makes the commit durable
	if err := w.file.Sync(); err != nil {
		return fmt.Errorf("fsync WAL on commit: %w", err)
	}

	return nil
}

// Abort writes an Abort Mark (Type 4) frame for the given transaction.
func (w *Writer) Abort(txID uint32) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrWALClosed
	}

	w.lsn++

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	encodeMarkerFrame(buf[:], w.lsn, txID, FrameTypeAbortMark)

	n, err := w.file.WriteAt(buf[:WALFrameHeaderSize], w.offset)
	if err != nil {
		return fmt.Errorf("write abort mark: %w", err)
	}
	if n < WALFrameHeaderSize {
		return fmt.Errorf("short abort mark write: %d of %d bytes", n, WALFrameHeaderSize)
	}

	w.offset += int64(WALFrameHeaderSize)
	return nil
}

// Sync flushes all buffered WAL writes to durable storage.
func (w *Writer) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return ErrWALClosed
	}

	if err := w.file.Sync(); err != nil {
		return fmt.Errorf("fsync WAL: %w", err)
	}
	return nil
}

// Close closes the underlying WAL file handle.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}

	w.closed = true
	if err := w.file.Close(); err != nil {
		return fmt.Errorf("close WAL writer: %w", err)
	}
	return nil
}
