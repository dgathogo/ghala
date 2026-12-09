// Package pager implements Ghala's Format v1 Clock buffer pool, MVCC WAL index,
// and ticketed page views.
package pager

import "errors"

// Sentinel errors returned by pager operations.
var (
	ErrClosed               = errors.New("pager: closed")
	ErrReadOnly             = errors.New("pager: read-only pager")
	ErrBusy                 = errors.New("pager: write gate is busy")
	ErrPagerBroken          = errors.New("pager: fenced after fatal I/O sync failure")
	ErrCorruptWAL           = errors.New("pager: corrupt write-ahead log")
	ErrWALMismatch          = errors.New("pager: write-ahead log does not match base file")
	ErrDatabaseFull         = errors.New("pager: maximum page count reached")
	ErrCounterExhausted     = errors.New("pager: monotonic 64-bit counter exhausted")
	ErrBufferPoolExhausted  = errors.New("pager: all eligible buffer pool frames are pinned")
	ErrInvalidPageID        = errors.New("pager: page ID out of bounds or unallocated")
	ErrPinnedPages          = errors.New("pager: transaction has conflicting or unreleased page pins")
	ErrTxClosed             = errors.New("pager: transaction already closed or managed by caller")
	ErrTxActive             = errors.New("pager: active transactions prevent close")
	ErrNoSuchSavepoint      = errors.New("pager: savepoint does not exist")
	ErrDoubleFree           = errors.New("pager: page already freed")
	ErrCorruptFreeList      = errors.New("pager: corrupt freelist")
	ErrWALSizeLimitExceeded = errors.New("pager: WAL size limit exceeded")
)
