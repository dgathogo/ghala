// Package exec implements Ghala's vectorized execution runtime primitives,
// work-memory accounting, and columnar Chunk/Vector storage.
package exec

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"
)

// Execution runtime defaults.
const (
	DefaultWorkMemBytes int64 = 64 << 20
	DefaultBatchSize    int   = 1024
)

// Sentinel errors returned by internal/exec.
var (
	ErrMemoryLimitExceeded = errors.New("exec: work memory limit exceeded")
	ErrInvalidArgument     = errors.New("exec: invalid argument")
	ErrRowOutOfBounds      = errors.New("exec: row index out of bounds")
)

// MemoryAccount tracks concurrent hierarchical WorkMem byte reservations.
type MemoryAccount struct {
	limit     int64
	unlimited bool
	parent    *MemoryAccount
	used      atomic.Int64
	peak      atomic.Int64
}

// NewMemoryAccount creates a MemoryAccount capped at limit bytes (defaulting to
// DefaultWorkMemBytes when limit <= 0).
func NewMemoryAccount(limit int64, parent *MemoryAccount) *MemoryAccount {
	if limit <= 0 {
		limit = DefaultWorkMemBytes
	}
	return &MemoryAccount{
		limit:  limit,
		parent: parent,
	}
}

// NewUnlimitedMemoryAccount creates a MemoryAccount with no local byte cap
// while still propagating reservations to parent.
func NewUnlimitedMemoryAccount(parent *MemoryAccount) *MemoryAccount {
	return &MemoryAccount{
		unlimited: true,
		parent:    parent,
	}
}

// Reserve atomically reserves bytes in this account and any ancestor accounts.
func (a *MemoryAccount) Reserve(bytes int64) error {
	if bytes == 0 {
		return nil
	}
	if bytes < 0 {
		return fmt.Errorf("%w: negative memory reserve %d", ErrInvalidArgument, bytes)
	}
	if !a.unlimited && (bytes > a.limit || a.used.Load() > a.limit-bytes) {
		return ErrMemoryLimitExceeded
	}
	if a.parent != nil {
		if err := a.parent.Reserve(bytes); err != nil {
			return err
		}
	}
	for {
		cur := a.used.Load()
		if cur > math.MaxInt64-bytes {
			if a.parent != nil {
				a.parent.Release(bytes)
			}
			return ErrMemoryLimitExceeded
		}
		next := cur + bytes
		if !a.unlimited && next > a.limit {
			if a.parent != nil {
				a.parent.Release(bytes)
			}
			return ErrMemoryLimitExceeded
		}
		if a.used.CompareAndSwap(cur, next) {
			a.updatePeak(next)
			return nil
		}
	}
}

func (a *MemoryAccount) updatePeak(next int64) {
	for {
		curPeak := a.peak.Load()
		if next <= curPeak || a.peak.CompareAndSwap(curPeak, next) {
			return
		}
	}
}

// Release releases bytes from this account and any ancestor accounts.
func (a *MemoryAccount) Release(bytes int64) {
	if bytes <= 0 {
		return
	}
	var released int64
	for {
		cur := a.used.Load()
		if cur <= 0 {
			return
		}
		dec := min(bytes, cur)
		if a.used.CompareAndSwap(cur, cur-dec) {
			released = dec
			break
		}
	}
	if a.parent != nil && released > 0 {
		a.parent.Release(released)
	}
}

// Reallocate adjusts a reservation from oldBytes to newBytes atomically.
func (a *MemoryAccount) Reallocate(oldBytes, newBytes int64) error {
	if oldBytes < 0 || newBytes < 0 {
		return fmt.Errorf("%w: negative reallocation (%d -> %d)", ErrInvalidArgument, oldBytes, newBytes)
	}
	if newBytes == oldBytes {
		return nil
	}
	if newBytes > oldBytes {
		return a.Reserve(newBytes - oldBytes)
	}
	a.Release(oldBytes - newBytes)
	return nil
}

// Used returns the currently reserved byte count.
func (a *MemoryAccount) Used() int64 {
	return a.used.Load()
}

// Peak returns the high-water reserved byte count.
func (a *MemoryAccount) Peak() int64 {
	return a.peak.Load()
}

// Limit returns the byte cap of this account (0 when unlimited).
func (a *MemoryAccount) Limit() int64 {
	if a.unlimited {
		return 0
	}
	return a.limit
}
