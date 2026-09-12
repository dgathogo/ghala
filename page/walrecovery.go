package page

// WALRecovery performs two-pass crash recovery over a WAL buffer (SPEC.md Section 5).
//
// Pass 1 (Analysis): Scans the WAL sequentially, verifying CRC32-IEEE checksums, and builds
// the set of Transaction IDs that contain a valid Commit Mark (Type 3). If a corrupted or torn
// frame is encountered, reading stops and the WAL is truncated at that frame offset.
//
// Pass 2 (Redo): Replays Page Write (Type 1) and Index Queue Change (Type 5) frames only if
// their TxID was marked committed in Pass 1. A Page Write frame is skipped if its LSN <= the
// target page's embedded Page LSN (the page already has a newer state on disk). Uncommitted
// transactions lacking a Commit Mark are discarded (Crash Rollback).
type WALRecovery struct {
	committedTxIDs  []uint32
	truncatedOffset int64
	frameCount      int
}

// AnalyzeWAL runs Pass 1 (Analysis) over the WAL buffer, returning the recovery state.
// Corruption is handled internally via truncation, so this never returns an error.
func AnalyzeWAL(buf []byte) *WALRecovery {
	r := &WALRecovery{
		committedTxIDs:  make([]uint32, 0, 8),
		truncatedOffset: -1,
	}

	offset := 0
	for offset+WALFrameHeaderSize <= len(buf) {
		var frame WALFrame
		if err := frame.Decode(buf[offset:]); err != nil {
			// Corrupted or torn frame: stop and truncate at this offset.
			r.truncatedOffset = int64(offset)
			return r
		}

		r.frameCount++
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

// addCommitted adds a TxID to the committed set, avoiding duplicates.
func (r *WALRecovery) addCommitted(txID uint32) {
	for _, id := range r.committedTxIDs {
		if id == txID {
			return
		}
	}
	r.committedTxIDs = append(r.committedTxIDs, txID)
}

// IsCommitted reports whether the given TxID contains a valid Commit Mark.
func (r *WALRecovery) IsCommitted(txID uint32) bool {
	for _, id := range r.committedTxIDs {
		if id == txID {
			return true
		}
	}
	return false
}

// CommittedTxIDs returns the set of committed transaction IDs.
func (r *WALRecovery) CommittedTxIDs() []uint32 {
	return r.committedTxIDs
}

// TruncatedOffset returns the byte offset where the WAL should be truncated, or -1 if clean.
func (r *WALRecovery) TruncatedOffset() int64 {
	return r.truncatedOffset
}

// FrameCount returns the number of valid frames scanned during Pass 1.
func (r *WALRecovery) FrameCount() int {
	return r.frameCount
}

// ShouldReplay determines whether a frame should be replayed during Pass 2 (Redo).
//
// A frame is replayed only if its TxID was committed in Pass 1. Page Write frames are replayed
// only when the frame LSN is strictly greater than the target page's embedded Page LSN
// (avoiding replay over newer disk state). Index Queue Change frames are replayed if committed.
func (r *WALRecovery) ShouldReplay(frame *WALFrame, pageLSN uint32) bool {
	if !r.IsCommitted(frame.TxID()) {
		return false
	}
	if frame.IsPageWrite() {
		return frame.LSN() > pageLSN
	}
	if frame.IsIndexChange() {
		return true
	}
	return false
}
