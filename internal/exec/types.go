package exec

import (
	"context"
	"errors"
	"sync"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrConstraintViolation indicates a primary key or not-null constraint violation.
var ErrConstraintViolation = errors.New("zenithdb: constraint violation")

// ErrInvalidOperation indicates an unsupported operation (e.g. whole-composite index).
var ErrInvalidOperation = errors.New("zenithdb: invalid operation")

// Tuple represents a data row passing through Volcano execution operators.
type Tuple struct {
	RowID  page.RowID
	Values []any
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

// TableData holds schema, rows, and indexes for in-memory or scanned table data.
type TableData struct {
	mu         *sync.RWMutex
	Schema     []string
	ColumnMeta []ColumnMeta
	Rows       [][]any
	Indexes    []IndexMeta
	RootPageID uint32
	Page       *page.SlottedPage

	// IndexTrees holds the live B+Tree for each index on this table, keyed by
	// index name. Entries are created by a transactional index build and
	// maintained by DML; the durable identity of an index is its catalog
	// IndexID, persisted in sys_indexes with the tree's root page.
	IndexTrees map[string]*page.BTreePage
}

// GetSlottedPage returns or lazily initializes the underlying 8KB heap slotted page.
func (t *TableData) GetSlottedPage() *page.SlottedPage {
	if t.Page == nil {
		t.Page = page.NewSlottedPage(page.PageTypeHeap)
	}
	return t.Page
}

// NewTableData creates an initialized TableData instance with thread-safe locking.
func NewTableData(schema []string) *TableData {
	return &TableData{
		mu:         new(sync.RWMutex),
		Schema:     schema,
		IndexTrees: make(map[string]*page.BTreePage),
	}
}

// NewTableDataWithMeta creates an initialized TableData instance with column metadata.
func NewTableDataWithMeta(schema []string, meta []ColumnMeta) *TableData {
	return &TableData{
		mu:         new(sync.RWMutex),
		Schema:     schema,
		ColumnMeta: meta,
		IndexTrees: make(map[string]*page.BTreePage),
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
