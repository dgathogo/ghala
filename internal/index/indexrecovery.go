package index

import (
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Recovery holds the outcome of replaying index changes from the WAL during startup.
type Recovery struct {
	replayedCount int
}

// ReplayedCount returns the number of index changes replayed into the B+Tree.
func (r *Recovery) ReplayedCount() int {
	return r.replayedCount
}

// ReplayIndexChanges replays committed index change frames (Type 5) from a WAL buffer into the
// target B+Tree during startup recovery. Uncommitted transactions lacking a
// Commit Mark are discarded. Returns the recovery result.
func ReplayIndexChanges(buf []byte, tree *page.BTreePage) (*Recovery, error) {
	rec := wal.AnalyzeWAL(buf)
	result := &Recovery{replayedCount: 0}

	offset := 0
	for offset+wal.WALFrameHeaderSize <= len(buf) {
		var frame wal.Frame
		if err := frame.Decode(buf[offset:]); err != nil {
			break // corrupted/torn frame: stop replay
		}

		if frame.IsIndexChange() && rec.ShouldReplay(&frame, 0) {
			payload := buf[offset+wal.WALFrameHeaderSize : offset+wal.WALFrameHeaderSize+int(frame.PayloadLength())]
			var ic Change
			if err := ic.Decode(payload); err != nil {
				return nil, err
			}

			if ic.Op == IndexOpInsert {
				if _, err := tree.InsertLeaf(ic.Key, ic.RowID); err != nil {
					return nil, err
				}
			} else {
				if err := tree.DeleteLeaf(ic.Key); err != nil {
					return nil, err
				}
			}
			result.replayedCount++
		}

		offset += frame.TotalSize()
	}

	//nolint:nilerr // torn or corrupted frame at EOF terminates replay cleanly during crash recovery
	return result, nil
}
