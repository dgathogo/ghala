package pager

import (
	"context"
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

// Buffer pool and WAL geometry constants.
const (
	WALHeaderSize         = page.WALHeaderSize
	WALFrameHeaderSize    = page.WALFrameHeaderSize
	DefaultCacheSizeBytes = 32 * 1024 * 1024 // 4,096 frames
	MinCacheFrames        = 16               // 128 KiB
)

// Options configures Pager.Open.
type Options struct {
	FS             vfs.FS
	ReadOnly       bool
	NoCreate       bool
	EncryptionKey  []byte
	ReservedBytes  uint16
	CacheSizeBytes int64
	Durability     DurabilityMode
	Now            func() time.Time // optional clock for OldestReaderAge; nil defaults to time.Now
}

// Stats reports live buffer-pool, WAL, and reader telemetry.
type Stats struct {
	CacheHits            uint64
	CacheMisses          uint64
	CacheEvictions       uint64
	DirtySpills          uint64
	InPlaceSlotReuses    uint64
	WALFramesCommitted   uint64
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
}
