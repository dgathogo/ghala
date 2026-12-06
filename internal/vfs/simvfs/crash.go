package simvfs

import (
	"maps"
	"math/rand/v2"
	"path"
	"slices"
)

// CrashProcess simulates an immediate process kill (SIGKILL): open handles and
// locks vanish while the OS page cache and 3-tier durability state stay intact.
func (s *SimFS) CrashProcess() *SimFS {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := s.newPostCrashFS()
	out.osDirEntries = cloneDirTree(s.osDirEntries)
	out.durableDirEntries = cloneDirTree(s.durableDirEntries)
	for id, in := range s.inodes {
		out.inodes[id] = &simInode{
			id:               id,
			osCache:          dupBytes(in.osCache),
			osSize:           in.osSize,
			osSynced:         dupBytes(in.osSynced),
			osSyncedSize:     in.osSyncedSize,
			dirtyFromOS:      maps.Clone(in.dirtyFromOS),
			mediaDurable:     dupBytes(in.mediaDurable),
			mediaDurableSize: in.mediaDurableSize,
			dirtyFromMedia:   maps.Clone(in.dirtyFromMedia),
		}
	}
	return out
}

// CrashOS simulates an abrupt operating-system crash. Unsynced directory changes
// revert to SyncDir-reachable state, dirtyFromOS sectors replay deterministically
// from osSynced, and mediaDurable/dirtyFromMedia remain preserved for chained crashes.
func (s *SimFS) CrashOS(seed uint64, opts CrashOptions) (*SimFS, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.simulateCrash(seed, opts, false), nil
}

// CrashPowerLoss simulates an abrupt power loss. Unsynced directory changes
// revert to SyncDir-reachable state, and dirtyFromMedia sectors replay
// deterministically from mediaDurable.
func (s *SimFS) CrashPowerLoss(seed uint64, opts CrashOptions) (*SimFS, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.simulateCrash(seed, opts, true), nil
}

func (s *SimFS) newPostCrashFS() *SimFS {
	return &SimFS{
		sectorSize:        s.sectorSize,
		clock:             NewClock(s.clock.Now()),
		faultRNG:          newDeterministicRNG(0),
		nextInode:         s.nextInode,
		inodes:            make(map[uint64]*simInode),
		osDirEntries:      map[string]map[string]dirEntry{".": {}},
		durableDirEntries: map[string]map[string]dirEntry{".": {}},
	}
}

func (s *SimFS) simulateCrash(seed uint64, opts CrashOptions, powerLoss bool) *SimFS {
	rng := newDeterministicRNG(seed)
	pruned, survivingIDs := pruneReachableDirs(s.durableDirEntries)

	out := s.newPostCrashFS()
	out.osDirEntries = cloneDirTree(pruned)
	out.durableDirEntries = cloneDirTree(pruned)

	slices.Sort(survivingIDs)
	var prevID uint64
	for idx, id := range survivingIDs {
		if idx > 0 && id == prevID {
			continue
		}
		prevID = id
		src := s.inodes[id]
		if src == nil {
			continue
		}

		base := src.osSynced
		baseSize := src.osSyncedSize
		dirty := src.dirtyFromOS
		if powerLoss {
			base = src.mediaDurable
			baseSize = src.mediaDurableSize
			dirty = src.dirtyFromMedia
		}

		crashed, crashedSize := replayInode(
			rng,
			opts,
			s.sectorSize,
			base,
			baseSize,
			src.osCache,
			src.osSize,
			dirty,
		)

		dst := &simInode{
			id:             id,
			osCache:        crashed,
			osSize:         crashedSize,
			osSynced:       dupBytes(crashed),
			osSyncedSize:   crashedSize,
			dirtyFromOS:    make(map[uint64]struct{}),
			dirtyFromMedia: make(map[uint64]struct{}),
		}
		if powerLoss {
			dst.mediaDurable = dupBytes(crashed)
			dst.mediaDurableSize = crashedSize
		} else {
			// Preserve mediaDurable and recompute dirtyFromMedia against crashed OS state.
			dst.mediaDurable = dupBytes(src.mediaDurable)
			dst.mediaDurableSize = src.mediaDurableSize
			dst.dirtyFromMedia = computeDirtySectors(
				dst.mediaDurable,
				dst.mediaDurableSize,
				crashed,
				crashedSize,
				src.dirtyFromMedia,
				s.sectorSize,
			)
		}
		out.inodes[id] = dst
	}
	return out
}

func replayInode(
	rng *rand.Rand,
	opts CrashOptions,
	sectorSize int,
	base []byte,
	baseSize int64,
	osCache []byte,
	osSize int64,
	dirty map[uint64]struct{},
) ([]byte, int64) {
	sec := int64(sectorSize)
	crashedSize := osSize
	if opts.AllowSizeRevert && osSize != baseSize {
		candidates := []int64{baseSize, osSize}
		if osSize > baseSize {
			firstSec := baseSize/sec + 1
			lastSec := (osSize - 1) / sec
			if firstSec <= lastSec {
				k := firstSec + rng.Int64N(lastSec-firstSec+1)
				candidates = append(candidates, k*sec)
			}
		}
		crashedSize = candidates[rng.IntN(len(candidates))]
	}

	crashed := make([]byte, crashedSize)
	copyLen := min(baseSize, crashedSize)
	if copyLen > 0 {
		copy(crashed[:copyLen], base[:min(int64(len(base)), copyLen)])
	}

	sectors := make([]uint64, 0, len(dirty))
	for s := range dirty {
		sectors = append(sectors, s)
	}
	slices.Sort(sectors)

	for _, s := range sectors {
		sStart := int64(s) * sec
		if sStart >= crashedSize {
			continue
		}
		sEnd := min(sStart+sec, crashedSize)
		availEnd := min(sEnd, int64(len(osCache)))
		if availEnd <= sStart {
			// Shrink-reverted tail beyond osCache keeps base/zero bytes.
			continue
		}

		u := rng.Float64()
		switch {
		case u < opts.DropProb:
			// Drop: retain base/zero bytes.
		case u < opts.DropProb+opts.TearProb:
			span := availEnd - sStart
			if span <= 1 {
				if rng.IntN(2) != 0 {
					copy(crashed[sStart:availEnd], osCache[sStart:availEnd])
				}
			} else {
				tearLen := int64(1 + rng.IntN(int(span)-1))
				copy(crashed[sStart:sStart+tearLen], osCache[sStart:sStart+tearLen])
			}
		default:
			copy(crashed[sStart:availEnd], osCache[sStart:availEnd])
		}
	}
	return crashed, crashedSize
}

func computeDirtySectors(
	media []byte,
	mediaSize int64,
	crashed []byte,
	crashedSize int64,
	prevDirty map[uint64]struct{},
	sectorSize int,
) map[uint64]struct{} {
	out := make(map[uint64]struct{})
	sec := int64(sectorSize)
	maxSize := max(mediaSize, crashedSize)
	if maxSize == 0 {
		return out
	}
	numSectors := uint64((maxSize - 1) / sec)
	for s := range prevDirty {
		if s > numSectors {
			continue
		}
		sStart := int64(s) * sec
		sEnd := min(sStart+sec, maxSize)
		if !sectorEqual(media, mediaSize, crashed, crashedSize, sStart, sEnd) {
			out[s] = struct{}{}
		}
	}
	if crashedSize != mediaSize {
		lo := min(mediaSize, crashedSize)
		hi := max(mediaSize, crashedSize)
		first := uint64(lo / sec)
		last := uint64((hi - 1) / sec)
		for s := first; s <= last; s++ {
			out[s] = struct{}{}
		}
	}
	return out
}

func sectorEqual(a []byte, aSize int64, b []byte, bSize, start, end int64) bool {
	for off := start; off < end; off++ {
		var av, bv byte
		if off < aSize && off < int64(len(a)) {
			av = a[off]
		}
		if off < bSize && off < int64(len(b)) {
			bv = b[off]
		}
		if av != bv {
			return false
		}
	}
	return true
}

func pruneReachableDirs(durable map[string]map[string]dirEntry) (map[string]map[string]dirEntry, []uint64) {
	pruned := map[string]map[string]dirEntry{".": {}}
	var inodeIDs []uint64

	var walk func(dir string)
	walk = func(dir string) {
		entries := durable[dir]
		if pruned[dir] == nil {
			pruned[dir] = make(map[string]dirEntry, len(entries))
		}
		names := make([]string, 0, len(entries))
		for name := range entries {
			names = append(names, name)
		}
		slices.Sort(names)

		for _, name := range names {
			ent := entries[name]
			pruned[dir][name] = ent
			if ent.isDir {
				child := name
				if dir != "." {
					child = path.Join(dir, name)
				}
				walk(child)
			} else {
				inodeIDs = append(inodeIDs, ent.inodeID)
			}
		}
	}
	walk(".")
	return pruned, inodeIDs
}

func cloneDirTree(src map[string]map[string]dirEntry) map[string]map[string]dirEntry {
	out := make(map[string]map[string]dirEntry, len(src))
	for dir, entries := range src {
		copied := make(map[string]dirEntry, len(entries))
		maps.Copy(copied, entries)
		out[dir] = copied
	}
	return out
}
