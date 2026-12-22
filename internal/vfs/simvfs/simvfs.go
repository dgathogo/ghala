// Package simvfs provides a deterministic simulation VFS with 3-tier crash modeling,
// sector-granular torn writes, directory-sync tracking, fault injection, and a virtual clock.
package simvfs

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"path"
	"slices"
	"sync"
	"time"

	"ghala.dev/internal/vfs"
)

const (
	defaultSectorSize = 4096
	altSectorSize     = 512
	pcgSeedMix        = 0x9e3779b97f4a7c15
)

// ErrInjected indicates a deterministic fault injected by SimFS.
var ErrInjected = errors.New("simvfs: injected fault")

// SimFSOptions configures a simulated filesystem instance.
type SimFSOptions struct {
	SectorSize int         // 512 or 4096 (<= 0 defaults to 4096)
	StartTime  time.Time   // zero defaults to 2026-01-01T00:00:00Z
	Faults     FaultConfig // validated on New
}

// CrashOptions controls sector drop/tear/size-revert behavior on CrashOS and CrashPowerLoss.
type CrashOptions struct {
	DropProb        float64 // [0, 1] probability a dirty sector is dropped
	TearProb        float64 // [0, 1] probability a dirty sector is partially torn (DropProb + TearProb <= 1)
	AllowSizeRevert bool    // allow unsynced extend/truncate size to revert or land on a sector boundary
}

// DefaultCrashOptions returns standard fault probabilities for crash simulations.
func DefaultCrashOptions() CrashOptions {
	return CrashOptions{
		DropProb:        0.5,
		TearProb:        0.25,
		AllowSizeRevert: true,
	}
}

func (o CrashOptions) validate() error {
	if !validProb(o.DropProb) || !validProb(o.TearProb) || o.DropProb+o.TearProb > 1 {
		return fmt.Errorf("%w: invalid crash probabilities %+v", vfs.ErrInvalidOptions, o)
	}
	return nil
}

// FaultConfig configures deterministic capacity and I/O fault injection.
type FaultConfig struct {
	MaxTotalBytes      int64   // <= 0 means unlimited
	FailAfterReads     int     // <= 0 disabled; N > 0 fails the N-th ReadAt once, then resets to 0
	FailAfterWrites    int     // <= 0 disabled; N > 0 fails the N-th WriteAt once, then resets to 0
	FailAfterSyncs     int     // <= 0 disabled; N > 0 fails the N-th Sync/SyncDir once, then resets to 0
	FailAfterTruncates int     // <= 0 disabled; N > 0 fails the N-th Truncate once, then resets to 0
	ReadErrProb        float64 // [0, 1]
	ShortReadProb      float64 // [0, 1] (ReadErrProb + ShortReadProb <= 1)
	WriteErrProb       float64 // [0, 1]
	ShortWriteProb     float64 // [0, 1] (WriteErrProb + ShortWriteProb <= 1)
	SyncErrProb        float64 // [0, 1] (applies to File.Sync and FS.SyncDir)
	TruncateErrProb    float64 // [0, 1]
	FaultSeed          uint64  // seed for deterministic fault-injection PRNG
}

func (f FaultConfig) validate() error {
	for _, p := range []float64{
		f.ReadErrProb,
		f.ShortReadProb,
		f.WriteErrProb,
		f.ShortWriteProb,
		f.SyncErrProb,
		f.TruncateErrProb,
	} {
		if !validProb(p) {
			return fmt.Errorf("%w: invalid fault probability", vfs.ErrInvalidOptions)
		}
	}
	if f.ReadErrProb+f.ShortReadProb > 1 {
		return fmt.Errorf("%w: ReadErrProb + ShortReadProb > 1", vfs.ErrInvalidOptions)
	}
	if f.WriteErrProb+f.ShortWriteProb > 1 {
		return fmt.Errorf("%w: WriteErrProb + ShortWriteProb > 1", vfs.ErrInvalidOptions)
	}
	return nil
}

func validProb(p float64) bool {
	return !math.IsNaN(p) && p >= 0 && p <= 1
}

// Metrics reports cumulative I/O attempt counts and transferred bytes on a SimFS.
type Metrics struct {
	Reads        uint64
	Writes       uint64
	SyncOS       uint64
	SyncFull     uint64
	SyncDir      uint64
	Truncates    uint64
	BytesRead    uint64
	BytesWritten uint64
}

type dirEntry struct {
	isDir   bool
	inodeID uint64
}

type simFileInfo struct {
	size int64
}

func (i simFileInfo) Size() int64    { return i.size }
func (i simFileInfo) ReadOnly() bool { return false }

// SimFS is a deterministic, thread-safe in-memory simulation of vfs.FS.
type SimFS struct {
	mu                sync.Mutex
	sectorSize        int
	clock             *Clock
	faults            FaultConfig
	faultRNG          *rand.Rand
	metrics           Metrics
	nextInode         uint64
	inodes            map[uint64]*simInode
	osDirEntries      map[string]map[string]dirEntry
	durableDirEntries map[string]map[string]dirEntry
}

var _ vfs.FS = (*SimFS)(nil)

// New creates a new SimFS configured with opts.
func New(opts SimFSOptions) (*SimFS, error) {
	sec := opts.SectorSize
	if sec <= 0 {
		sec = defaultSectorSize
	}
	if sec != altSectorSize && sec != defaultSectorSize {
		return nil, fmt.Errorf("%w: unsupported sector size %d", vfs.ErrInvalidOptions, sec)
	}
	if err := opts.Faults.validate(); err != nil {
		return nil, err
	}
	return &SimFS{
		sectorSize:        sec,
		clock:             NewClock(opts.StartTime),
		faults:            opts.Faults,
		faultRNG:          newDeterministicRNG(opts.Faults.FaultSeed),
		nextInode:         1,
		inodes:            make(map[uint64]*simInode),
		osDirEntries:      map[string]map[string]dirEntry{".": {}},
		durableDirEntries: map[string]map[string]dirEntry{".": {}},
	}, nil
}

func newDeterministicRNG(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed^pcgSeedMix)) //nolint:gosec // deterministic PRNG for DST
}

// Clock returns the filesystem's virtual clock.
func (s *SimFS) Clock() *Clock {
	return s.clock
}

// SetFaults updates the active fault-injection configuration.
func (s *SimFS) SetFaults(cfg FaultConfig) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = cfg
	s.faultRNG = newDeterministicRNG(cfg.FaultSeed)
	return nil
}

// Metrics returns a snapshot of the I/O metrics observed since creation or ResetMetrics.
func (s *SimFS) Metrics() Metrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metrics
}

// ResetMetrics clears all accumulated metrics counters.
func (s *SimFS) ResetMetrics() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = Metrics{}
}

func (s *SimFS) checkAncestorsLocked(clean string) error {
	var parts []string
	cur := path.Dir(clean)
	for cur != "." {
		parts = append(parts, cur)
		cur = path.Dir(cur)
	}
	for _, p := range slices.Backward(parts) {
		parent := path.Dir(p)
		base := path.Base(p)
		entries, ok := s.osDirEntries[parent]
		if !ok {
			return vfs.ErrNotExist
		}
		ent, exists := entries[base]
		if !exists {
			return vfs.ErrNotExist
		}
		if !ent.isDir {
			return vfs.ErrNotDir
		}
	}
	return nil
}

func (s *SimFS) lookupLocked(clean string) (dirEntry, bool, error) {
	if clean == "." {
		return dirEntry{isDir: true}, true, nil
	}
	if err := s.checkAncestorsLocked(clean); err != nil {
		return dirEntry{}, false, err
	}
	parent := path.Dir(clean)
	base := path.Base(clean)
	entries, ok := s.osDirEntries[parent]
	if !ok {
		return dirEntry{}, false, vfs.ErrNotExist
	}
	ent, exists := entries[base]
	return ent, exists, nil
}

func (s *SimFS) totalOSBytesLocked() int64 {
	active := make(map[uint64]struct{}, len(s.inodes))
	for _, entries := range s.osDirEntries {
		for _, ent := range entries {
			if !ent.isDir {
				active[ent.inodeID] = struct{}{}
			}
		}
	}
	for id, in := range s.inodes {
		if in.openCount > 0 {
			active[id] = struct{}{}
		}
	}
	var total int64
	for id := range active {
		if in := s.inodes[id]; in != nil {
			total += in.osSize
		}
	}
	return total
}

func (s *SimFS) checkCapacityLocked(in *simInode, newInodeSize int64) error {
	if s.faults.MaxTotalBytes <= 0 || newInodeSize <= in.osSize {
		return nil
	}
	total := s.totalOSBytesLocked()
	delta := newInodeSize - in.osSize
	if total > s.faults.MaxTotalBytes || delta > s.faults.MaxTotalBytes-total {
		return vfs.ErrNoSpace
	}
	return nil
}

func (s *SimFS) triggerCountdown(counter *int) bool {
	if *counter <= 0 {
		return false
	}
	*counter--
	return *counter == 0
}

func (s *SimFS) shouldFailSyncLocked() bool {
	if s.triggerCountdown(&s.faults.FailAfterSyncs) {
		return true
	}
	return s.faults.SyncErrProb > 0 && s.faultRNG.Float64() < s.faults.SyncErrProb
}

func (s *SimFS) lookupPathLocked(p string) (exists, isDir bool) {
	ent, ok, err := s.lookupLocked(p)
	if err != nil || !ok {
		return false, false
	}
	return true, ent.isDir
}

func (s *SimFS) resolveFilePathLocked(clean string, mustBeDir, forCreate bool) (dirEntry, bool, error) {
	ent, exists, err := s.lookupLocked(clean)
	if err != nil {
		return dirEntry{}, false, err
	}
	if exists && ent.isDir {
		return dirEntry{}, false, vfs.ErrIsDir
	}
	if mustBeDir && clean != "." {
		if exists {
			return dirEntry{}, false, vfs.ErrNotDir
		}
		if forCreate {
			return dirEntry{}, false, vfs.ErrIsDir
		}
		return dirEntry{}, false, vfs.ErrNotExist
	}
	return ent, exists, nil
}

// Open opens or creates a simulated file according to opts.
func (s *SimFS) Open(name string, opts vfs.OpenOptions) (vfs.File, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: empty path", vfs.ErrInvalidOptions)
	}
	if err := vfs.ValidateOpenOptions(opts); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	clean, mustBeDir, err := vfs.ResolveVirtualPath(name, s.lookupPathLocked)
	if err != nil {
		return nil, err
	}
	ent, exists, err := s.resolveFilePathLocked(clean, mustBeDir, opts.Create)
	if err != nil {
		return nil, err
	}
	if exists && opts.Create && opts.Exclusive {
		return nil, vfs.ErrExist
	}
	if !exists && !opts.Create {
		return nil, vfs.ErrNotExist
	}

	var inode *simInode
	if exists {
		inode = s.inodes[ent.inodeID]
	} else {
		id := s.nextInode
		s.nextInode++
		inode = newSimInode(id)
		s.inodes[id] = inode
		parent := path.Dir(clean)
		base := path.Base(clean)
		if s.osDirEntries[parent] == nil {
			s.osDirEntries[parent] = make(map[string]dirEntry)
		}
		s.osDirEntries[parent][base] = dirEntry{inodeID: id}
	}

	if opts.Lock != vfs.LockNone {
		if err := inode.TryLock(opts.Lock); err != nil {
			return nil, err
		}
	}
	if opts.Truncate {
		inode.truncateLocked(0, s.sectorSize)
	}
	inode.openCount++

	return &SimFile{
		fs:       s,
		inode:    inode,
		readOnly: opts.ReadOnly,
		held:     opts.Lock,
	}, nil
}

// Stat returns size metadata for the named regular file.
func (s *SimFS) Stat(name string) (vfs.FileInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	clean, mustBeDir, err := vfs.ResolveVirtualPath(name, s.lookupPathLocked)
	if err != nil {
		return nil, err
	}
	ent, exists, err := s.resolveFilePathLocked(clean, mustBeDir, false)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, vfs.ErrNotExist
	}
	return simFileInfo{size: s.inodes[ent.inodeID].osSize}, nil
}

// Remove unlinks the named regular file from the live OS directory namespace.
func (s *SimFS) Remove(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	clean, mustBeDir, err := vfs.ResolveVirtualPath(name, s.lookupPathLocked)
	if err != nil {
		return err
	}
	_, exists, err := s.resolveFilePathLocked(clean, mustBeDir, false)
	if err != nil {
		return err
	}
	if !exists {
		return vfs.ErrNotExist
	}
	delete(s.osDirEntries[path.Dir(clean)], path.Base(clean))
	return nil
}

// Rename atomically renames oldPath to newPath in the live OS directory namespace.
func (s *SimFS) Rename(oldPath, newPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanOld, oldMustBeDir, err := vfs.ResolveVirtualPath(oldPath, s.lookupPathLocked)
	if err != nil {
		return err
	}
	cleanNew, newMustBeDir, err := vfs.ResolveVirtualPath(newPath, s.lookupPathLocked)
	if err != nil {
		return err
	}

	oldEnt, oldExists, err := s.resolveFilePathLocked(cleanOld, oldMustBeDir, false)
	if err != nil {
		return err
	}
	if !oldExists {
		return vfs.ErrNotExist
	}
	if _, _, err := s.resolveFilePathLocked(cleanNew, newMustBeDir, false); err != nil {
		return err
	}
	if cleanOld == cleanNew {
		return nil
	}

	newParent := path.Dir(cleanNew)
	newBase := path.Base(cleanNew)
	if s.osDirEntries[newParent] == nil {
		s.osDirEntries[newParent] = make(map[string]dirEntry)
	}
	s.osDirEntries[newParent][newBase] = oldEnt
	delete(s.osDirEntries[path.Dir(cleanOld)], path.Base(cleanOld))
	return nil
}

// SyncDir promotes dir's immediate directory entries to durable directory metadata.
func (s *SimFS) SyncDir(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	clean, _, err := vfs.ResolveVirtualPath(dir, s.lookupPathLocked)
	if err != nil {
		return err
	}

	ent, exists, err := s.lookupLocked(clean)
	if err != nil {
		return err
	}
	if !exists {
		return vfs.ErrNotExist
	}
	if !ent.isDir {
		return vfs.ErrNotDir
	}

	s.metrics.SyncDir++
	if s.shouldFailSyncLocked() {
		return ErrInjected
	}

	copied := make(map[string]dirEntry, len(s.osDirEntries[clean]))
	maps.Copy(copied, s.osDirEntries[clean])
	s.durableDirEntries[clean] = copied
	return nil
}

// MkdirAll creates dir and any missing parent directories in the live OS namespace.
func (s *SimFS) MkdirAll(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	clean, _, err := vfs.ResolveVirtualPath(dir, s.lookupPathLocked)
	if err != nil {
		return err
	}
	if clean == "." {
		return nil
	}

	var prefixes []string
	cur := clean
	for cur != "." {
		prefixes = append(prefixes, cur)
		cur = path.Dir(cur)
	}
	for _, p := range slices.Backward(prefixes) {
		parent := path.Dir(p)
		base := path.Base(p)
		if s.osDirEntries[parent] == nil {
			s.osDirEntries[parent] = make(map[string]dirEntry)
		}
		if ent, exists := s.osDirEntries[parent][base]; exists {
			if !ent.isDir {
				return vfs.ErrNotDir
			}
		} else {
			s.osDirEntries[parent][base] = dirEntry{isDir: true}
		}
		if s.osDirEntries[p] == nil {
			s.osDirEntries[p] = make(map[string]dirEntry)
		}
	}
	return nil
}
