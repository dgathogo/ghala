package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	stdIO "io"
	"os"

	"ghala.dev/internal/page"
	"ghala.dev/internal/storage"
)

// Recovery performs two-pass crash recovery over a WAL buffer.
//
// Pass 1 (Analysis): Scans the WAL sequentially, verifying CRC32-IEEE checksums, and builds
// the set of Transaction IDs that contain a valid Commit Mark (FrameTypeCommitMark). If a corrupted or torn
// frame is encountered, reading stops and the WAL is truncated at that frame offset.
//
// Pass 2 (Redo): Replays Page Write (FrameTypePageWrite) frames only if their TxID was marked committed
// in Pass 1. A Page Write frame is skipped if its LSN <= the target page's embedded Page LSN
// (the page already has a newer state on disk). Uncommitted transactions lacking a Commit
// Mark are discarded (Crash Rollback).
type Recovery struct {
	committedTxIDs  []uint32
	committedSet    map[uint32]struct{}
	truncatedOffset int64
	frameCount      int
	maxLSN          uint64
	maxTxID         uint32
}

// AnalyzeWAL runs Pass 1 (Analysis) over the WAL buffer, returning the recovery state.
// Corruption is handled internally via truncation, so this never returns an error.
func AnalyzeWAL(buf []byte) *Recovery {
	r := &Recovery{
		committedTxIDs:  make([]uint32, 0, 8),
		committedSet:    make(map[uint32]struct{}, 8),
		truncatedOffset: -1,
	}

	offset := 0
	for offset+WALFrameHeaderSize <= len(buf) {
		var frame Frame
		if err := frame.Decode(buf[offset:]); err != nil {
			// Corrupted or torn frame: stop and truncate at this offset.
			r.truncatedOffset = int64(offset)
			return r
		}

		r.frameCount++
		if frame.LSN() > r.maxLSN {
			r.maxLSN = frame.LSN()
		}
		if frame.TxID() > r.maxTxID {
			r.maxTxID = frame.TxID()
		}
		if frame.IsCommitMark() {
			r.addCommitted(frame.TxID())
		}

		offset += frame.TotalSize()
	}

	// A trailing partial frame (fewer than a header) is a torn write; truncate there.
	if offset < len(buf) {
		r.truncatedOffset = int64(offset)
	}

	return r
}

// addCommitted adds a TxID to the committed set in O(1), avoiding duplicates.
func (r *Recovery) addCommitted(txID uint32) {
	if r.committedSet == nil {
		r.committedSet = make(map[uint32]struct{}, 8)
	}
	if _, exists := r.committedSet[txID]; exists {
		return
	}
	r.committedSet[txID] = struct{}{}
	r.committedTxIDs = append(r.committedTxIDs, txID)
}

// IsCommitted reports whether the given TxID contains a valid Commit Mark in O(1).
func (r *Recovery) IsCommitted(txID uint32) bool {
	_, ok := r.committedSet[txID]
	return ok
}

// CommittedTxIDs returns the set of committed transaction IDs.
func (r *Recovery) CommittedTxIDs() []uint32 {
	return r.committedTxIDs
}

// TruncatedOffset returns the byte offset where the WAL should be truncated, or -1 if clean.
func (r *Recovery) TruncatedOffset() int64 {
	return r.truncatedOffset
}

// FrameCount returns the number of valid frames scanned during Pass 1.
func (r *Recovery) FrameCount() int {
	return r.frameCount
}

// MaxLSN returns the highest valid frame sequence number (LSN) observed.
func (r *Recovery) MaxLSN() uint64 {
	return r.maxLSN
}

// MaxTxID returns the highest transaction ID observed in any frame. Recovery
// uses it to re-seed the engine's transaction ID watermark so IDs never
// collide across sessions.
func (r *Recovery) MaxTxID() uint32 {
	return r.maxTxID
}

// analyzeWALStream performs Pass 1 (Analysis) by streaming frames sequentially
// from f up to fileSize bytes using a fixed-size frame buffer instead of
// loading the entire WAL into memory.
func analyzeWALStream(f *os.File, fileSize int64) (*Recovery, error) {
	r := &Recovery{
		committedTxIDs:  make([]uint32, 0, 8),
		committedSet:    make(map[uint32]struct{}, 8),
		truncatedOffset: -1,
	}
	if fileSize <= 0 {
		return r, nil
	}

	frameBuf := make([]byte, MaxWALFrameSize)
	var offset int64
	for offset+WALFrameHeaderSize <= fileSize {
		n, err := f.ReadAt(frameBuf[:WALFrameHeaderSize], offset)
		if err != nil && !errors.Is(err, stdIO.EOF) {
			return nil, err
		}
		if n < WALFrameHeaderSize {
			r.truncatedOffset = offset
			return r, nil
		}

		payloadLen := int(binary.LittleEndian.Uint16(frameBuf[18:20]))
		if payloadLen > page.PageSize || offset+int64(WALFrameHeaderSize+payloadLen) > fileSize {
			r.truncatedOffset = offset
			return r, nil
		}
		if payloadLen > 0 {
			pn, perr := f.ReadAt(frameBuf[WALFrameHeaderSize:WALFrameHeaderSize+payloadLen], offset+WALFrameHeaderSize)
			if perr != nil && !errors.Is(perr, stdIO.EOF) {
				return nil, perr
			}
			if pn < payloadLen {
				r.truncatedOffset = offset
				return r, nil
			}
		}

		var frame Frame
		if frame.Decode(frameBuf[:WALFrameHeaderSize+payloadLen]) != nil {
			r.truncatedOffset = offset
			break
		}

		r.frameCount++
		if frame.LSN() > r.maxLSN {
			r.maxLSN = frame.LSN()
		}
		if frame.TxID() > r.maxTxID {
			r.maxTxID = frame.TxID()
		}
		if frame.IsCommitMark() {
			r.addCommitted(frame.TxID())
		}

		offset += int64(frame.TotalSize())
	}

	if r.truncatedOffset == -1 && offset < fileSize {
		r.truncatedOffset = offset
	}
	return r, nil
}

// RecoverWALFile inspects a WAL file on disk by streaming frames, verifies
// checksums, truncates any torn or corrupted trailing data, and returns the
// recovery analysis.
func RecoverWALFile(path string) (*Recovery, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Recovery{truncatedOffset: -1}, nil
		}
		return nil, fmt.Errorf("open WAL file: %w", err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat WAL file: %w", err)
	}

	rec, err := analyzeWALStream(f, fi.Size())
	if err != nil {
		return nil, fmt.Errorf("read WAL file: %w", err)
	}
	if rec.TruncatedOffset() != -1 {
		if err := f.Truncate(rec.TruncatedOffset()); err != nil {
			return nil, fmt.Errorf("truncate WAL file: %w", err)
		}
		if err := storage.SyncFile(f); err != nil {
			return nil, fmt.Errorf("sync truncated WAL: %w", err)
		}
	}

	return rec, nil
}

// AnalyzeWALFileReadOnly inspects a WAL file on disk without modifying or
// truncating it. Missing WAL files return an empty Recovery.
func AnalyzeWALFileReadOnly(path string) (*Recovery, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Recovery{truncatedOffset: -1}, nil
		}
		return nil, fmt.Errorf("open WAL file read-only: %w", err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat WAL file: %w", err)
	}

	rec, err := analyzeWALStream(f, fi.Size())
	if err != nil {
		return nil, fmt.Errorf("read WAL file: %w", err)
	}
	return rec, nil
}

// ShouldReplay determines whether a frame should be replayed during Pass 2 (Redo).
//
// A frame is replayed only if its TxID was committed in Pass 1, and only Page Write frames
// are replayable: they are redone when the frame LSN is strictly greater than the target
// page's embedded Page LSN (avoiding replay over newer disk state).
func (r *Recovery) ShouldReplay(frame *Frame, pageLSN uint64) bool {
	if !r.IsCommitted(frame.TxID()) {
		return false
	}
	return frame.IsPageWrite() && frame.LSN() > pageLSN
}

// Redo executes Pass 2 (Redo) using this recovery analysis, replaying committed
// Page Write frames into storage. A frame is skipped if its LSN <= target page's
// embedded Page LSN. Replay stops on torn or corrupted frames. Returns the count
// of replayed pages.
func (r *Recovery) Redo(walBuf []byte, io storage.IO) (int, error) {
	if len(walBuf) < WALFrameHeaderSize || io == nil {
		return 0, nil
	}

	replayedCount := 0
	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	offset := 0
	for offset+WALFrameHeaderSize <= len(walBuf) {
		var frame Frame
		if err := frame.Decode(walBuf[offset:]); err != nil {
			break // torn or corrupted frame stops replay
		}

		if frame.IsPageWrite() && r.IsCommitted(frame.TxID()) {
			pageID := frame.PageID()
			if pageID == 0 || pageID == InvalidPageIDMarker || int(frame.PayloadLength()) != page.PageSize {
				// Page 0 (Header0) is never WAL-framed, and a PageWrite frame
				// must carry a full page image; stop replay cleanly on corrupt frames.
				break
			}
			diskLSN, rerr := readVerifiedDiskLSN(io, pageID, buf[:])
			if rerr != nil {
				return replayedCount, rerr
			}

			if r.ShouldReplay(&frame, diskLSN) {
				payloadStart := offset + WALFrameHeaderSize
				payloadEnd := payloadStart + int(frame.PayloadLength())
				if payloadEnd <= len(walBuf) {
					img, werr := prepareReplayImage(buf[:page.PageSize], walBuf[payloadStart:payloadEnd], frame.LSN())
					if werr != nil {
						return replayedCount, werr
					}
					if err := io.WritePage(pageID, img); err != nil {
						return replayedCount, err
					}
					replayedCount++
				}
			}
		}

		offset += frame.TotalSize()
	}

	if replayedCount > 0 {
		if err := io.Sync(); err != nil {
			return replayedCount, err
		}
	}
	return replayedCount, nil
}

// RedoFile streams Pass 2 (Redo) directly from path without reading the whole
// WAL file into memory.
func (r *Recovery) RedoFile(path string, io storage.IO) (int, error) {
	if io == nil {
		return 0, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	fileSize := fi.Size()
	if fileSize < WALFrameHeaderSize {
		return 0, nil
	}

	replayedCount := 0
	buf := page.GetBuffer()
	defer page.PutBuffer(buf)
	frameBuf := make([]byte, MaxWALFrameSize)

	var offset int64
	for offset+WALFrameHeaderSize <= fileSize {
		n, rerr := f.ReadAt(frameBuf[:WALFrameHeaderSize], offset)
		if rerr != nil && !errors.Is(rerr, stdIO.EOF) {
			return replayedCount, rerr
		}
		if n < WALFrameHeaderSize {
			break
		}
		payloadLen := int(binary.LittleEndian.Uint16(frameBuf[18:20]))
		if payloadLen > page.PageSize || offset+int64(WALFrameHeaderSize+payloadLen) > fileSize {
			break
		}
		if payloadLen > 0 {
			pn, perr := f.ReadAt(frameBuf[WALFrameHeaderSize:WALFrameHeaderSize+payloadLen], offset+WALFrameHeaderSize)
			if perr != nil && !errors.Is(perr, stdIO.EOF) {
				return replayedCount, perr
			}
			if pn < payloadLen {
				break
			}
		}

		var frame Frame
		if err := frame.Decode(frameBuf[:WALFrameHeaderSize+payloadLen]); err != nil {
			break
		}

		if frame.IsPageWrite() && r.IsCommitted(frame.TxID()) {
			pageID := frame.PageID()
			if pageID == 0 || pageID == InvalidPageIDMarker || payloadLen != page.PageSize {
				break
			}
			diskLSN, rerr := readVerifiedDiskLSN(io, pageID, buf[:])
			if rerr != nil {
				return replayedCount, rerr
			}

			if r.ShouldReplay(&frame, diskLSN) {
				img, werr := prepareReplayImage(
					buf[:page.PageSize],
					frameBuf[WALFrameHeaderSize:WALFrameHeaderSize+payloadLen],
					frame.LSN(),
				)
				if werr != nil {
					return replayedCount, werr
				}
				if err := io.WritePage(pageID, img); err != nil {
					return replayedCount, err
				}
				replayedCount++
			}
		}

		offset += int64(frame.TotalSize())
	}

	if replayedCount > 0 {
		if err := io.Sync(); err != nil {
			return replayedCount, err
		}
	}
	return replayedCount, nil
}

// readVerifiedDiskLSN returns the embedded PageLSN of an on-disk page when the
// page exists and passes layout and CRC32 validation; corrupt or missing pages
// report LSN 0 so durable WAL frames heal them during redo.
func readVerifiedDiskLSN(io storage.IO, pageID page.ID, buf []byte) (uint64, error) {
	err := io.ReadPage(pageID, buf)
	if errors.Is(err, storage.ErrShortRead) || errors.Is(err, stdIO.EOF) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	curSP, wrapErr := page.WrapSlottedPageValue(buf)
	if wrapErr != nil || curSP.VerifyChecksum() != nil {
		return 0, nil //nolint:nilerr // corrupt/torn on-disk page reports LSN 0 so durable WAL redo heals it
	}
	return curSP.PageLSN(), nil
}

// prepareReplayImage verifies the WAL frame's slotted-page checksum (if valid
// slotted layout), copies payload into dst, stamps the frame's replay-barrier
// LSN and CRC32 onto dst, and returns dst for writing to base storage.
func prepareReplayImage(dst, payload []byte, frameLSN uint64) ([]byte, error) {
	if sp, wrapErr := page.WrapSlottedPageValue(payload); wrapErr == nil {
		if err := sp.VerifyChecksum(); err != nil {
			return nil, err
		}
	}
	copy(dst, payload)
	if sp, wrapErr := page.WrapSlottedPageValue(dst); wrapErr == nil {
		sp.SetPageLSN(frameLSN)
		sp.StampChecksum()
	}
	return dst, nil
}

// ReplayFile streams Pass 1 (Analysis) and Pass 2 (Redo) over a WAL file on disk.
func ReplayFile(path string, io storage.IO) (int, error) {
	if io == nil {
		return 0, nil
	}
	rec, err := RecoverWALFile(path)
	if err != nil {
		return 0, err
	}
	if rec.FrameCount() == 0 {
		return 0, nil
	}
	return rec.RedoFile(path, io)
}

// Replay executes Pass 1 (Analysis) and Pass 2 (Redo) over a WAL buffer,
// replaying committed Page Write frames into storage. Uncommitted transactions
// lacking a Commit Mark are discarded. Replay is skipped if the target page
// already has an embedded Page LSN >= frame LSN. Returns the count of replayed pages.
func Replay(walBuf []byte, io storage.IO) (int, error) {
	if len(walBuf) < WALFrameHeaderSize || io == nil {
		return 0, nil
	}
	rec := AnalyzeWAL(walBuf)
	return rec.Redo(walBuf, io)
}
