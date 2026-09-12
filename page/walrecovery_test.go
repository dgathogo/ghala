package page

import (
	"testing"
)

// buildWALBuffer appends the given (frame, payload) pairs into a single WAL buffer.
func buildWALBuffer(frames []struct {
	frame   *WALFrame
	payload []byte
},
) []byte {
	total := 0
	for _, f := range frames {
		total += f.frame.TotalSize()
	}
	buf := make([]byte, total)
	offset := 0
	for _, f := range frames {
		_ = f.frame.Encode(buf[offset:], f.payload)
		offset += f.frame.TotalSize()
	}
	return buf
}

// recoveryWithCommittedTxID builds a WAL containing a single Commit Mark for txID and
// returns the recovery state with that TxID committed.
func recoveryWithCommittedTxID(txID uint32) *WALRecovery {
	frame := NewWALFrame(1, txID, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	buf := make([]byte, WALFrameHeaderSize)
	_ = frame.Encode(buf, nil)
	return AnalyzeWAL(buf)
}

func TestWALRecovery_EmptyWAL(t *testing.T) {
	rec := AnalyzeWAL(make([]byte, 0))
	if rec.FrameCount() != 0 {
		t.Errorf("frame count = %d, expected 0", rec.FrameCount())
	}
	if rec.TruncatedOffset() != -1 {
		t.Errorf("truncated offset = %d, expected -1", rec.TruncatedOffset())
	}
	if rec.IsCommitted(1) {
		t.Error("no TxID should be committed in empty WAL")
	}
}

func TestWALRecovery_CommittedTxIDSet(t *testing.T) {
	// Tx 10: page write + commit -> committed
	// Tx 20: page write + abort -> not committed
	// Tx 30: page write only (crash, no commit) -> not committed
	frames := []struct {
		frame   *WALFrame
		payload []byte
	}{
		{frame: NewWALFrame(1, 10, 1, FrameTypePageWrite, 4), payload: []byte("abcd")},
		{frame: NewWALFrame(2, 10, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
		{frame: NewWALFrame(3, 20, 2, FrameTypePageWrite, 4), payload: []byte("efgh")},
		{frame: NewWALFrame(4, 20, InvalidPageIDMarker, FrameTypeAbortMark, 0), payload: nil},
		{frame: NewWALFrame(5, 30, 3, FrameTypePageWrite, 4), payload: []byte("ijkl")},
	}

	buf := buildWALBuffer(frames)
	rec := AnalyzeWAL(buf)

	if rec.FrameCount() != 5 {
		t.Errorf("frame count = %d, expected 5", rec.FrameCount())
	}
	if !rec.IsCommitted(10) {
		t.Error("Tx 10 should be committed")
	}
	if rec.IsCommitted(20) {
		t.Error("Tx 20 (aborted) should NOT be committed")
	}
	if rec.IsCommitted(30) {
		t.Error("Tx 30 (no commit mark) should NOT be committed")
	}
	if rec.TruncatedOffset() != -1 {
		t.Errorf("truncated offset = %d, expected -1", rec.TruncatedOffset())
	}
}

func TestWALRecovery_TruncateAtCorruptedFrame(t *testing.T) {
	frames := []struct {
		frame   *WALFrame
		payload []byte
	}{
		{frame: NewWALFrame(1, 10, 1, FrameTypePageWrite, 4), payload: []byte("abcd")},
		{frame: NewWALFrame(2, 10, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
		{frame: NewWALFrame(3, 20, 2, FrameTypePageWrite, 4), payload: []byte("efgh")},
	}

	buf := buildWALBuffer(frames)

	// Corrupt a byte in the third frame's payload (checksum mismatch)
	corruptOffset := 2*WALFrameHeaderSize + 4 // start of frame 3's payload
	buf[corruptOffset] ^= 0xFF

	rec := AnalyzeWAL(buf)

	// Frames 1-2 scanned, frame 3 corrupted -> truncate at frame 3's offset
	if rec.FrameCount() != 2 {
		t.Errorf("frame count = %d, expected 2", rec.FrameCount())
	}
	if rec.TruncatedOffset() != int64(2*WALFrameHeaderSize+4) {
		t.Errorf("truncated offset = %d, expected %d", rec.TruncatedOffset(), 2*WALFrameHeaderSize+4)
	}
	if !rec.IsCommitted(10) {
		t.Error("Tx 10 before corruption should be committed")
	}
}

func TestWALRecovery_ShouldReplayPageWrite(t *testing.T) {
	// Committed page write with LSN > page LSN -> replay
	committed := NewWALFrame(100, 10, 5, FrameTypePageWrite, 0)
	rec := recoveryWithCommittedTxID(10)

	if !rec.ShouldReplay(committed, 50) {
		t.Error("committed page write with LSN 100 > page LSN 50 should replay")
	}

	// Committed page write with LSN <= page LSN -> skip (newer state on disk)
	if rec.ShouldReplay(committed, 100) {
		t.Error("page write with LSN == page LSN should be skipped")
	}
	if rec.ShouldReplay(committed, 200) {
		t.Error("page write with LSN < page LSN should be skipped")
	}
}

func TestWALRecovery_ShouldReplayUncommitted(t *testing.T) {
	// Uncommitted page write -> discard (crash rollback)
	uncommitted := NewWALFrame(100, 99, 5, FrameTypePageWrite, 0)
	rec := recoveryWithCommittedTxID(10)

	if rec.ShouldReplay(uncommitted, 0) {
		t.Error("uncommitted page write should not replay")
	}
}

func TestWALRecovery_ShouldReplayIndexChange(t *testing.T) {
	// Committed index change frame -> replay (no page LSN check)
	indexChange := NewWALFrame(100, 10, InvalidPageIDMarker, FrameTypeIndexChange, 0)
	rec := recoveryWithCommittedTxID(10)

	if !rec.ShouldReplay(indexChange, 0) {
		t.Error("committed index change frame should replay")
	}

	// Uncommitted index change -> discard
	uncommittedIndex := NewWALFrame(101, 99, InvalidPageIDMarker, FrameTypeIndexChange, 0)
	if rec.ShouldReplay(uncommittedIndex, 0) {
		t.Error("uncommitted index change should not replay")
	}
}

func TestWALRecovery_ShouldReplayNonDataFrame(t *testing.T) {
	// Commit/Abort marks are never replayed as data
	commitMark := NewWALFrame(100, 10, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	rec := recoveryWithCommittedTxID(10)

	if rec.ShouldReplay(commitMark, 0) {
		t.Error("commit mark should not be replayed as data")
	}
}

func TestWALRecovery_TornPayloadDoesNotPanic(t *testing.T) {
	// A PageWrite frame claiming PageSize (8192) bytes payload, but truncated
	// mid-payload with cap == len so slicing out of bounds panics.
	frame := NewWALFrame(1, 10, 1, FrameTypePageWrite, PageSize)
	full := make([]byte, frame.TotalSize())
	_ = frame.Encode(full, make([]byte, PageSize))

	torn := make([]byte, WALFrameHeaderSize+10)
	copy(torn, full)

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("AnalyzeWAL panicked on torn payload: %v", r)
		}
	}()

	rec := AnalyzeWAL(torn)
	if rec.FrameCount() != 0 {
		t.Errorf("frame count = %d, expected 0 for torn payload", rec.FrameCount())
	}
	if rec.TruncatedOffset() != 0 {
		t.Errorf("truncated offset = %d, expected 0", rec.TruncatedOffset())
	}
}
