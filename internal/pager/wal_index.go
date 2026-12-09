package pager

import (
	"math"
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
	baseCheckpointLSN  uint64
	baseMeta           page.SuperblockMeta
	latestCommittedLSN uint64
	latestMeta         page.SuperblockMeta
	commits            []walCommit
	pageVersions       map[page.ID][]walVersion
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
	idx.latestMeta.EncryptedPageWrites = w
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
	}

	idx.commits = append(idx.commits, walCommit{
		commitLSN: commitLSN,
		meta:      postMeta,
	})
	idx.latestCommittedLSN = commitLSN
	idx.latestMeta = postMeta
	return nil
}
