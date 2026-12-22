package pager

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

// DurabilityMode controls when committed WAL frames are flushed to OS cache or physical media.
type DurabilityMode uint8

const (
	DurabilityProcessCrash DurabilityMode = iota
	DurabilityOSCrash
	DurabilityPowerLoss
)

// Valid reports whether m is a defined DurabilityMode.
func (m DurabilityMode) Valid() bool {
	return m <= DurabilityPowerLoss
}

// ParseDurabilityMode parses a durability mode name ("process-crash", "os-crash", or "power-loss").
func ParseDurabilityMode(s string) (DurabilityMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "process-crash":
		return DurabilityProcessCrash, nil
	case "os-crash":
		return DurabilityOSCrash, nil
	case "power-loss":
		return DurabilityPowerLoss, nil
	default:
		return 0, fmt.Errorf("%w: invalid durability mode %q", vfs.ErrInvalidOptions, s)
	}
}

// CheckpointMode controls WAL checkpointing and generation reset behavior.
type CheckpointMode uint8

const (
	// CheckpointPassive flushes committed WAL frames up to minActiveReaderSnapshotLSN
	// into the base database file and updates Page 0 without blocking writers or active readers.
	CheckpointPassive CheckpointMode = iota
	// CheckpointRestart flushes all committed WAL frames into the base file, drains active readers
	// at latestCommittedLSN, advances WALGeneration + 1, and truncates the WAL to WALHeaderSize.
	CheckpointRestart
)

// Valid reports whether m is a defined CheckpointMode.
func (m CheckpointMode) Valid() bool {
	return m <= CheckpointRestart
}

// CheckpointResult reports the outcome of a Pager.Checkpoint execution.
type CheckpointResult struct {
	Mode               CheckpointMode
	SafeCommitLSN      uint64
	PagesCheckpointed  uint32
	WALReset           bool
	WALGeneration      uint64
	WALSizeBytes       int64
	BlockedByReaderLSN uint64
	WALResetBytes      int64
	SyncDuration       time.Duration
}

// CommitTraceInfo reports physical WriteTx commit or rollback metrics to Options.CommitTrace.
// Hook implementations must not block or re-enter the Pager.
type CommitTraceInfo struct {
	GroupCommitSize    int
	DirtyPages         int
	DirtySpills        uint64
	CommitSyncDuration time.Duration
	Duration           time.Duration
	Committed          bool
	Err                error
}

// Buffer pool and WAL geometry constants.
const (
	WALHeaderSize              = page.WALHeaderSize
	WALFrameHeaderSize         = page.WALFrameHeaderSize
	DefaultCacheSizeBytes      = 32 * 1024 * 1024 // 4,096 frames
	MinCacheFrames             = 16               // 128 KiB
	DefaultAutoCheckpointPages = uint32(1000)
)

// Options configures Pager.Open.
type Options struct {
	FS                    vfs.FS
	ReadOnly              bool
	NoCreate              bool
	EncryptionKey         []byte
	ReservedBytes         uint16
	CacheSizeBytes        int64
	Durability            DurabilityMode
	AutoCheckpointPages   uint32
	DisableAutoCheckpoint bool
	MaxWALSizeBytes       int64
	Logger                *slog.Logger
	CommitTrace           func(CommitTraceInfo)
	Now                   func() time.Time // optional clock for OldestReaderAge; nil defaults to time.Now
	TrackReaderStacks     bool
}

// ActiveReaderInfo describes one live snapshot ReadTx holding a WAL watermark.
type ActiveReaderInfo struct {
	ReaderID                 uint64
	SnapshotLSN              uint64
	Age                      time.Duration
	BlockingCheckpointStage1 bool
	BlockingWALReset         bool
	Stack                    string
}

// Stats reports live buffer-pool, WAL, and reader telemetry.
type Stats struct {
	CacheHits            uint64
	CacheMisses          uint64
	CacheEvictions       uint64
	DirtySpills          uint64
	InPlaceSlotReuses    uint64
	WALFramesWritten     uint64
	WALFramesCommitted   uint64
	WALFramesReplayed    uint64
	BackgroundErrors     uint64
	EncryptedPageWrites  uint64
	WALSizeBytes         int64
	ActiveReaders        int64
	PinnedFrames         int64
	OldestReaderLSN      uint64
	OldestReaderAge      time.Duration
	CheckpointsCompleted uint64
	FreePagesAvailable   uint32
	FreePagesPending     uint32
}

// PageReader provides read-only snapshot access to database pages and superblock metadata.
type PageReader interface {
	ReadPage(ctx context.Context, id page.ID) (PageView, error)
	UsableSize() int
	TotalPages() uint32
	Superblock() page.SuperblockMeta
}

// PageReadWriter extends PageReader with transactional page mutation, allocation, freelist, and savepoints.
type PageReadWriter interface {
	PageReader
	WritePage(ctx context.Context, id page.ID) (WritablePage, error)
	AllocPage(ctx context.Context, kind page.Kind) (WritablePage, error)
	FreePage(ctx context.Context, id page.ID) error
	SetSchemaMeta(ctx context.Context, schemaRoot page.ID, schemaEpoch uint64) error
	Savepoint(ctx context.Context, name string) error
	RollbackTo(ctx context.Context, name string) error
	ReleaseSavepoint(name string) error
	OnCommit(fn func())
	OnTxRollback(fn func())
	BeforeCommit(fn func(context.Context) error)
	FlushBeforeCommit(ctx context.Context) error
	OnSavepointRollback(fn func())
	IsActive() bool
}
