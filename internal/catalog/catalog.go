package catalog

import (
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Catalog manages schema metadata in memory with zero-GC overhead.
type Catalog struct {
	mu      sync.RWMutex
	arena   []byte             // Contiguous string storage for table and column names
	tables  []TableSchema      // Flat array of table descriptors
	columns []ColumnSchema     // Flat array of column descriptors
	indexes []IndexSchema      // Flat array of index descriptors
	leaves  []LeafColumnSchema // Physical leaf columns of tables with composite columns

	// Unified type registry: enums and composites share one TypeID space
	// and one case-folded namespace. Base types are pre-registered and reserved.
	typesByID         map[encoding.TypeID]*typeEntry
	typesByName       map[string]encoding.TypeID
	typeOrder         []encoding.TypeID            // Registration order (user types only)
	tombstonedTypeIDs map[encoding.TypeID]struct{} // Dropped IDs, pinned against reuse

	nextTableID   uint32
	nextIndexID   uint32
	nextTypeID    int // Monotonic user type watermark; > int(MaxTypeID) means exhausted
	epoch         uint64
	createdAt     time.Time
	pageLSNs      map[uint32]uint64
	allocPage     func() (uint32, error)
	overflowPages [SysEnumsPageID + 1][]uint32
	deferBaseSync bool
}

// SetDeferBaseSync configures whether LogPagesDDLWithCommit skips syncing the
// base database file after writing updated catalog pages. Process-crash mode
// enables this to avoid an fsync on every DDL statement while keeping WAL and
// base page cache writes intact.
func (c *Catalog) SetDeferBaseSync(deferSync bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deferBaseSync = deferSync
}

// SetPageAllocator installs a page allocator used when a system catalog table
// overflows its initial 8 KiB page and needs chained continuation pages.
func (c *Catalog) SetPageAllocator(fn func() (uint32, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allocPage = fn
}

// OverflowPageIDs returns a copy of all continuation page IDs currently owned
// by the system catalog tables.
func (c *Catalog) OverflowPageIDs() []uint32 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []uint32
	for rootID := SysTablesPageID; rootID <= SysEnumsPageID; rootID++ {
		out = append(out, c.overflowPages[rootID]...)
	}
	return out
}

// ChainPageIDs returns the root page ID followed by any continuation page IDs
// for the given system catalog root page.
func (c *Catalog) ChainPageIDs(rootID uint32) []uint32 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := []uint32{rootID}
	if int(rootID) < len(c.overflowPages) {
		out = append(out, c.overflowPages[rootID]...)
	}
	return out
}

// NewCatalog instantiates an in-memory Catalog and bootstraps the 5 system catalog tables.
func NewCatalog() *Catalog {
	c := &Catalog{
		arena:       make([]byte, 0, 4096),
		tables:      make([]TableSchema, 0, 32),
		columns:     make([]ColumnSchema, 0, 128),
		indexes:     make([]IndexSchema, 0, 32),
		typesByID:   make(map[encoding.TypeID]*typeEntry, 16),
		typesByName: make(map[string]encoding.TypeID, 16),
		// typeOrder and tombstonedTypeIDs stay nil until first use: fresh
		// catalogs have neither registered user types nor dropped ones.
		nextTableID: SysEnumsTableID + 1,
		nextIndexID: 1,
		nextTypeID:  int(encoding.FirstUserTypeID),
	}

	c.registerBaseTypes()
	c.bootstrapSystemTables()
	return c
}

// bootstrapSystemTables hardcodes the schemas for fixed Page IDs 2-6.
func (c *Catalog) bootstrapSystemTables() {
	// Table 1: sys_tables (Root Page ID 2)
	_, _ = c.addInternalTable(SysTablesTableID, "sys_tables", SysTablesPageID, []ColumnDef{
		{Name: "table_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "table_name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "root_page_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "created_at", TypeID: encoding.TypeTimestampTZ, IsNullable: false},
	})

	// Table 2: sys_columns (Root Page ID 3)
	_, _ = c.addInternalTable(SysColumnsTableID, "sys_columns", SysColumnsPageID, []ColumnDef{
		{Name: "table_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "column_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "column_name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "type_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "is_nullable", TypeID: encoding.TypeBoolean, IsNullable: false},
		{Name: "field_offset", TypeID: encoding.TypeInt, IsNullable: false},
	})

	// Table 3: sys_indexes (Root Page ID 4)
	_, _ = c.addInternalTable(SysIndexesTableID, "sys_indexes", SysIndexesPageID, []ColumnDef{
		{Name: "index_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "table_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "index_name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "root_page_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "is_unique", TypeID: encoding.TypeBoolean, IsNullable: false},
	})

	// Table 4: sys_types (Root Page ID 5)
	_, _ = c.addInternalTable(SysTypesTableID, "sys_types", SysTypesPageID, []ColumnDef{
		{Name: "type_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "type_name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "field_count", TypeID: encoding.TypeInt, IsNullable: false},
	})

	// Table 5: sys_enums (Root Page ID 6)
	_, _ = c.addInternalTable(SysEnumsTableID, "sys_enums", SysEnumsPageID, []ColumnDef{
		{Name: "enum_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "enum_name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "value_index", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "value_string", TypeID: encoding.TypeVarchar, IsNullable: false},
	})
}

func (c *Catalog) provableMinimumRowSize(cols []ColumnDef) (int, error) {
	colCount := len(cols)
	leafBytes := (colCount + 7) / 8
	headerSize := 4 + leafBytes

	visiting := make(map[encoding.TypeID]bool, 8)
	minPayload := 0
	for _, col := range cols {
		if ct, ok := c.getCompositeTypeLocked(col.TypeID); ok {
			size, err := c.provableCompositeMinSize(ct, visiting, 1)
			if err != nil {
				return 0, err
			}
			minPayload += size
			continue
		}
		if size, ok := encoding.FixedTypeSize(col.TypeID); ok {
			minPayload += size
		} else {
			minPayload += 2 // 2-byte length prefix for empty var-length
		}
	}
	return headerSize + minPayload, nil
}

func (c *Catalog) provableCompositeMinSize(
	ct *CompositeTypeSchema, visiting map[encoding.TypeID]bool, depth int,
) (int, error) {
	if visiting[ct.TypeID] {
		return 0, fmt.Errorf("%w: type %d", ErrRecursiveCompositeType, ct.TypeID)
	}
	if depth > MaxCompositeDepth {
		return 0, fmt.Errorf("%w: type %d", ErrCompositeDepthExceeded, ct.TypeID)
	}
	visiting[ct.TypeID] = true
	defer delete(visiting, ct.TypeID)

	size := 0
	for _, f := range ct.Fields {
		if nested, ok := c.getCompositeTypeLocked(f.TypeID); ok {
			nestedSize, err := c.provableCompositeMinSize(nested, visiting, depth+1)
			if err != nil {
				return 0, err
			}
			size += nestedSize
			continue
		}
		if s, ok := encoding.FixedTypeSize(f.TypeID); ok {
			size += s
		} else {
			size += 2
		}
	}
	return size, nil
}

// safeUint16 checks bounds and safely casts int to uint16.
func safeUint16(n int) (uint16, error) {
	if n < 0 || n > math.MaxUint16 {
		return 0, ErrNameTooLong
	}
	return uint16(n), nil
}

// safeUint32 checks bounds and safely casts int to uint32.
func safeUint32(n int) (uint32, error) {
	if n < 0 || n > math.MaxUint32 {
		return 0, ErrArenaOverflow
	}
	return uint32(n), nil
}

// addInternalTable registers a table with a predetermined table ID (used during bootstrap).
func (c *Catalog) addInternalTable(
	tableID uint32,
	name string,
	rootPageID uint32,
	cols []ColumnDef,
) (*TableSchema, error) {
	// Validate column types and names before mutating any state: every column
	// must reference a registered, non-reserved type, and names must be unique
	// so column resolution is never ambiguous.
	seenColNames := make(map[string]struct{}, len(cols))
	for _, col := range cols {
		entry, ok := c.typesByID[col.TypeID]
		if !ok || entry.kind == TypeKindReserved {
			return nil, fmt.Errorf(
				"%w: column %q references type %d",
				ErrUnknownType,
				col.Name,
				col.TypeID,
			)
		}
		folded := foldTypeName(col.Name)
		if _, dup := seenColNames[folded]; dup {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateColumnName, col.Name)
		}
		seenColNames[folded] = struct{}{}
	}

	minSize, err := c.provableMinimumRowSize(cols)
	if err != nil {
		return nil, err
	}
	if minSize > encoding.MaxRowSize {
		return nil, encoding.ErrRowTooLarge
	}

	// Materialize physical leaves for composite columns before mutating state.
	leaves, err := c.materializeLeavesLocked(tableID, uint16(len(cols)), cols)
	if err != nil {
		return nil, err
	}

	nameOffset, err := safeUint32(len(c.arena))
	if err != nil {
		return nil, err
	}
	nameLen, err := safeUint16(len(name))
	if err != nil {
		return nil, err
	}
	colStart, err := safeUint16(len(c.columns))
	if err != nil {
		return nil, err
	}
	colCount, err := safeUint16(len(cols))
	if err != nil {
		return nil, err
	}

	c.arena = append(c.arena, name...)

	var fieldOffset uint16
	for i, col := range cols {
		cNameOffset, err := safeUint32(len(c.arena))
		if err != nil {
			return nil, err
		}
		cNameLen, err := safeUint16(len(col.Name))
		if err != nil {
			return nil, err
		}
		cColID, err := safeUint16(i + 1)
		if err != nil {
			return nil, err
		}

		c.arena = append(c.arena, col.Name...)

		c.columns = append(c.columns, ColumnSchema{
			TableID:         tableID,
			ColumnID:        cColID,
			NameOffset:      cNameOffset,
			NameLen:         cNameLen,
			TypeID:          col.TypeID,
			IsNullable:      col.IsNullable,
			IsPrimary:       col.IsPrimary,
			IsUnique:        col.IsUnique,
			IsAutoIncrement: col.AutoIncrement,
			FieldOffset:     fieldOffset,
			Default:         col.Default,
			ForeignKey:      col.ForeignKey,
			Check:           col.Check,
		})
		fieldOffset += typeSize(col.TypeID)
	}

	tbl := TableSchema{
		TableID:     tableID,
		NameOffset:  nameOffset,
		NameLen:     nameLen,
		RootPageID:  rootPageID,
		ColumnStart: colStart,
		ColumnCount: colCount,
		LeafStart:   uint16(len(c.leaves)),
		LeafCount:   uint16(len(leaves)),
	}
	c.tables = append(c.tables, tbl)
	c.leaves = append(c.leaves, leaves...)
	return &c.tables[len(c.tables)-1], nil
}

// AddTable creates and registers a user-defined table schema in the catalog.
func (c *Catalog) AddTable(name string, rootPageID uint32, cols []ColumnDef) (*TableSchema, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Ensure no duplicate table name exists
	arenaLen := int64(len(c.arena))
	for i := range c.tables {
		end := int64(c.tables[i].NameOffset) + int64(c.tables[i].NameLen)
		if end > arenaLen {
			continue
		}
		tName := c.arena[c.tables[i].NameOffset:end]
		if stringMatches(tName, name) {
			return nil, ErrTableAlreadyExists
		}
	}

	tableID := c.nextTableID
	c.nextTableID++

	tbl, err := c.addInternalTable(tableID, name, rootPageID, cols)
	if err == nil {
		c.BumpEpochLocked()
	}
	return tbl, err
}

// GetTableByName looks up a table by name and returns a copy of its schema so
// callers cannot race with concurrent DDL mutating c.tables.
func (c *Catalog) GetTableByName(name string) (*TableSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	arenaLen := int64(len(c.arena))
	for i := range c.tables {
		tbl := c.tables[i]
		end := int64(tbl.NameOffset) + int64(tbl.NameLen)
		if end > arenaLen {
			continue
		}
		tName := c.arena[tbl.NameOffset:end]
		if stringMatches(tName, name) {
			return &tbl, true
		}
	}
	return nil, false
}

// GetTableByID looks up a table by ID and returns a copy of its schema so
// callers cannot race with concurrent DDL mutating c.tables.
func (c *Catalog) GetTableByID(id uint32) (*TableSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for i := range c.tables {
		if c.tables[i].TableID == id {
			tbl := c.tables[i]
			return &tbl, true
		}
	}
	return nil, false
}

// GetColumnsByTableID returns a copy of the column slice for the specified
// table ID so callers cannot race with concurrent DDL shifting c.columns.
func (c *Catalog) GetColumnsByTableID(tableID uint32) ([]ColumnSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for i := range c.tables {
		tbl := &c.tables[i]
		if tbl.TableID == tableID {
			end := tbl.ColumnStart + tbl.ColumnCount
			out := make([]ColumnSchema, tbl.ColumnCount)
			copy(out, c.columns[tbl.ColumnStart:end])
			return out, true
		}
	}
	return nil, false
}

// Tables returns a copy of all registered table schemas.
func (c *Catalog) Tables() []TableSchema {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]TableSchema, len(c.tables))
	copy(out, c.tables)
	return out
}

// TableName returns the string name of a table from the arena without allocating memory.
//
// Memory safety: The returned string is backed directly by the catalog's in-memory arena
// without heap allocation. It remains valid for read operations as long as the catalog arena
// is not reallocated by subsequent AddTable calls. For persistent retention across DDL
// mutations, callers should make an explicit copy (e.g. strings.Clone).
// Returns "" if tbl is nil, NameLen is 0, or offsets exceed arena bounds.
func (c *Catalog) TableName(tbl *TableSchema) string {
	if tbl == nil || tbl.NameLen == 0 {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	arenaLen := int64(len(c.arena))
	start := int64(tbl.NameOffset)
	end := start + int64(tbl.NameLen)
	if start >= arenaLen || end > arenaLen {
		return ""
	}
	return string(c.arena[start:end])
}

// ColumnName returns the string name of a column from the arena.
//
// Returns "" if col is nil, NameLen is 0, or offsets exceed arena bounds.
func (c *Catalog) ColumnName(col *ColumnSchema) string {
	if col == nil || col.NameLen == 0 {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	arenaLen := int64(len(c.arena))
	start := int64(col.NameOffset)
	end := start + int64(col.NameLen)
	if start >= arenaLen || end > arenaLen {
		return ""
	}
	return string(c.arena[start:end])
}

// IsSystemTable returns true if the table ID corresponds to a reserved system table.
func (c *Catalog) IsSystemTable(tableID uint32) bool {
	return tableID >= SysTablesTableID && tableID <= SysEnumsTableID
}

// stringMatches compares a byte slice to a string with zero heap allocations.
func stringMatches(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := range b {
		if b[i] != s[i] {
			return false
		}
	}
	return true
}

// typeSize returns the fixed byte size for column types, or 2 for variable-length prefixes.
func typeSize(t encoding.TypeID) uint16 {
	switch t {
	case encoding.TypeInt:
		return 8
	case encoding.TypeBoolean:
		return 1
	case encoding.TypeDouble:
		return 8
	case encoding.TypeUUID:
		return 16
	case encoding.TypeTimestampTZ:
		return 10
	case encoding.TypeEnum:
		return 4
	default:
		// Variable length types (VARCHAR, BLOB, JSONB, Composite) use 2-byte length prefix
		return 2
	}
}

// Epoch returns the current monotonic catalog epoch, incremented on any DDL change.
func (c *Catalog) Epoch() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.epoch
}

// BumpEpochLocked advances the catalog epoch. Caller must hold c.mu.
func (c *Catalog) BumpEpochLocked() {
	c.epoch++
}
