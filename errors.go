// Package ghala provides the public embedded database API for Ghala.
package ghala

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/pager"
)

// Canonical sentinel errors surfaced by package ghala.
var (
	ErrLocked               = db.ErrLocked
	ErrReadOnly             = db.ErrReadOnly
	ErrClosed               = db.ErrClosed
	ErrCorrupt              = db.ErrCorrupt
	ErrUnsupportedFormat    = db.ErrUnsupportedFormat
	ErrInvalidKey           = db.ErrInvalidKey
	ErrKeyRotationRequired  = db.ErrKeyRotationRequired
	ErrUniqueViolation      = db.ErrUniqueViolation
	ErrForeignKeyViolation  = db.ErrForeignKeyViolation
	ErrCheckViolation       = db.ErrCheckViolation
	ErrNotNullViolation     = db.ErrNotNullViolation
	ErrMemoryLimitExceeded  = db.ErrMemoryLimitExceeded
	ErrBufferPoolExhausted  = db.ErrBufferPoolExhausted
	ErrWALSizeLimitExceeded = db.ErrWALSizeLimitExceeded
	ErrIndexKeyTooLarge     = db.ErrIndexKeyTooLarge
	ErrValueTooLarge        = db.ErrValueTooLarge
	ErrNotFound             = db.ErrNotFound
	ErrAlreadyExists        = db.ErrAlreadyExists
	ErrInvalidArgument      = db.ErrInvalidArgument
	ErrTxState              = db.ErrTxState
	ErrUnimplemented        = db.ErrUnimplemented
	ErrNoRows               = sql.ErrNoRows
)

// SyntaxError describes a PRQL lexical or parser syntax error with source location context.
type SyntaxError struct {
	Line    int
	Column  int
	Message string
	Source  string
	Err     error
}

// Error implements error.
func (e *SyntaxError) Error() string {
	if e.Line > 0 && e.Column > 0 {
		return fmt.Sprintf("syntax error at line %d, column %d: %s", e.Line, e.Column, e.Message)
	}
	if e.Message != "" {
		return "syntax error: " + e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "syntax error"
}

// Unwrap returns the underlying cause error.
func (e *SyntaxError) Unwrap() error {
	return e.Err
}

// SemanticError describes a PRQL semantic or planning diagnostic error.
type SemanticError struct {
	Message string
	Source  string
	Err     error
}

// Error implements error.
func (e *SemanticError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "semantic error"
}

// Unwrap returns the underlying cause error.
func (e *SemanticError) Unwrap() error {
	return e.Err
}

// NamedParam binds a Go value to a named PRQL parameter ($name).
type NamedParam struct {
	Name  string
	Value any
}

// CommitInfo reports metadata about a committed write transaction to CommitHook.
type CommitInfo struct {
	SchemaChanged bool
	Duration      time.Duration
}

// ExecResult summarizes the row mutation outcome of Exec or Session.Execute.
type ExecResult struct {
	RowsAffected int64
	LastInsertID int64
}

// VerifyReport summarizes page accounting and verified structures from Verify and VerifyFile.
type VerifyReport struct {
	TotalPages          uint32
	FreePages           int
	TablePages          int
	IndexPages          int
	ToastPages          int
	SchemaPages         int
	TextIndexPages      int
	VerifiedTables      int
	VerifiedIndexes     int
	VerifiedTextIndexes int
}

// PagerStats reports live buffer-pool, WAL, freelist, and reader telemetry.
type PagerStats struct {
	CacheHits            uint64
	CacheMisses          uint64
	CacheEvictions       uint64
	DirtySpills          uint64
	InPlaceSlotReuses    uint64
	WALFramesWritten     uint64
	WALFramesCommitted   uint64
	WALFramesReplayed    uint64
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

// MetricKind classifies a telemetry metric's behavior over time.
type MetricKind string

const (
	// KindCounter marks a monotonically increasing total.
	KindCounter MetricKind = "counter"
	// KindGauge marks a value that rises and falls with engine state.
	KindGauge MetricKind = "gauge"
)

// Metric is one named engine telemetry measurement.
type Metric struct {
	Name  string
	Value int64
	Kind  MetricKind
}

// Stats reports live storage, plan-cache, and engine telemetry statistics.
type Stats struct {
	Pager            PagerStats
	PlanCacheHits    uint64
	PlanCacheMisses  uint64
	PlanCacheEntries int
	Telemetry        []Metric
}

// DurabilityMode controls when committed WAL frames are flushed to OS cache or physical media.
type DurabilityMode uint8

const (
	// DurabilityProcessCrash keeps commits in memory/OS buffers without fsync.
	DurabilityProcessCrash DurabilityMode = iota
	// DurabilityOSCrash flushes committed WAL frames to OS buffers.
	DurabilityOSCrash
	// DurabilityPowerLoss flushes committed WAL frames with full physical barrier sync.
	DurabilityPowerLoss
)

// Valid reports whether m is a defined DurabilityMode.
func (m DurabilityMode) Valid() bool {
	return m <= DurabilityPowerLoss
}

// CheckpointMode controls WAL checkpointing and generation reset behavior.
type CheckpointMode uint8

const (
	// CheckpointPassive flushes safe committed WAL frames without blocking active readers.
	CheckpointPassive CheckpointMode = iota
	// CheckpointRestart drains active readers, checkpoints all frames, and resets the WAL generation.
	CheckpointRestart
)

// Valid reports whether m is a defined CheckpointMode.
func (m CheckpointMode) Valid() bool {
	return m <= CheckpointRestart
}

// CheckpointResult reports the outcome of a Checkpoint call.
type CheckpointResult struct {
	Mode              CheckpointMode
	SafeCommitLSN     uint64
	PagesCheckpointed uint32
	WALReset          bool
	WALGeneration     uint64
	WALSizeBytes      int64
}

// VerifyOptions configures structural database verification.
type VerifyOptions struct {
	MaxValueBytes uint32
}

// ColumnType describes a query result column.
type ColumnType struct {
	Name     string
	TypeName string
	Nullable bool
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if syn, ok := errors.AsType[*db.SyntaxError](err); ok && syn != nil {
		return &SyntaxError{
			Line:    syn.Line,
			Column:  syn.Column,
			Message: syn.Message,
			Source:  syn.Source,
			Err:     syn.Err,
		}
	}
	if sem, ok := errors.AsType[*db.SemanticError](err); ok && sem != nil {
		return &SemanticError{
			Message: sem.Message,
			Source:  sem.Source,
			Err:     sem.Err,
		}
	}
	return err
}

func convertVerifyReport(r db.VerifyReport) VerifyReport {
	return VerifyReport{
		TotalPages:          r.TotalPages,
		FreePages:           r.FreePages,
		TablePages:          r.TablePages,
		IndexPages:          r.IndexPages,
		ToastPages:          r.ToastPages,
		SchemaPages:         r.SchemaPages,
		TextIndexPages:      r.TextIndexPages,
		VerifiedTables:      r.VerifiedTables,
		VerifiedIndexes:     r.VerifiedIndexes,
		VerifiedTextIndexes: r.VerifiedTextIndexes,
	}
}

func convertExecResult(r db.ExecResult) ExecResult {
	return ExecResult{
		RowsAffected: r.RowsAffected,
		LastInsertID: r.LastInsertID,
	}
}

func convertPagerStats(p pager.Stats) PagerStats {
	return PagerStats{
		CacheHits:            p.CacheHits,
		CacheMisses:          p.CacheMisses,
		CacheEvictions:       p.CacheEvictions,
		DirtySpills:          p.DirtySpills,
		InPlaceSlotReuses:    p.InPlaceSlotReuses,
		WALFramesWritten:     p.WALFramesWritten,
		WALFramesCommitted:   p.WALFramesCommitted,
		WALFramesReplayed:    p.WALFramesReplayed,
		EncryptedPageWrites:  p.EncryptedPageWrites,
		WALSizeBytes:         p.WALSizeBytes,
		ActiveReaders:        p.ActiveReaders,
		PinnedFrames:         p.PinnedFrames,
		OldestReaderLSN:      p.OldestReaderLSN,
		OldestReaderAge:      p.OldestReaderAge,
		CheckpointsCompleted: p.CheckpointsCompleted,
		FreePagesAvailable:   p.FreePagesAvailable,
		FreePagesPending:     p.FreePagesPending,
	}
}

func convertStats(s db.Stats) Stats {
	var metrics []Metric
	if len(s.Telemetry) > 0 {
		metrics = make([]Metric, len(s.Telemetry))
		for i, m := range s.Telemetry {
			metrics[i] = Metric{
				Name:  m.Name,
				Value: m.Value,
				Kind:  MetricKind(m.Kind),
			}
		}
	}
	return Stats{
		Pager:            convertPagerStats(s.Pager),
		PlanCacheHits:    s.PlanCacheHits,
		PlanCacheMisses:  s.PlanCacheMisses,
		PlanCacheEntries: s.PlanCacheEntries,
		Telemetry:        metrics,
	}
}
