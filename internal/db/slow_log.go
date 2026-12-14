package db

import (
	"context"
	"errors"
	"sync"
	"time"

	"ghala.dev/internal/prql"
)

// MaxSlowQueryLogCapacity is the upper bound enforced on SlowQueryCapacity.
const MaxSlowQueryLogCapacity = 4096

// SlowQueryEntry captures metadata for a slow or errored statement in the engine ring buffer.
type SlowQueryEntry struct {
	TimestampUTC     time.Time
	ActiveDuration   time.Duration
	TotalLifetime    time.Duration
	StmtKind         string
	PlanCacheHit     bool
	Rows             int64
	PagesRead        int64
	PeakWorkMemBytes int64
	ErrorCode        string
	Query            string
}

type slowQueryLog struct {
	threshold time.Duration
	cap       int

	mu      sync.Mutex
	entries []SlowQueryEntry
	head    int
	count   int
}

func newSlowQueryLog(threshold time.Duration, capacity int) *slowQueryLog {
	if capacity <= 0 {
		return nil
	}
	return &slowQueryLog{
		threshold: threshold,
		cap:       capacity,
		entries:   make([]SlowQueryEntry, capacity),
	}
}

func (l *slowQueryLog) maybeRecord(
	now time.Time,
	activeDur, totalDur time.Duration,
	stmtKind string,
	cacheHit bool,
	rows, pagesRead, peakMem int64,
	err error,
	normQuery, rawQuery string,
) {
	if l == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	isErr := err != nil
	if !isErr && activeDur < l.threshold {
		return
	}
	if normQuery == "" {
		normQuery = prql.NormalizeQuery(rawQuery)
	}
	var errCode string
	if isErr {
		if errors.Is(err, context.DeadlineExceeded) {
			errCode = "timeout"
		} else {
			errCode = redactedErrorCategory(err)
		}
	}
	if activeDur < 0 {
		activeDur = 0
	}
	if totalDur < activeDur {
		totalDur = activeDur
	}

	entry := SlowQueryEntry{
		TimestampUTC:     now.UTC(),
		ActiveDuration:   activeDur,
		TotalLifetime:    totalDur,
		StmtKind:         stmtKind,
		PlanCacheHit:     cacheHit,
		Rows:             rows,
		PagesRead:        pagesRead,
		PeakWorkMemBytes: peakMem,
		ErrorCode:        errCode,
		Query:            normQuery,
	}

	l.mu.Lock()
	idx := (l.head + l.count) % l.cap
	if l.count == l.cap {
		l.entries[l.head] = entry
		l.head = (l.head + 1) % l.cap
	} else {
		l.entries[idx] = entry
		l.count++
	}
	l.mu.Unlock()
}

func (l *slowQueryLog) snapshot() []SlowQueryEntry {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.count == 0 {
		return nil
	}
	out := make([]SlowQueryEntry, l.count)
	for i := range l.count {
		out[i] = l.entries[(l.head+i)%l.cap]
	}
	return out
}
