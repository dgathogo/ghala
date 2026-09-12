package page

// IndexRecovery holds the outcome of replaying index changes from the WAL during startup.
type IndexRecovery struct {
	replayedCount int
}

// ReplayedCount returns the number of index changes replayed into the B+Tree.
func (r *IndexRecovery) ReplayedCount() int {
	return r.replayedCount
}

// ReplayIndexChanges replays committed index change frames (Type 5) from a WAL buffer into the
// target B+Tree during startup recovery (SPEC.md Section 4). Uncommitted transactions lacking a
// Commit Mark are discarded. Returns the recovery result.
func ReplayIndexChanges(buf []byte, tree *BTreePage) (*IndexRecovery, error) {
	rec := AnalyzeWAL(buf)
	result := &IndexRecovery{replayedCount: 0}

	offset := 0
	for offset+WALFrameHeaderSize <= len(buf) {
		var frame WALFrame
		if err := frame.Decode(buf[offset:]); err != nil {
			break // corrupted/torn frame: stop replay
		}

		if frame.IsIndexChange() && rec.ShouldReplay(&frame, 0) {
			payload := buf[offset+WALFrameHeaderSize : offset+WALFrameHeaderSize+int(frame.PayloadLength())]
			var ic IndexChange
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

	//nolint:nilerr // corrupted/torn frames stop replay (truncation), not an error
	return result, nil
}
