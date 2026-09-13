package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"sync"

	"zenithdb/page"
	"zenithdb/wal"
)

// Op enumerates deferred index change operations.
type Op uint8

const (
	// IndexOpInsert marks an index entry insertion.
	IndexOpInsert Op = 1

	// IndexOpDelete marks an index entry deletion.
	IndexOpDelete Op = 2
)

// ErrInvalidIndexChange indicates an index change buffer is malformed.
var ErrInvalidIndexChange = errors.New("invalid index change encoding")

var (
	// ErrInvalidTxID indicates a transaction ID of 0 was provided for commit.
	ErrInvalidTxID = errors.New("invalid transaction ID: must be non-zero")

	// ErrTransactionMismatch indicates the commit txID does not match the active queue txID.
	ErrTransactionMismatch = errors.New("transaction ID mismatch in index queue")
)

// Change represents a single deferred index operation (SPEC.md Section 4).
//
// Binary encoding (used in WAL Index Change Frames, Type 5):
//   - Bytes 0:     uint8 operation (1 = Insert, 2 = Delete)
//   - Bytes 1-2:   uint16 key length
//   - Bytes 3..:   key bytes
//   - Last 8:      RowID
type Change struct {
	Op    Op
	Key   []byte
	RowID page.RowID
}

// EncodedSize returns the serialized size in bytes of this index change.
func (ic *Change) EncodedSize() int {
	return 1 + 2 + len(ic.Key) + page.RowIDSize
}

// Encode serializes the index change into dst with zero allocations.
func (ic *Change) Encode(dst []byte) error {
	if len(ic.Key) > math.MaxUint16 {
		return ErrInvalidIndexChange
	}
	if len(dst) < ic.EncodedSize() {
		return ErrInvalidIndexChange
	}
	dst[0] = byte(ic.Op)
	//nolint:gosec // guarded by the len(ic.Key) > math.MaxUint16 check above
	binary.LittleEndian.PutUint16(dst[1:3], uint16(len(ic.Key)))
	copy(dst[3:3+len(ic.Key)], ic.Key)
	_ = ic.RowID.Encode(dst[3+len(ic.Key):])
	return nil
}

// Decode deserializes an index change from src.
func (ic *Change) Decode(src []byte) error {
	if len(src) < 1+2+page.RowIDSize {
		return ErrInvalidIndexChange
	}
	op := Op(src[0])
	if op != IndexOpInsert && op != IndexOpDelete {
		return ErrInvalidIndexChange
	}
	keyLen := int(binary.LittleEndian.Uint16(src[1:3]))
	if len(src) < 1+2+keyLen+page.RowIDSize {
		return ErrInvalidIndexChange
	}
	ic.Op = op
	ic.Key = src[3 : 3+keyLen]
	ic.RowID, _ = page.DecodeRowID(src[3+keyLen:])
	return nil
}

// DeferredIndexQueue manages deferred secondary index changes (SPEC.md Section 4).
//
// Uncommitted changes are held in the per-transaction session queue; on commit they move to
// the global committed queue (visible to all readers until flushed to the B+Tree). Each
// enqueue is logged to the WAL as an Index Change Frame (Type 5) for crash recovery.
type DeferredIndexQueue struct {
	mu             sync.Mutex
	wal            *wal.Writer
	txID           uint32
	sessionQueue   []Change
	committedQueue []Change
}

// NewDeferredIndexQueue creates a deferred index queue bound to the given WAL writer.
func NewDeferredIndexQueue(w *wal.Writer) *DeferredIndexQueue {
	return &DeferredIndexQueue{
		wal:            w,
		sessionQueue:   make([]Change, 0, 16),
		committedQueue: make([]Change, 0, 16),
	}
}

// SetTxID sets the active transaction ID for subsequent enqueued index changes.
func (q *DeferredIndexQueue) SetTxID(txID uint32) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.txID = txID
}

// TxID returns the active transaction ID.
func (q *DeferredIndexQueue) TxID() uint32 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.txID
}

// SessionCount returns the number of uncommitted session changes.
func (q *DeferredIndexQueue) SessionCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.sessionQueue)
}

// CommittedCount returns the number of committed-but-unflushed changes.
func (q *DeferredIndexQueue) CommittedCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.committedQueue)
}

// PendingCount returns the total number of pending (session + committed) changes.
func (q *DeferredIndexQueue) PendingCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.sessionQueue) + len(q.committedQueue)
}

// GetSession returns the session change at the given index.
func (q *DeferredIndexQueue) GetSession(i int) (Change, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if i < 0 || i >= len(q.sessionQueue) {
		return Change{}, false
	}
	return q.sessionQueue[i], true
}

// GetCommitted returns the committed change at the given index.
func (q *DeferredIndexQueue) GetCommitted(i int) (Change, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if i < 0 || i >= len(q.committedQueue) {
		return Change{}, false
	}
	return q.committedQueue[i], true
}

// enqueue appends an index change to the session queue and logs it to the WAL as an
// Index Change Frame (Type 5). The caller must hold q.mu.
func (q *DeferredIndexQueue) enqueue(txID uint32, op Op, key []byte, rowID page.RowID) error {
	ic := Change{Op: op, Key: key, RowID: rowID}

	// Log to WAL as an Index Change Frame (Type 5)
	payload := make([]byte, ic.EncodedSize())
	if err := ic.Encode(payload); err != nil {
		return err
	}
	frame := wal.NewFrame(0, txID, wal.InvalidPageIDMarker, wal.FrameTypeIndexChange, len(payload))
	if _, err := q.wal.AppendFrame(frame, payload); err != nil {
		return err
	}

	q.sessionQueue = append(q.sessionQueue, ic)
	return nil
}

// EnqueueInsert appends an index insertion to the session queue.
func (q *DeferredIndexQueue) EnqueueInsert(key []byte, rowID page.RowID) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.enqueue(q.txID, IndexOpInsert, key, rowID)
}

// EnqueueInsertTx appends an index insertion to the session queue with an explicit TxID.
func (q *DeferredIndexQueue) EnqueueInsertTx(txID uint32, key []byte, rowID page.RowID) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.txID = txID
	return q.enqueue(txID, IndexOpInsert, key, rowID)
}

// EnqueueDelete appends an index deletion to the session queue.
func (q *DeferredIndexQueue) EnqueueDelete(key []byte, rowID page.RowID) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.enqueue(q.txID, IndexOpDelete, key, rowID)
}

// EnqueueDeleteTx appends an index deletion to the session queue with an explicit TxID.
func (q *DeferredIndexQueue) EnqueueDeleteTx(txID uint32, key []byte, rowID page.RowID) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.txID = txID
	return q.enqueue(txID, IndexOpDelete, key, rowID)
}

// Commit moves all uncommitted session changes to the global committed queue.
// It verifies that txID is non-zero and matches the active transaction ID if one was set.
func (q *DeferredIndexQueue) Commit(txID uint32) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	if txID == 0 {
		return ErrInvalidTxID
	}
	if q.txID != 0 && q.txID != txID {
		return ErrTransactionMismatch
	}

	q.committedQueue = append(q.committedQueue, q.sessionQueue...)
	q.sessionQueue = make([]Change, 0, 16)
	q.txID = 0
	return nil
}

// Rollback discards all uncommitted session changes.
func (q *DeferredIndexQueue) Rollback() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sessionQueue = make([]Change, 0, 16)
	q.txID = 0
	return nil
}

// Flush clears the global committed queue after the changes have been applied to the B+Tree.
func (q *DeferredIndexQueue) Flush() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.committedQueue = make([]Change, 0, 16)
	return nil
}

// Lookup returns the effective (rowID, found) state for a key, merging the B+Tree leaf scan
// result with pending deferred index changes (SPEC.md Section 4, Read-Your-Writes Guarantee).
//
// The session queue (uncommitted, per-transaction) takes precedence over the committed queue,
// which takes precedence over the B+Tree base state. The most recent operation for a key wins.
func (q *DeferredIndexQueue) Lookup(key []byte, treeRowID page.RowID, treeFound bool) (page.RowID, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	found := treeFound
	rowID := treeRowID

	// Apply committed queue operations (in chronological order).
	for _, ic := range q.committedQueue {
		if bytes.Equal(ic.Key, key) {
			if ic.Op == IndexOpInsert {
				found = true
				rowID = ic.RowID
			} else {
				found = false
			}
		}
	}

	// Apply session queue operations last (highest precedence for the owning transaction).
	for _, ic := range q.sessionQueue {
		if bytes.Equal(ic.Key, key) {
			if ic.Op == IndexOpInsert {
				found = true
				rowID = ic.RowID
			} else {
				found = false
			}
		}
	}

	return rowID, found
}
