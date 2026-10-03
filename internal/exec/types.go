package exec

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrConstraintViolation indicates a primary key or not-null constraint violation.
var ErrConstraintViolation = errors.New("zenithdb: constraint violation")

// ErrInvalidOperation indicates an unsupported operation (e.g. whole-composite index).
var ErrInvalidOperation = errors.New("zenithdb: invalid operation")

// ErrNoPageAllocator indicates a heap insert needed an overflow page but the
// table has no page allocator configured.
var ErrNoPageAllocator = errors.New("zenithdb: no page allocator configured for heap overflow")

// ErrTypeMismatch indicates incompatible types in expressions or DML.
var ErrTypeMismatch = errors.New("zenithdb: type mismatch")

// ErrInvalidEnumLabel indicates a label that does not belong to the declared enum.
var ErrInvalidEnumLabel = errors.New("zenithdb: invalid enum label")

// ErrUnimplemented indicates a construct the backend cannot execute yet. It is
// the boundary gate for abstract types that have no concrete storage encoding.
var ErrUnimplemented = errors.New("zenithdb: not implemented")

// Tuple represents a data row passing through Volcano execution operators.
type Tuple struct {
	RowID  page.RowID
	Values []any
}

// TupleValue is a first-class tuple value produced by a tuple literal. Fields
// are ordered; Name is empty for a positional field.
type TupleValue struct {
	Fields []TupleFieldValue
}

// TupleFieldValue is one field of a TupleValue.
type TupleFieldValue struct {
	Name  string
	Value any
}

// RangeValue is a first-class range value (PRQL's `start..end`), inclusive on
// both ends. Either bound may be absent, giving an open range.
type RangeValue struct {
	Start    any
	End      any
	HasStart bool
	HasEnd   bool
}

// Contains reports whether v falls within the range (inclusive). A NULL value
// is never contained.
func (r *RangeValue) Contains(v any) bool {
	if r == nil || isNullValue(v) {
		return false
	}
	if r.HasStart && compareValues(v, r.Start) < 0 {
		return false
	}
	if r.HasEnd && compareValues(v, r.End) > 0 {
		return false
	}
	return true
}

// Operator is the Volcano-style iterator interface (Open/Init, Next, Close).
type Operator interface {
	// Init initializes or resets the operator.
	Init(ctx context.Context) error

	// Next returns the next tuple, or io.EOF when exhausted.
	Next(ctx context.Context) (*Tuple, error)

	// Close releases any resources held by the operator.
	Close() error

	// Schema returns the ordered column names produced by this operator.
	Schema() []string
}

// IndexMeta describes a secondary or primary key index on a table.
type IndexMeta struct {
	Name     string
	Column   string
	IsUnique bool
}

// ColumnMeta describes nullability and constraint metadata for a table column.
type ColumnMeta struct {
	Name            string
	TypeID          encoding.TypeID
	IsNullable      bool
	IsPrimary       bool
	EnumValues      []string
	CompositeFields []catalog.CompositeField
}

// KeyMeta narrows the column to the typed facts the index layer's key
// encoder needs: resolution has already produced the leaf, so composite
// fields and constraint flags are irrelevant to encoding.
func (c ColumnMeta) KeyMeta() index.KeyMeta {
	return index.KeyMeta{Name: c.Name, TypeID: c.TypeID, EnumValues: c.EnumValues}
}

// TableData holds schema, rows, and indexes for in-memory or scanned table data.
type TableData struct {
	mu         *sync.RWMutex
	Schema     []string
	ColumnMeta []ColumnMeta
	Rows       [][]any
	Indexes    []IndexMeta
	RootPageID uint32

	// Heaps is the table's heap page chain in order; Heaps[0] is the root page
	// whose ID mirrors RootPageID. Pages beyond the first are overflow pages
	// allocated when a full page cannot hold a new row. HeapIDs parallels
	// Heaps for durable addressing.
	Heaps   []*page.SlottedPage
	HeapIDs []uint32

	// IndexTrees holds the live multi-page index tree for each index on this
	// table, keyed by index name. Trees are created by a transactional index
	// build and maintained by DML; the durable identity of an index is its
	// catalog IndexID, persisted in sys_indexes with the tree's head page.
	IndexTrees map[string]*index.Tree

	heapAlloc func() (uint32, error) // overflow allocator; injected for file-backed tables
}

// heapLast returns the last page of the heap chain, creating the root page
// when the chain is empty.
func (t *TableData) heapLast() *page.SlottedPage {
	if len(t.Heaps) == 0 {
		heap := page.NewSlottedPage(page.PageTypeHeap)
		t.Heaps = []*page.SlottedPage{heap}
		t.HeapIDs = []uint32{t.RootPageID}
	}
	return t.Heaps[len(t.Heaps)-1]
}

// heapAppendPayloads appends serialized payloads to the heap chain, overflow-
// allocating a new page through the chain's allocator when the last page is
// full. Returns the positions of touched pages (indices into Heaps) so the
// caller can frame each with its own page ID. A page whose next-page pointer
// was rewired to reach a fresh overflow page counts as touched: its image
// changed even though no payload landed on it, and a missing frame would
// make replay restore a chain truncated before the overflow.
func (t *TableData) heapAppendPayloads(payloads [][]byte) ([]uint16, error) {
	touched := make([]uint16, 0, len(payloads))
	framed := make(map[uint16]bool, len(payloads))
	mark := func(pos uint16) {
		if !framed[pos] {
			framed[pos] = true
			touched = append(touched, pos)
		}
	}
	for _, payload := range payloads {
		sp := t.heapLast()
		pos := uint16(len(t.Heaps) - 1)
		if _, err := sp.Insert(payload); err != nil {
			if !errors.Is(err, page.ErrPageFull) {
				return touched, err
			}
			if t.heapAlloc == nil {
				return touched, ErrNoPageAllocator
			}
			newID, aerr := t.heapAlloc()
			if aerr != nil {
				return touched, fmt.Errorf("allocate heap page: %w", aerr)
			}
			overflow := page.NewSlottedPage(page.PageTypeHeap)
			overflow.SetNextPageID(0)
			sp.SetNextPageID(page.ID(newID))
			mark(pos)
			t.Heaps = append(t.Heaps, overflow)
			t.HeapIDs = append(t.HeapIDs, newID)
			pos = uint16(len(t.Heaps) - 1)
			if _, err := t.Heaps[pos].Insert(payload); err != nil {
				return touched, err
			}
		}
		mark(pos)
	}
	return touched, nil
}

// heapReplaceAll clears the heap chain and refills it from the given
// payloads. Used by update and delete rebuilds, which rewrite row positions
// wholesale; callers frame every page of the chain afterwards, so no touched
// positions are returned.
func (t *TableData) heapReplaceAll(payloads [][]byte) error {
	for i := range t.Heaps {
		if err := t.Heaps[i].Clear(); err != nil {
			return err
		}
	}
	_, err := t.heapAppendPayloads(payloads)
	return err
}

// SetHeapAllocator injects the overflow-page allocator for file-backed tables.
func (t *TableData) SetHeapAllocator(alloc func() (uint32, error)) {
	t.heapAlloc = alloc
}

// NewTableData creates an initialized TableData instance with thread-safe locking.
func NewTableData(schema []string) *TableData {
	return &TableData{
		mu:         new(sync.RWMutex),
		Schema:     schema,
		IndexTrees: make(map[string]*index.Tree),
	}
}

// NewTableDataWithMeta creates an initialized TableData instance with column metadata.
func NewTableDataWithMeta(schema []string, meta []ColumnMeta) *TableData {
	return &TableData{
		mu:         new(sync.RWMutex),
		Schema:     schema,
		ColumnMeta: meta,
		IndexTrees: make(map[string]*index.Tree),
	}
}

// ReadLock acquires a read lock on the table data.
func (t *TableData) ReadLock() {
	if t != nil && t.mu != nil {
		t.mu.RLock()
	}
}

// ReadUnlock releases a read lock on the table data.
func (t *TableData) ReadUnlock() {
	if t != nil && t.mu != nil {
		t.mu.RUnlock()
	}
}

// WriteLock acquires a write lock on the table data.
func (t *TableData) WriteLock() {
	if t != nil && t.mu != nil {
		t.mu.Lock()
	}
}

// WriteUnlock releases a write lock on the table data.
func (t *TableData) WriteUnlock() {
	if t != nil && t.mu != nil {
		t.mu.Unlock()
	}
}

// TableProvider provides schema and row access for table scans.
type TableProvider interface {
	GetTable(name string) (*TableData, error)
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
