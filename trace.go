package ghala

import (
	"context"
	"time"

	"ghala.dev/internal/db"
)

// QueryStartInfo describes a query or DML/DDL execution beginning.
type QueryStartInfo struct {
	Query        string
	ReadOnly     bool
	PlanCacheHit bool
	InTx         bool
}

// QueryDoneInfo summarizes completed query execution (or Rows stream completion).
type QueryDoneInfo struct {
	Query                 string
	OpenDuration          time.Duration
	ExecActiveDuration    time.Duration
	TotalLifetimeDuration time.Duration
	Rows                  int64
	PagesRead             int64
	PeakWorkMemBytes      int64
	PlanCacheHit          bool
	Err                   error
}

// WriteTxStartInfo describes a logical write transaction beginning.
type WriteTxStartInfo struct {
	Mode string
}

// WriteTxDoneInfo summarizes a logical write transaction completing.
type WriteTxDoneInfo struct {
	Mode               string
	LockWaitDuration   time.Duration
	WorkDuration       time.Duration
	SavepointRollbacks int64
	Err                error
}

// PhysicalCommitInfo describes a physical WAL commit or rollback batch.
type PhysicalCommitInfo struct {
	GroupCommitSize    int
	DirtyPages         int
	DirtySpills        uint64
	CommitSyncDuration time.Duration
	Duration           time.Duration
	SchemaChanged      bool
	Committed          bool
	Err                error
}

// ReadTxStartInfo describes a snapshot read transaction beginning.
type ReadTxStartInfo struct {
	SnapshotLSN uint64
}

// ReadTxDoneInfo summarizes a completed snapshot read transaction.
type ReadTxDoneInfo struct {
	SnapshotLSN      uint64
	LifetimeDuration time.Duration
	Err              error
}

// LifecycleStartInfo describes a database lifecycle operation starting.
type LifecycleStartInfo struct {
	Op   string
	Mode string
}

// LifecycleDoneInfo summarizes a completed database lifecycle operation.
type LifecycleDoneInfo struct {
	Op                 string
	Mode               string
	Duration           time.Duration
	BlockedByReaderLSN uint64
	PagesCopied        uint32
	WALResetBytes      int64
	WALFramesReplayed  uint64
	SyncDuration       time.Duration
	Err                error
}

// TraceHooks configures optional observability callbacks for WithTraceHooks.
//
// Important: OnCommit is invoked synchronously while holding the physical pager
// write lock; implementations must not block on locks or re-enter write or
// restart-checkpoint operations on the same *DB.
type TraceHooks struct {
	OnQueryStart     func(ctx context.Context, info QueryStartInfo) context.Context
	OnQueryDone      func(ctx context.Context, info QueryDoneInfo)
	OnWriteTxStart   func(ctx context.Context, info WriteTxStartInfo) context.Context
	OnWriteTxDone    func(ctx context.Context, info WriteTxDoneInfo)
	OnCommit         func(ctx context.Context, info PhysicalCommitInfo)
	OnReadTxStart    func(ctx context.Context, info ReadTxStartInfo) context.Context
	OnReadTxDone     func(ctx context.Context, info ReadTxDoneInfo)
	OnLifecycleStart func(ctx context.Context, info LifecycleStartInfo) context.Context
	OnLifecycleDone  func(ctx context.Context, info LifecycleDoneInfo)
}

func (h TraceHooks) isZero() bool {
	return h.OnQueryStart == nil &&
		h.OnQueryDone == nil &&
		h.OnWriteTxStart == nil &&
		h.OnWriteTxDone == nil &&
		h.OnCommit == nil &&
		h.OnReadTxStart == nil &&
		h.OnReadTxDone == nil &&
		h.OnLifecycleStart == nil &&
		h.OnLifecycleDone == nil
}

// WithTraceHooks installs optional span and lifecycle callbacks on the database.
// Passing an all-nil TraceHooks adds zero runtime allocation overhead.
func WithTraceHooks(hooks TraceHooks) Option {
	return optionFunc(func(cfg *db.Options) error {
		if hooks.isZero() {
			cfg.TraceHooks = nil
			return nil
		}
		h := &db.TraceHooks{}
		if hooks.OnQueryStart != nil {
			fn := hooks.OnQueryStart
			h.OnQueryStart = func(ctx context.Context, info db.QueryStartInfo) context.Context {
				return fn(ctx, QueryStartInfo(info))
			}
		}
		if hooks.OnQueryDone != nil {
			fn := hooks.OnQueryDone
			h.OnQueryDone = func(ctx context.Context, info db.QueryDoneInfo) {
				fn(ctx, QueryDoneInfo{
					Query:                 info.Query,
					OpenDuration:          info.OpenDuration,
					ExecActiveDuration:    info.ExecActiveDuration,
					TotalLifetimeDuration: info.TotalLifetimeDuration,
					Rows:                  info.Rows,
					PagesRead:             info.PagesRead,
					PeakWorkMemBytes:      info.PeakWorkMemBytes,
					PlanCacheHit:          info.PlanCacheHit,
					Err:                   mapError(info.Err),
				})
			}
		}
		if hooks.OnWriteTxStart != nil {
			fn := hooks.OnWriteTxStart
			h.OnWriteTxStart = func(ctx context.Context, info db.WriteTxStartInfo) context.Context {
				return fn(ctx, WriteTxStartInfo(info))
			}
		}
		if hooks.OnWriteTxDone != nil {
			fn := hooks.OnWriteTxDone
			h.OnWriteTxDone = func(ctx context.Context, info db.WriteTxDoneInfo) {
				fn(ctx, WriteTxDoneInfo{
					Mode:               info.Mode,
					LockWaitDuration:   info.LockWaitDuration,
					WorkDuration:       info.WorkDuration,
					SavepointRollbacks: info.SavepointRollbacks,
					Err:                mapError(info.Err),
				})
			}
		}
		if hooks.OnCommit != nil {
			fn := hooks.OnCommit
			h.OnCommit = func(ctx context.Context, info db.PhysicalCommitInfo) {
				fn(ctx, PhysicalCommitInfo{
					GroupCommitSize:    info.GroupCommitSize,
					DirtyPages:         info.DirtyPages,
					DirtySpills:        info.DirtySpills,
					CommitSyncDuration: info.CommitSyncDuration,
					Duration:           info.Duration,
					SchemaChanged:      info.SchemaChanged,
					Committed:          info.Committed,
					Err:                mapError(info.Err),
				})
			}
		}
		if hooks.OnReadTxStart != nil {
			fn := hooks.OnReadTxStart
			h.OnReadTxStart = func(ctx context.Context, info db.ReadTxStartInfo) context.Context {
				return fn(ctx, ReadTxStartInfo(info))
			}
		}
		if hooks.OnReadTxDone != nil {
			fn := hooks.OnReadTxDone
			h.OnReadTxDone = func(ctx context.Context, info db.ReadTxDoneInfo) {
				fn(ctx, ReadTxDoneInfo{
					SnapshotLSN:      info.SnapshotLSN,
					LifetimeDuration: info.LifetimeDuration,
					Err:              mapError(info.Err),
				})
			}
		}
		if hooks.OnLifecycleStart != nil {
			fn := hooks.OnLifecycleStart
			h.OnLifecycleStart = func(ctx context.Context, info db.LifecycleStartInfo) context.Context {
				return fn(ctx, LifecycleStartInfo(info))
			}
		}
		if hooks.OnLifecycleDone != nil {
			fn := hooks.OnLifecycleDone
			h.OnLifecycleDone = func(ctx context.Context, info db.LifecycleDoneInfo) {
				fn(ctx, LifecycleDoneInfo{
					Op:                 info.Op,
					Mode:               info.Mode,
					Duration:           info.Duration,
					BlockedByReaderLSN: info.BlockedByReaderLSN,
					PagesCopied:        info.PagesCopied,
					WALResetBytes:      info.WALResetBytes,
					WALFramesReplayed:  info.WALFramesReplayed,
					SyncDuration:       info.SyncDuration,
					Err:                mapError(info.Err),
				})
			}
		}
		cfg.TraceHooks = h
		return nil
	})
}
