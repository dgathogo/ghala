// Package table owns physical table storage: a table's schema and column
// metadata, its slotted-page heap chain, and its secondary index trees. Query
// execution (internal/exec) consumes tables through the View interface (the
// single data path) and never manipulates storage directly.
package table

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// IndexMeta describes a secondary or primary key index on a table. Columns
// lists the indexed column or dotted leaf paths in key order; a single-column
// index has one entry.
type IndexMeta struct {
	Name    string
	Columns []string
	// IsUnique marks a tree-enforced unique index: the write path re-checks the
	// tree so a duplicate key is rejected. It does not cover the implicit
	// primary-key index, which is built non-unique (its uniqueness is enforced by
	// the primary-key path). For the planner's "at most one row per full key"
	// question use KeyUnique, which also covers the primary key.
	IsUnique bool
	// IsText marks a full-text (trigram) index over one or more text columns.
	// Its tree holds one entry per (column ordinal, trigram, row) triple rather
	// than one key per row.
	IsText bool
}

// KeyUnique reports whether the index's full key is distinct across rows, so a
// full-key lookup yields at most one row. It is true for a tree-enforced unique
// index and for an index whose columns are exactly the table's primary-key
// columns: the primary-key path enforces that uniqueness even though the
// implicit primary-key index is built non-unique (see IsUnique). A full-text
// index, an index without columns, and a proper prefix or superset of the
// primary key are not unique. cols is the table's column metadata.
func (m IndexMeta) KeyUnique(cols []ColumnMeta) bool {
	if m.IsText || len(m.Columns) == 0 {
		return false
	}
	if m.IsUnique {
		return true
	}
	pk := primaryKeyCols(cols)
	if len(pk) == 0 || len(pk) != len(m.Columns) {
		return false
	}
	for _, c := range m.Columns {
		matched := false
		for _, i := range pk {
			if strings.EqualFold(cols[i].Name, c) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// ColumnMeta describes nullability and constraint metadata for a table column.
type ColumnMeta struct {
	Name       string
	TypeID     encoding.TypeID
	IsNullable bool
	IsPrimary  bool
	// IsAutoIncrement marks an identity column: an insert that omits it has
	// the engine generate the next value.
	IsAutoIncrement bool
	// EnumValues lists the member labels in declaration order (the physical
	// value index ordering used for validation and display).
	EnumValues []string
	// EnumMemberValues holds each label's declared 16-bit value, index-aligned
	// with EnumValues. It is the label→value mapping the physical row encoding
	// uses: a row stores the value, not the label's position.
	EnumMemberValues []int16
	CompositeFields  []catalog.CompositeField
	// Default is the value applied to this column when an insert omits it.
	Default catalog.ColumnDefault
	// Check is the source text of the column's CHECK predicate, or empty. The
	// statement layer parses and evaluates it at write time.
	Check string
}

// EnumValueOf maps a declared label to its 16-bit member value, matching the
// label case-folded. ok=false for labels that are not declared members.
func (c ColumnMeta) EnumValueOf(label string) (int16, bool) {
	for i, l := range c.EnumValues {
		if strings.EqualFold(l, label) && i < len(c.EnumMemberValues) {
			return c.EnumMemberValues[i], true
		}
	}
	return 0, false
}

// MetaFromCatalog builds column metadata from the catalog's type registry:
// enum members and composite fields are hydrated from the declared types so
// physical encoding and constraint checks see the same type information at
// startup restore and at DDL time. A nil catalog yields bare metadata.
func MetaFromCatalog(
	cat *catalog.Catalog,
	name string,
	typeID encoding.TypeID,
	isNullable, isPrimary, isAutoIncrement bool,
	defaultVal catalog.ColumnDefault,
	check string,
) ColumnMeta {
	var enumValues []string
	var enumMemberValues []int16
	var compFields []catalog.CompositeField
	if cat != nil {
		if et, ok := cat.GetEnumTypeByID(typeID); ok {
			enumValues = et.Values()
			enumMemberValues = make([]int16, len(et.Members))
			for i, m := range et.Members {
				enumMemberValues[i] = m.Value
			}
		}
		if ct, ok := cat.GetCompositeTypeByID(typeID); ok {
			compFields = ct.Fields
		}
	}
	return ColumnMeta{
		Name:             name,
		TypeID:           typeID,
		IsNullable:       isNullable,
		IsPrimary:        isPrimary,
		IsAutoIncrement:  isAutoIncrement,
		EnumValues:       enumValues,
		EnumMemberValues: enumMemberValues,
		CompositeFields:  compFields,
		Default:          defaultVal,
		Check:            check,
	}
}

// KeyMeta narrows the column to the typed facts the index layer's key
// encoder needs: resolution has already produced the leaf, so composite
// fields and constraint flags are irrelevant to encoding.
func (c ColumnMeta) KeyMeta() index.KeyMeta {
	return index.KeyMeta{Name: c.Name, TypeID: c.TypeID}
}

// Table holds schema, column metadata, the heap page chain, and index trees for
// a table. Row data lives only in the heap pages resident in the buffer pool;
// the table holds no in-memory row array.
//
// Table state is encapsulated: schema, column metadata, index registration,
// the root page, and the heap chain are readable and mutable only through
// methods, so no code outside this package can poke table state around the
// single data path (View) or the sanctioned physical machinery.
type Table struct {
	mu         *sync.RWMutex
	schema     []string
	columnMeta []ColumnMeta
	// rowSchemaCache is the flattened physical decode schema derived from
	// columnMeta. It is rebuilt whenever columnMeta changes, so rowSchema() reads
	// a precomputed value instead of rebuilding the schema on every row decode.
	rowSchemaCache encoding.RowSchema
	indexes        []IndexMeta
	rootPageID     uint32
	heapPageIDs    []page.ID
	// heapFreeBytes caches conservative free bytes per heap page parallel to
	// heapPageIDs so AppendPayloads skips known-full pages without pinning them.
	heapFreeBytes []uint16
	// insertPageIdx tracks the index in heapPageIDs where AppendPayloads resumes
	// inserting, avoiding skipping freed earlier pages or rescanning full ones.
	insertPageIdx int
	// overflowPageIDs tracks the pages backing large rows' overflow chains. It is
	// appended on allocation and rebuilt on restore; stale entries (from a
	// deleted or rewritten row) are harmless — they are flushed and treated as
	// live, so the space is reclaimed only by a future freelist.
	overflowPageIDs []page.ID
	rowCountValid   atomic.Bool
	rowCountCached  atomic.Int64
	indexTrees      map[string]*index.Tree

	// autoIncMax caches the highest value seen for each identity column, seeded
	// lazily from the heap and advanced on insert, so the next identity value is
	// max+1 without rescanning the table. Identity values are never reused, so a
	// delete does not lower it.
	autoIncMax map[int]int64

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
		schema:     schema,
		indexTrees: make(map[string]*index.Tree),
	}
}

// NewTableWithMeta creates an initialized Table instance with column metadata.
func NewTableWithMeta(schema []string, meta []ColumnMeta) *Table {
	t := &Table{
		mu:         new(sync.RWMutex),
		schema:     schema,
		columnMeta: meta,
		indexTrees: make(map[string]*index.Tree),
	}
	t.rebuildRowSchema()
	return t
}

// NewVirtualTable creates a synthetic, non-durable table whose rows are held in
// memory. It backs information_schema views and test fixtures; physical tables
// use NewTable or NewTableWithMeta and store their rows in heap pages.
func NewVirtualTable(schema []string, rows [][]any) *Table {
	return &Table{
		mu:          new(sync.RWMutex),
		schema:      schema,
		virtual:     true,
		virtualRows: rows,
		indexTrees:  make(map[string]*index.Tree),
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

// Schema returns the table's column names in declaration order. The returned
// slice is shared with the table; callers must not modify it.
func (t *Table) Schema() []string { return t.schema }

// ColumnMeta returns the per-column type and constraint metadata. The returned
// slice is shared with the table; callers must not modify it.
func (t *Table) ColumnMeta() []ColumnMeta { return t.columnMeta }

// Indexes returns the metadata of every index registered on the table. The
// returned slice is shared with the table; callers must not modify it.
func (t *Table) Indexes() []IndexMeta { return t.indexes }

// IndexTree returns the live tree for the named index, or nil.
func (t *Table) IndexTree(name string) *index.Tree { return t.indexTrees[name] }

// DistinctKeys returns the number of distinct keys in the named index's tree,
// or ok=false when the index has no live tree. It takes the table's read lock,
// so a plan-time estimate reads a stable tree rather than racing a concurrent
// writer's index maintenance.
func (t *Table) DistinctKeys(name string) (int, bool) {
	t.ReadLock()
	defer t.ReadUnlock()
	tree := t.indexTrees[name]
	if tree == nil {
		return 0, false
	}
	return tree.DistinctKeys()
}

// CountRange returns the number of entries in the named index's tree lying
// within [lo, hi], or ok=false when the index has no live tree. It takes the
// table's read lock so plan-time estimates see a stable tree.
func (t *Table) CountRange(name string, lo, hi []byte, inclLo, inclHi bool) (int, bool) {
	t.ReadLock()
	defer t.ReadUnlock()
	tree := t.indexTrees[name]
	if tree == nil {
		return 0, false
	}
	n, err := tree.CountRange(lo, hi, inclLo, inclHi)
	if err != nil {
		return 0, false
	}
	return n, true
}

// RegisterIndex installs an index's metadata and live tree on the table,
// replacing any prior registration under the same name. A nil tree registers
// the index as declared-but-not-loaded (tree lookups then fall back to scans).
// DDL index builds and startup recovery call this; the write lock is held for
// the update.
func (t *Table) RegisterIndex(meta IndexMeta, tree *index.Tree) {
	t.WriteLock()
	defer t.WriteUnlock()
	replaced := false
	for i := range t.indexes {
		if strings.EqualFold(t.indexes[i].Name, meta.Name) {
			t.indexes[i] = meta
			replaced = true
			break
		}
	}
	if !replaced {
		t.indexes = append(t.indexes, meta)
	}
	if t.indexTrees == nil {
		t.indexTrees = make(map[string]*index.Tree)
	}
	t.indexTrees[meta.Name] = tree
}

// DropIndex removes the named index's metadata and tree, returning the tree's
// page IDs so the caller can reclaim them. It reports false if no index with
// that name is registered. The write lock is held for the removal, so the page
// collection and the deregistration are atomic.
func (t *Table) DropIndex(name string) ([]uint32, bool) {
	t.WriteLock()
	defer t.WriteUnlock()
	tree, live := t.indexTrees[name]
	if !live {
		return nil, false
	}
	var pages []uint32
	if tree != nil {
		pages = tree.PageIDs()
	}
	kept := t.indexes[:0]
	for _, im := range t.indexes {
		if !strings.EqualFold(im.Name, name) {
			kept = append(kept, im)
		}
	}
	t.indexes = kept
	delete(t.indexTrees, name)
	return pages, true
}

// RootPageID returns the table's root heap page ID.
func (t *Table) RootPageID() uint32 { return t.rootPageID }

// SetRootPageID records the table's root heap page ID, used when constructing
// or restoring a table.
func (t *Table) SetRootPageID(id uint32) { t.rootPageID = id }

// SetColumnMeta replaces the table's column metadata, used when constructing
// virtual tables whose metadata is derived after the rows are known.
func (t *Table) SetColumnMeta(meta []ColumnMeta) {
	t.columnMeta = meta
	t.rebuildRowSchema()
}

// DropColumn removes a column from the table's schema and metadata by name. It
// is used after a catalog drop; the caller must ensure no row still carries the
// column's bytes (the engine restricts this to empty tables).
func (t *Table) DropColumn(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, n := range t.schema {
		if strings.EqualFold(n, name) {
			t.schema = append(t.schema[:i], t.schema[i+1:]...)
			t.columnMeta = append(t.columnMeta[:i], t.columnMeta[i+1:]...)
			t.rebuildRowSchema()
			return
		}
	}
}

// AddColumn appends a column to the table's schema and metadata. Existing rows
// were written with the shorter schema; the row decoder reads the missing
// trailing columns as NULL.
func (t *Table) AddColumn(meta ColumnMeta) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.schema = append(t.schema, meta.Name)
	t.columnMeta = append(t.columnMeta, meta)
	t.rebuildRowSchema()
}

// RenameColumn renames a column in the live schema and in every index's column
// list, keeping positions and metadata. It is a no-op when the column is not
// found. The caller must ensure no concurrent reader holds the schema.
func (t *Table) RenameColumn(name, newName string) {
	t.WriteLock()
	defer t.WriteUnlock()
	for i, n := range t.schema {
		if strings.EqualFold(n, name) {
			t.schema[i] = newName
			if i < len(t.columnMeta) {
				t.columnMeta[i].Name = newName
			}
			t.rebuildRowSchema()
			break
		}
	}
	for i := range t.indexes {
		for j, c := range t.indexes[i].Columns {
			if strings.EqualFold(c, name) {
				t.indexes[i].Columns[j] = newName
			}
		}
	}
}

// HeapPageIDs returns a copy of the table's heap page chain in order.
func (t *Table) HeapPageIDs() []page.ID {
	return append([]page.ID(nil), t.heapPageIDs...)
}

// Provider provides table access for query execution. GetTable returns the
// single-data-path View; GetPhysical returns the concrete table for the
// sanctioned DDL escape hatch (structure mutation on committed state) and for
// physical machinery — never for row access.
type Provider interface {
	GetTable(name string) (View, error)
	GetPhysical(name string) (*Table, error)
}
