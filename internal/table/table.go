// Package table owns physical table storage: a table's schema and column
// metadata, its slotted-page heap chain, and its secondary index trees. Query
// execution (internal/exec) consumes tables through the Provider interface
// and never manipulates storage directly.
package table

import (
	"sync"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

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

// Table holds schema, column metadata, the heap page chain, and index trees for
// a table. Row data lives only in the heap pages resident in the buffer pool;
// the table holds no in-memory row array.
type Table struct {
	mu         *sync.RWMutex
	Schema     []string
	ColumnMeta []ColumnMeta
	Indexes    []IndexMeta
	RootPageID uint32

	// HeapPageIDs is the table's heap page chain in order; HeapPageIDs[0] is the
	// root page whose ID mirrors RootPageID. Pages beyond the first are overflow
	// pages allocated when a full page cannot hold a new row. The page bytes
	// live in the buffer pool (see SetPool).
	HeapPageIDs []page.ID

	// IndexTrees holds the live multi-page index tree for each index on this
	// table, keyed by index name. Trees are created by a transactional index
	// build and maintained by DML; the durable identity of an index is its
	// catalog IndexID, persisted in sys_indexes with the tree's head page.
	IndexTrees map[string]*index.Tree

	// virtual marks a synthetic, non-durable table (information_schema views and
	// test fixtures) whose rows are held in virtualRows rather than the heap
	// chain. Physical tables leave virtual false and store rows in heap pages.
	virtual     bool
	virtualRows [][]any

	pool      *buffer.Pool           // page cache backing the heap chain
	heapAlloc func() (uint32, error) // overflow allocator; injected for file-backed tables
}

// NewTable creates an initialized Table instance with thread-safe locking.
func NewTable(schema []string) *Table {
	return &Table{
		mu:         new(sync.RWMutex),
		Schema:     schema,
		IndexTrees: make(map[string]*index.Tree),
	}
}

// NewTableWithMeta creates an initialized Table instance with column metadata.
func NewTableWithMeta(schema []string, meta []ColumnMeta) *Table {
	return &Table{
		mu:         new(sync.RWMutex),
		Schema:     schema,
		ColumnMeta: meta,
		IndexTrees: make(map[string]*index.Tree),
	}
}

// NewVirtualTable creates a synthetic, non-durable table whose rows are held in
// memory. It backs information_schema views and test fixtures; physical tables
// use NewTable or NewTableWithMeta and store their rows in heap pages.
func NewVirtualTable(schema []string, rows [][]any) *Table {
	return &Table{
		mu:          new(sync.RWMutex),
		Schema:      schema,
		virtual:     true,
		virtualRows: rows,
		IndexTrees:  make(map[string]*index.Tree),
	}
}

// ReadLock acquires a read lock on the table.
func (t *Table) ReadLock() {
	if t != nil && t.mu != nil {
		t.mu.RLock()
	}
}

// ReadUnlock releases a read lock on the table.
func (t *Table) ReadUnlock() {
	if t != nil && t.mu != nil {
		t.mu.RUnlock()
	}
}

// WriteLock acquires a write lock on the table.
func (t *Table) WriteLock() {
	if t != nil && t.mu != nil {
		t.mu.Lock()
	}
}

// WriteUnlock releases a write lock on the table.
func (t *Table) WriteUnlock() {
	if t != nil && t.mu != nil {
		t.mu.Unlock()
	}
}

// Provider provides schema and row access for table scans.
type Provider interface {
	GetTable(name string) (*Table, error)
}
