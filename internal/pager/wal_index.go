package pager

import (
	"cmp"
	"math"
	"slices"
	"sort"

	"ghala.dev/internal/page"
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

// WALIndex tracks committed MVCC page versions and superblock snapshots in memory.
// Callers must serialize mutations and coordinate concurrent reads with an external RWMutex (stateMu).
type WALIndex struct {
	baseCheckpointLSN   uint64
	baseMeta            page.SuperblockMeta
	latestCommittedLSN  uint64
	latestMeta          page.SuperblockMeta
	commits             []walCommit
	pageVersions        map[page.ID][]walVersion
	uncheckpointedPages uint64
}

// NewWALIndex constructs a WALIndex anchored at baseCheckpointLSN and baseMeta.
func NewWALIndex(baseCheckpointLSN uint64, baseMeta page.SuperblockMeta) *WALIndex {
	return &WALIndex{
		baseCheckpointLSN:  baseCheckpointLSN,
		baseMeta:           baseMeta,
		latestCommittedLSN: baseCheckpointLSN,
		latestMeta:         baseMeta,
		pageVersions:       make(map[page.ID][]walVersion),
	}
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

// Lookup resolves the latest committed WAL version of id visible at snapshotLSN.
func (idx *WALIndex) Lookup(id page.ID, snapshotLSN uint64) (lsn uint64, walOffset int64, ok bool) {
	versions := idx.pageVersions[id]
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
	versions := idx.pageVersions[id]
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

	for _, v := range versions {
		if v.PageID == page.SuperblockPageID || v.PageID > page.MaxPageID {
			continue
		}
		existing := idx.pageVersions[v.PageID]
		if n := len(existing); n > 0 && existing[n-1].commitLSN == commitLSN {
			if v.LSN >= existing[n-1].lsn {
				existing[n-1] = walVersion{
					commitLSN: commitLSN,
					lsn:       v.LSN,
					walOffset: v.WALOffset,
				}
			}
			continue
		}
		idx.pageVersions[v.PageID] = append(existing, walVersion{
			commitLSN: commitLSN,
			lsn:       v.LSN,
			walOffset: v.WALOffset,
		})
		idx.uncheckpointedPages++
	}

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
	if safeCommitLSN <= idx.baseCheckpointLSN || len(idx.pageVersions) == 0 {
		return nil
	}
	dirty := make([]WALPageVersion, 0, len(idx.pageVersions))
	for id, vers := range idx.pageVersions {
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
			PageID:    id,
			LSN:       v.lsn,
			WALOffset: v.walOffset,
		})
	}
	slices.SortFunc(dirty, func(a, b WALPageVersion) int {
		return cmp.Compare(a.PageID, b.PageID)
	})
	return dirty
}

// AdvanceCheckpoint prunes committed versions <= safeCommitLSN and advances base metadata.
func (idx *WALIndex) AdvanceCheckpoint(safeCommitLSN uint64, newBaseMeta page.SuperblockMeta) {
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
		for i := range idx.commits {
			idx.commits[i].meta.MetaSeq = newBaseMeta.MetaSeq
			idx.commits[i].meta.CheckpointLSN = newBaseMeta.CheckpointLSN
			idx.commits[i].meta.WALGeneration = newBaseMeta.WALGeneration
		}
		if n := len(idx.commits); n > 0 {
			idx.commits[n-1].meta = idx.latestMeta
		}
	}

	for id, vers := range idx.pageVersions {
		pruned := sort.Search(len(vers), func(i int) bool {
			return vers[i].commitLSN > safeCommitLSN
		})
		if pruned == 0 {
			continue
		}
		if pruned >= len(vers) {
			delete(idx.pageVersions, id)
			idx.uncheckpointedPages -= uint64(len(vers))
			continue
		}
		rem := copy(vers, vers[pruned:])
		clear(vers[rem:])
		idx.pageVersions[id] = vers[:rem]
		idx.uncheckpointedPages -= uint64(pruned)
	}
}

// Reset clears all uncheckpointed WAL entries following a Stage 2 WAL generation reset.
func (idx *WALIndex) Reset(resetLSN uint64, newBaseMeta page.SuperblockMeta) {
	idx.baseCheckpointLSN = resetLSN
	idx.baseMeta = newBaseMeta
	idx.latestCommittedLSN = resetLSN
	idx.latestMeta = newBaseMeta
	clear(idx.commits)
	idx.commits = nil
	clear(idx.pageVersions)
	idx.uncheckpointedPages = 0
}
