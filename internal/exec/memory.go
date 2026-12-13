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

// Remaining returns the minimum headroom in bytes across a and all bounded ancestors,
// or math.MaxInt64 if every account in the chain is unlimited.
func (a *MemoryAccount) Remaining() int64 {
	rem := int64(math.MaxInt64)
	for cur := a; cur != nil; cur = cur.parent {
		if cur.unlimited {
			continue
		}
		avail := max(cur.limit-cur.used.Load(), 0)
		if avail < rem {
			rem = avail
		}
	}
	return rem
}

const defaultMemBatchMax int64 = 64 << 10

// MemoryBatcher amortizes atomic MemoryAccount updates for a single operator
// while keeping slack tightly capped so small WorkMem budgets never false-fail.
type MemoryBatcher struct {
	acct     *MemoryAccount
	reserved int64
	used     int64
}

// Init resets the batcher to track reservations against acct.
func (b *MemoryBatcher) Init(acct *MemoryAccount) {
	b.acct = acct
	b.reserved = 0
	b.used = 0
}

// Reserve accounts for bytes, batching atomic updates against b.acct when headroom allows.
func (b *MemoryBatcher) Reserve(bytes int64) error {
	if bytes == 0 {
		return nil
	}
	if bytes < 0 {
		return fmt.Errorf("%w: negative memory reserve %d", ErrInvalidArgument, bytes)
	}
	if bytes <= b.reserved-b.used {
		b.used += bytes
		return nil
	}
	need := bytes - (b.reserved - b.used)
	if b.acct == nil {
		b.reserved += need
		b.used += bytes
		return nil
	}

	rem := b.acct.Remaining()
	var slack int64
	if rem > need {
		ramp := max(b.used/4, 1024)
		slack = min(defaultMemBatchMax, min(ramp, (rem-need)/4))
	}
	granted := need + slack
	if err := b.acct.Reserve(granted); err != nil {
		if slack > 0 && errors.Is(err, ErrMemoryLimitExceeded) {
			granted = need
			if exactErr := b.acct.Reserve(granted); exactErr != nil {
				return exactErr
			}
		} else {
			return err
		}
	}
	b.reserved += granted
	b.used += bytes
	return nil
}

// Reallocate adjusts a batched allocation from oldBytes to newBytes.
func (b *MemoryBatcher) Reallocate(oldBytes, newBytes int64) error {
	if oldBytes < 0 || newBytes < 0 {
		return fmt.Errorf("%w: negative reallocation (%d -> %d)", ErrInvalidArgument, oldBytes, newBytes)
	}
	if newBytes == oldBytes {
		return nil
	}
	if newBytes > oldBytes {
		return b.Reserve(newBytes - oldBytes)
	}
	b.Release(oldBytes - newBytes)
	return nil
}

// Release releases bytes back to the batcher and returns excessive slack to b.acct.
func (b *MemoryBatcher) Release(bytes int64) {
	if bytes <= 0 {
		return
	}
	b.used = max(b.used-bytes, 0)
	if b.reserved-b.used > 2*defaultMemBatchMax {
		target := b.used + defaultMemBatchMax
		excess := b.reserved - target
		if b.acct != nil && excess > 0 {
			b.acct.Release(excess)
		}
		b.reserved = target
	}
}

// FlushUnused returns unconsumed batched slack to b.acct.
func (b *MemoryBatcher) FlushUnused() {
	if b.reserved > b.used {
		excess := b.reserved - b.used
		if b.acct != nil {
			b.acct.Release(excess)
		}
		b.reserved = b.used
	}
}

// ReleaseAll returns all reserved bytes to b.acct and resets the batcher.
func (b *MemoryBatcher) ReleaseAll() {
	if b.reserved > 0 && b.acct != nil {
		b.acct.Release(b.reserved)
	}
	b.reserved = 0
	b.used = 0
}

// Used returns the logical byte count currently held through the batcher.
func (b *MemoryBatcher) Used() int64 {
	return b.used
}
