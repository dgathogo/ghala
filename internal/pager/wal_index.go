package pager

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"sync/atomic"

	"ghala.dev/internal/page"
)

const (
	walBucketCount = 1024
	walBucketMask  = walBucketCount - 1
)

// WALPageVersion records one committed WAL page frame location for WALIndex publication.
type WALPageVersion struct {
	PageID    page.ID
	LSN       uint64
	WALOffset int64
}

type walVersion struct {
	commitLSN uint64
	lsn       uint64
	walOffset int64
}

type walCommit struct {
	commitLSN uint64
	meta      page.SuperblockMeta
}

type walBucketEntry struct {
	pageID   page.ID
	versions []walVersion
}

type walBucket struct {
	entries []walBucketEntry
}

// WALIndex tracks committed MVCC page versions and superblock snapshots in memory.
// Callers must serialize mutations and coordinate concurrent reads with an external RWMutex (stateMu)
// or via the wait-free atomic snapshot methods.
type WALIndex struct {
	baseCheckpointLSN   uint64
	baseMeta            page.SuperblockMeta
	latestCommittedLSN  uint64
	latestMeta          page.SuperblockMeta
	commits             []walCommit
	buckets             [walBucketCount]atomic.Pointer[walBucket]
	uncheckpointedPages uint64
	baseCkptAtomic      atomic.Uint64
	unckptAtomic        atomic.Uint64
}

// NewWALIndex constructs a WALIndex anchored at baseCheckpointLSN and baseMeta.
func NewWALIndex(baseCheckpointLSN uint64, baseMeta page.SuperblockMeta) *WALIndex {
	idx := &WALIndex{
		baseCheckpointLSN:  baseCheckpointLSN,
		baseMeta:           baseMeta,
		latestCommittedLSN: baseCheckpointLSN,
		latestMeta:         baseMeta,
	}
	idx.baseCkptAtomic.Store(baseCheckpointLSN)
	return idx
}

func findBucketVersions(b *walBucket, id page.ID) []walVersion {
	if b == nil {
		return nil
	}
	for i := range b.entries {
		if b.entries[i].pageID == id {
			return b.entries[i].versions
		}
	}
	return nil
}

func cloneWithUpdatedBucketEntry(
	old *walBucket,
	updates []WALPageVersion,
	commitLSN uint64,
) (*walBucket, uint64) {
	var oldEntries []walBucketEntry
	if old != nil {
		oldEntries = old.entries
	}
	newEntries := make([]walBucketEntry, len(oldEntries), len(oldEntries)+len(updates))
	copy(newEntries, oldEntries)
	var added uint64

	for _, v := range updates {
		found := -1
		for i := range newEntries {
			if newEntries[i].pageID == v.PageID {
				found = i
				break
			}
		}
		if found < 0 {
			newEntries = append(newEntries, walBucketEntry{
				pageID: v.PageID,
				versions: []walVersion{{
					commitLSN: commitLSN,
					lsn:       v.LSN,
					walOffset: v.WALOffset,
				}},
			})
			added++
			continue
		}
		vers := newEntries[found].versions
		// Only replace/copy once if already cloned for this batch, otherwise copy-on-write.
		copied := make([]walVersion, len(vers), len(vers)+1)
		copy(copied, vers)
		if n := len(copied); n > 0 && copied[n-1].commitLSN == commitLSN {
			if v.LSN >= copied[n-1].lsn {
				copied[n-1] = walVersion{
					commitLSN: commitLSN,
					lsn:       v.LSN,
					walOffset: v.WALOffset,
				}
			}
		} else {
			copied = append(copied, walVersion{
				commitLSN: commitLSN,
				lsn:       v.LSN,
				walOffset: v.WALOffset,
			})
			added++
		}
		newEntries[found].versions = copied
	}
	return &walBucket{entries: newEntries}, added
}

// BaseCheckpointLSN returns the checkpoint LSN anchoring this WALIndex.
func (idx *WALIndex) BaseCheckpointLSN() uint64 {
	return idx.baseCheckpointLSN
}

// BaseMeta returns the base superblock metadata at BaseCheckpointLSN.
func (idx *WALIndex) BaseMeta() page.SuperblockMeta {
	return idx.baseMeta
}

// LatestSnapshot returns the highest committed LSN and its superblock metadata.
func (idx *WALIndex) LatestSnapshot() (uint64, page.SuperblockMeta) {
	return idx.latestCommittedLSN, idx.latestMeta
}

func (idx *WALIndex) lookupReadFast(
	id page.ID,
	snapshotLSN uint64,
) (walLSN uint64, inWAL bool, baseCkpt uint64) {
	baseCkpt = idx.baseCkptAtomic.Load()
	if idx.unckptAtomic.Load() == 0 {
		return 0, false, baseCkpt
	}
	b := idx.buckets[uint32(id)&walBucketMask].Load()
	versions := findBucketVersions(b, id)
	if len(versions) == 0 {
		return 0, false, baseCkpt
	}
	i := sort.Search(len(versions), func(i int) bool {
		return versions[i].commitLSN > snapshotLSN
	})
	if i == 0 {
		return 0, false, baseCkpt
	}
	return versions[i-1].lsn, true, baseCkpt
}

// Lookup resolves the latest committed WAL version of id visible at snapshotLSN.
func (idx *WALIndex) Lookup(id page.ID, snapshotLSN uint64) (lsn uint64, walOffset int64, ok bool) {
	b := idx.buckets[uint32(id)&walBucketMask].Load()
	versions := findBucketVersions(b, id)
	if len(versions) == 0 {
		return 0, 0, false
	}
	i := sort.Search(len(versions), func(i int) bool {
		return versions[i].commitLSN > snapshotLSN
	})
	if i == 0 {
		return 0, 0, false
	}
	v := versions[i-1]
	return v.lsn, v.walOffset, true
}

// LatestLSN returns the highest committed WAL frame LSN for id, or 0 if none exists.
func (idx *WALIndex) LatestLSN(id page.ID) uint64 {
	b := idx.buckets[uint32(id)&walBucketMask].Load()
	versions := findBucketVersions(b, id)
	if len(versions) == 0 {
		return 0
	}
	return versions[len(versions)-1].lsn
}

// MetaAt returns the superblock metadata visible at snapshotLSN.
func (idx *WALIndex) MetaAt(snapshotLSN uint64) page.SuperblockMeta {
	if snapshotLSN <= idx.baseCheckpointLSN || len(idx.commits) == 0 {
		return idx.baseMeta
	}
	i := sort.Search(len(idx.commits), func(i int) bool {
		return idx.commits[i].commitLSN > snapshotLSN
	})
	if i == 0 {
		return idx.baseMeta
	}
	return idx.commits[i-1].meta
}

func (idx *WALIndex) setLatestEncryptedWrites(w uint64) {
	idx.latestMeta.EncryptedPageWrites = max(idx.latestMeta.EncryptedPageWrites, w)
}

// UncheckpointedPages returns the count of committed WAL page versions above BaseCheckpointLSN.
func (idx *WALIndex) UncheckpointedPages() uint64 {
	return idx.uncheckpointedPages
}

// AppendCommittedTx records a committed transaction's metadata and page versions.
func (idx *WALIndex) AppendCommittedTx(
	commitLSN uint64,
	postMeta page.SuperblockMeta,
	versions []WALPageVersion,
) error {
	if commitLSN == math.MaxUint64 {
		return ErrCounterExhausted
	}
	if commitLSN <= idx.latestCommittedLSN {
		return ErrCorruptWAL
	}

	if len(versions) == 1 {
		v := versions[0]
		if v.PageID != page.SuperblockPageID && v.PageID <= page.MaxPageID {
			bi := uint32(v.PageID) & walBucketMask
			newB, added := cloneWithUpdatedBucketEntry(idx.buckets[bi].Load(), versions, commitLSN)
			idx.buckets[bi].Store(newB)
			idx.uncheckpointedPages += added
		}
	} else if len(versions) > 1 {
		byBucket := make(map[uint32][]WALPageVersion, min(len(versions), 64))
		for _, v := range versions {
			if v.PageID == page.SuperblockPageID || v.PageID > page.MaxPageID {
				continue
			}
			bi := uint32(v.PageID) & walBucketMask
			byBucket[bi] = append(byBucket[bi], v)
		}
		for bi, bucketUpdates := range byBucket {
			newB, added := cloneWithUpdatedBucketEntry(idx.buckets[bi].Load(), bucketUpdates, commitLSN)
			idx.buckets[bi].Store(newB)
			idx.uncheckpointedPages += added
		}
	}
	idx.unckptAtomic.Store(idx.uncheckpointedPages)

	idx.commits = append(idx.commits, walCommit{
		commitLSN: commitLSN,
		meta:      postMeta,
	})
	idx.latestCommittedLSN = commitLSN
	idx.latestMeta = postMeta
	return nil
}

// SelectSafeCheckpoint returns the highest committed (commitLSN, meta) with
// baseCheckpointLSN < commitLSN <= maxLSN, or (baseCheckpointLSN, baseMeta) if none exists.
func (idx *WALIndex) SelectSafeCheckpoint(maxLSN uint64) (uint64, page.SuperblockMeta) {
	if maxLSN <= idx.baseCheckpointLSN || len(idx.commits) == 0 {
		return idx.baseCheckpointLSN, idx.baseMeta
	}
	i := sort.Search(len(idx.commits), func(i int) bool {
		return idx.commits[i].commitLSN > maxLSN
	})
	if i == 0 || idx.commits[i-1].commitLSN <= idx.baseCheckpointLSN {
		return idx.baseCheckpointLSN, idx.baseMeta
	}
	return idx.commits[i-1].commitLSN, idx.commits[i-1].meta
}

// CollectDirtyPages returns the latest WAL version <= safeCommitLSN for every page
// modified in (baseCheckpointLSN, safeCommitLSN], sorted by ascending PageID.
func (idx *WALIndex) CollectDirtyPages(safeCommitLSN uint64) []WALPageVersion {
	if safeCommitLSN <= idx.baseCheckpointLSN || idx.uncheckpointedPages == 0 {
		return nil
	}
	dirty := make([]WALPageVersion, 0, min(int(idx.uncheckpointedPages), 4096))
	for bi := range walBucketCount {
		b := idx.buckets[bi].Load()
		if b == nil {
			continue
		}
		for _, ent := range b.entries {
			vers := ent.versions
			i := sort.Search(len(vers), func(i int) bool {
				return vers[i].commitLSN > safeCommitLSN
			})
			if i == 0 {
				continue
			}
			v := vers[i-1]
			if v.commitLSN <= idx.baseCheckpointLSN {
				continue
			}
			dirty = append(dirty, WALPageVersion{
				PageID:    ent.pageID,
				LSN:       v.lsn,
				WALOffset: v.walOffset,
			})
		}
	}
	slices.SortFunc(dirty, func(a, b WALPageVersion) int {
		return cmp.Compare(a.PageID, b.PageID)
	})
	return dirty
}

// AdvanceCheckpoint prunes committed versions <= safeCommitLSN and advances base metadata.
func (idx *WALIndex) AdvanceCheckpoint(safeCommitLSN uint64, newBaseMeta page.SuperblockMeta) {
	if len(idx.commits) > 0 {
		drop := sort.Search(len(idx.commits), func(i int) bool {
			return idx.commits[i].commitLSN > safeCommitLSN
		})
		if drop >= len(idx.commits) {
			clear(idx.commits)
			idx.commits = nil
		} else if drop > 0 {
			rem := copy(idx.commits, idx.commits[drop:])
			clear(idx.commits[rem:])
			idx.commits = idx.commits[:rem]
		}
	}

	for bi := range walBucketCount {
		b := idx.buckets[bi].Load()
		if b == nil {
			continue
		}
		changed := false
		for _, ent := range b.entries {
			if len(ent.versions) > 0 && ent.versions[0].commitLSN <= safeCommitLSN {
				changed = true
				break
			}
		}
		if !changed {
			continue
		}
		newEntries := make([]walBucketEntry, 0, len(b.entries))
		for _, ent := range b.entries {
			vers := ent.versions
			pruned := sort.Search(len(vers), func(i int) bool {
				return vers[i].commitLSN > safeCommitLSN
			})
			if pruned == 0 {
				newEntries = append(newEntries, ent)
				continue
			}
			if pruned >= len(vers) {
				idx.uncheckpointedPages -= uint64(len(vers))
				continue
			}
			idx.uncheckpointedPages -= uint64(pruned)
			rem := make([]walVersion, len(vers)-pruned)
			copy(rem, vers[pruned:])
			newEntries = append(newEntries, walBucketEntry{
				pageID:   ent.pageID,
				versions: rem,
			})
		}
		if len(newEntries) == 0 {
			idx.buckets[bi].Store(nil)
		} else {
			idx.buckets[bi].Store(&walBucket{entries: newEntries})
		}
	}
	idx.unckptAtomic.Store(idx.uncheckpointedPages)

	idx.baseCheckpointLSN = safeCommitLSN
	idx.baseMeta = newBaseMeta

	idx.latestMeta.MetaSeq = newBaseMeta.MetaSeq
	idx.latestMeta.CheckpointLSN = newBaseMeta.CheckpointLSN
	idx.latestMeta.WALGeneration = newBaseMeta.WALGeneration
	idx.latestMeta.EncryptedPageWrites = max(idx.latestMeta.EncryptedPageWrites, newBaseMeta.EncryptedPageWrites)

	if idx.latestCommittedLSN <= safeCommitLSN {
		idx.latestCommittedLSN = safeCommitLSN
		idx.latestMeta = newBaseMeta
	}
	for i := range idx.commits {
		idx.commits[i].meta.MetaSeq = newBaseMeta.MetaSeq
		idx.commits[i].meta.CheckpointLSN = newBaseMeta.CheckpointLSN
		idx.commits[i].meta.WALGeneration = newBaseMeta.WALGeneration
	}
	if n := len(idx.commits); n > 0 {
		idx.commits[n-1].meta = idx.latestMeta
	}

	idx.baseCkptAtomic.Store(safeCommitLSN)
}

// Reset clears all uncheckpointed WAL entries following a Stage 2 WAL generation reset.
func (idx *WALIndex) Reset(resetLSN uint64, newBaseMeta page.SuperblockMeta) {
	for bi := range walBucketCount {
		if idx.buckets[bi].Load() != nil {
			idx.buckets[bi].Store(nil)
		}
	}
	idx.uncheckpointedPages = 0
	idx.unckptAtomic.Store(0)

	idx.baseCheckpointLSN = resetLSN
	idx.baseMeta = newBaseMeta
	idx.latestCommittedLSN = resetLSN
	idx.latestMeta = newBaseMeta
	clear(idx.commits)
	idx.commits = nil

	idx.baseCkptAtomic.Store(resetLSN)
}
