package simvfs

import (
	"sync"
	"time"
)

var defaultStartTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Clock is a thread-safe monotonic virtual clock for deterministic simulation.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a virtual Clock initialized to start (or 2026-01-01 UTC if zero).
func NewClock(start time.Time) *Clock {
	if start.IsZero() {
		start = defaultStartTime
	}
	return &Clock{now: start}
}

// Now returns the current virtual time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the virtual clock forward by d. Non-positive durations are ignored.
func (c *Clock) Advance(d time.Duration) {
	if d <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Set advances the virtual clock to t if t is strictly after the current time.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.now) {
		c.now = t
	}
}
