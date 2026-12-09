package pager

import (
	"errors"
	"sync"
	"testing"

	"ghala.dev/internal/page"
)

func TestWALIndexBasicAndSnapshots(t *testing.T) {
	baseMeta := page.SuperblockMeta{
		MetaSeq:       1,
		CheckpointLSN: 10,
		WALGeneration: 1,
		TotalPages:    5,
	}
	idx := NewWALIndex(10, baseMeta)
	if idx.BaseCheckpointLSN() != 10 {
		t.Fatalf("BaseCheckpointLSN = %d, want 10", idx.BaseCheckpointLSN())
	}
	if idx.BaseMeta() != baseMeta {
		t.Fatalf("BaseMeta = %+v, want %+v", idx.BaseMeta(), baseMeta)
	}
	lsn, meta := idx.LatestSnapshot()
	if lsn != 10 || meta != baseMeta {
		t.Fatalf("LatestSnapshot = (%d, %+v), want (10, %+v)", lsn, meta, baseMeta)
	}
	if got := idx.MetaAt(10); got != baseMeta {
		t.Fatalf("MetaAt(10) = %+v, want %+v", got, baseMeta)
	}
	if got := idx.LatestLSN(1); got != 0 {
		t.Fatalf("LatestLSN(1) = %d, want 0", got)
	}

	// Commit 1 at LSN 13 with frame LSN 11 (Page 1, deduplicated over LSN 11->12) and Page 0 (ignored in pageVersions).
	meta1 := baseMeta
	meta1.TotalPages = 6
	meta1.SchemaEpoch = 1
	err := idx.AppendCommittedTx(13, meta1, []WALPageVersion{
		{PageID: page.SuperblockPageID, LSN: 10, WALOffset: 8192},
		{PageID: 1, LSN: 11, WALOffset: 16432},
		{PageID: 1, LSN: 12, WALOffset: 24672},
	})
	if err != nil {
		t.Fatalf("AppendCommittedTx(13) failed: %v", err)
	}

	// Snapshot 12 is strictly before commitLSN 13: must NOT see Page 1 or meta1.
	if _, _, ok := idx.Lookup(1, 12); ok {
		t.Fatalf("Lookup(1, 12) unexpectedly visible before commitLSN 13")
	}
	if got := idx.MetaAt(12); got != baseMeta {
		t.Fatalf("MetaAt(12) = %+v, want baseMeta %+v", got, baseMeta)
	}

	// Snapshot 13 sees deduplicated highest frame LSN 12 for Page 1 and meta1.
	gotLSN, gotOff, ok := idx.Lookup(1, 13)
	if !ok || gotLSN != 12 || gotOff != 24672 {
		t.Fatalf("Lookup(1, 13) = (%d, %d, %v), want (12, 24672, true)", gotLSN, gotOff, ok)
	}
	if got := idx.LatestLSN(1); got != 12 {
		t.Fatalf("LatestLSN(1) = %d, want 12", got)
	}
	if got := idx.MetaAt(13); got != meta1 {
		t.Fatalf("MetaAt(13) = %+v, want %+v", got, meta1)
	}
	if _, _, ok := idx.Lookup(page.SuperblockPageID, 13); ok {
		t.Fatalf("Page 0 should never be indexed in pageVersions")
	}

	// Commit 2 at LSN 20 updates Page 1 (LSN 18) and Page 5 (LSN 19).
	meta2 := meta1
	meta2.TotalPages = 8
	meta2.SchemaEpoch = 2
	err = idx.AppendCommittedTx(20, meta2, []WALPageVersion{
		{PageID: 1, LSN: 18, WALOffset: 32912},
		{PageID: 5, LSN: 19, WALOffset: 41152},
	})
	if err != nil {
		t.Fatalf("AppendCommittedTx(20) failed: %v", err)
	}

	// Non-monotonic commitLSN must be rejected.
	err = idx.AppendCommittedTx(20, meta2, nil)
	if !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("non-monotonic AppendCommittedTx err = %v, want ErrCorruptWAL", err)
	}
	err = idx.AppendCommittedTx(19, meta2, nil)
	if !errors.Is(err, ErrCorruptWAL) {
		t.Fatalf("regressing AppendCommittedTx err = %v, want ErrCorruptWAL", err)
	}

	// Reader at snapshot 13 still sees LSN 12 for Page 1 and misses Page 5.
	gotLSN, gotOff, ok = idx.Lookup(1, 13)
	if !ok || gotLSN != 12 || gotOff != 24672 {
		t.Fatalf("Lookup(1, 13) after commit 2 = (%d, %d, %v), want (12, 24672, true)", gotLSN, gotOff, ok)
	}
	if _, _, ok := idx.Lookup(5, 19); ok {
		t.Fatalf("Lookup(5, 19) should miss before commitLSN 20")
	}

	// Reader at snapshot 25 sees commit 2 versions and meta2.
	gotLSN, gotOff, ok = idx.Lookup(1, 25)
	if !ok || gotLSN != 18 || gotOff != 32912 {
		t.Fatalf("Lookup(1, 25) = (%d, %d, %v), want (18, 32912, true)", gotLSN, gotOff, ok)
	}
	gotLSN, gotOff, ok = idx.Lookup(5, 25)
	if !ok || gotLSN != 19 || gotOff != 41152 {
		t.Fatalf("Lookup(5, 25) = (%d, %d, %v), want (19, 41152, true)", gotLSN, gotOff, ok)
	}
	if got := idx.LatestLSN(1); got != 18 {
		t.Fatalf("LatestLSN(1) = %d, want 18", got)
	}
	if got := idx.MetaAt(19); got != meta1 {
		t.Fatalf("MetaAt(19) = %+v, want meta1 %+v", got, meta1)
	}
	if got := idx.MetaAt(25); got != meta2 {
		t.Fatalf("MetaAt(25) = %+v, want meta2 %+v", got, meta2)
	}
	snapLSN, snapMeta := idx.LatestSnapshot()
	if snapLSN != 20 || snapMeta != meta2 {
		t.Fatalf("LatestSnapshot = (%d, %+v), want (20, %+v)", snapLSN, snapMeta, meta2)
	}

	if err := idx.AppendCommittedTx(^uint64(0), meta2, nil); !errors.Is(err, ErrCounterExhausted) {
		t.Fatalf("MaxUint64 commitLSN err = %v, want ErrCounterExhausted", err)
	}
}

func TestWALIndexConcurrentReadersAndWriterRace(t *testing.T) {
	baseMeta := page.SuperblockMeta{MetaSeq: 1, CheckpointLSN: 0, WALGeneration: 1, TotalPages: 16}
	idx := NewWALIndex(0, baseMeta)
	var mu sync.RWMutex

	const numCommits = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for c := 1; c <= numCommits; c++ {
			commitLSN := uint64(c * 4)
			frameLSN := commitLSN - 1
			meta := baseMeta
			meta.TotalPages = uint32(16 + c)
			pid := page.ID((c % 8) + 1)
			mu.Lock()
			err := idx.AppendCommittedTx(commitLSN, meta, []WALPageVersion{
				{PageID: pid, LSN: frameLSN, WALOffset: int64(8192 + c*8240)},
			})
			mu.Unlock()
			if err != nil {
				t.Errorf("AppendCommittedTx(%d) failed: %v", commitLSN, err)
				return
			}
		}
	})

	for range 6 {
		wg.Go(func() {
			for range 400 {
				mu.RLock()
				snapLSN, snapMeta := idx.LatestSnapshot()
				gotMeta := idx.MetaAt(snapLSN)
				if gotMeta != snapMeta {
					mu.RUnlock()
					t.Errorf("MetaAt(%d) = %+v != LatestSnapshot meta %+v", snapLSN, gotMeta, snapMeta)
					return
				}
				for pid := page.ID(1); pid <= 8; pid++ {
					lsn, _, ok := idx.Lookup(pid, snapLSN)
					latest := idx.LatestLSN(pid)
					if ok && lsn > latest {
						mu.RUnlock()
						t.Errorf("Lookup lsn %d > LatestLSN %d", lsn, latest)
						return
					}
				}
				mu.RUnlock()
			}
		})
	}
	wg.Wait()
}
