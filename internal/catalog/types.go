package catalog

import (
	"errors"
	"math"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Fixed System Page IDs
const (
	// SysTablesPageID is the fixed root page ID for sys_tables (user and system tables).
	SysTablesPageID = uint32(2)

	// SysColumnsPageID is the fixed root page ID for sys_columns (table columns).
	SysColumnsPageID = uint32(3)

	// SysIndexesPageID is the fixed root page ID for sys_indexes (secondary indexes).
	SysIndexesPageID = uint32(4)

	// SysTypesPageID is the fixed root page ID for sys_types (user composite types).
	SysTypesPageID = uint32(5)

	// SysEnumsPageID is the fixed root page ID for sys_enums (user enum types).
	SysEnumsPageID = uint32(6)
)

// Fixed System Table IDs
const (
	// SysTablesTableID is the fixed internal ID for sys_tables.
	SysTablesTableID = uint32(1)

	// SysColumnsTableID is the fixed internal ID for sys_columns.
	SysColumnsTableID = uint32(2)

	// SysIndexesTableID is the fixed internal ID for sys_indexes.
	SysIndexesTableID = uint32(3)

	// SysTypesTableID is the fixed internal ID for sys_types.
	SysTypesTableID = uint32(4)

	// SysEnumsTableID is the fixed internal ID for sys_enums.
	SysEnumsTableID = uint32(5)
)

// Registry bounds.
const (
	// MaxTypeID is the upper bound of the uint16 type ID space.
	MaxTypeID encoding.TypeID = encoding.TypeID(math.MaxUint16)

	// MaxTypeFieldsPerType bounds the field count of a single composite type.
	MaxTypeFieldsPerType = 256

	// MaxCompositeDepth bounds composite nesting depth; a flat composite has depth 1.
	MaxCompositeDepth = 8
)

// TypeKind classifies a type registry entry.
type TypeKind uint8

const (
	// TypeKindInvalid is the zero value; no type is registered under it.
	TypeKindInvalid TypeKind = iota

	// TypeKindBase marks the reserved built-in scalar types (the base TypeIDs
	// below encoding.FirstUserTypeID, excluding the physical encoding tags TypeEnum and
	// TypeComposite).
	TypeKindBase

	// TypeKindReserved marks physical encoding tags (TypeEnum, TypeComposite) that
	// are permanently blocked from allocation and are not valid field references.
	TypeKindReserved

	// TypeKindEnum marks a user-defined enum type.
	TypeKindEnum

	// TypeKindComposite marks a user-defined composite type.
	TypeKindComposite
)

var (
	// ErrTableNotFound indicates a table does not exist in the catalog.
	ErrTableNotFound = errors.New("table not found in catalog")

	// ErrTableAlreadyExists indicates a table with the same name already exists.
	ErrTableAlreadyExists = errors.New("table already exists in catalog")

	// ErrColumnNotFound indicates a column does not exist in the table schema.
	ErrColumnNotFound = errors.New("column not found in catalog")

	// ErrInvalidColumnDrop indicates a column cannot be dropped because it is a
	// key, unique, identity, composite, indexed, or foreign-key column.
	ErrInvalidColumnDrop = errors.New("column cannot be dropped")

	// ErrSystemTableLocked indicates an attempt was made to modify system catalog tables directly.
	ErrSystemTableLocked = errors.New("system table cannot be modified directly")

	// ErrDuplicateIndexName indicates an index with the same name already exists.
	ErrDuplicateIndexName = errors.New("index already exists in catalog")

	// ErrIndexNotFound indicates an index does not exist in the catalog.
	ErrIndexNotFound = errors.New("index not found in catalog")

	// ErrEmptyIndexColumns indicates an index declaration names no columns.
	ErrEmptyIndexColumns = errors.New("index must name at least one column")

	// ErrInvalidIndexColumn indicates an index column path contains a byte the
	// catalog's joined column-list encoding reserves (NUL).
	ErrInvalidIndexColumn = errors.New("invalid index column")

	// ErrNameTooLong indicates an identifier exceeds the 65535 byte length limit.
	ErrNameTooLong = errors.New("identifier name exceeds uint16 limit")

	// ErrTooManyColumns indicates column count exceeds uint16 limit.
	ErrTooManyColumns = errors.New("column count exceeds uint16 limit")

	// ErrArenaOverflow indicates the string arena exceeds uint32 limit.
	ErrArenaOverflow = errors.New("string arena exceeds 4GB limit")
)

// Type registry sentinels.
var (
	// ErrTypeAlreadyExists indicates a type with the same (case-folded) name is
	// already registered in the unified type namespace (enums and composites
	// share one namespace; base type names are reserved).
	ErrTypeAlreadyExists = errors.New("type already exists in catalog")

	// ErrTypeNotFound indicates no type is registered under the given ID or name.
	ErrTypeNotFound = errors.New("type not found in catalog")

	// ErrUnknownType indicates a reference to a TypeID that is not registered
	// (or is a reserved physical encoding tag).
	ErrUnknownType = errors.New("unknown type reference in catalog")

	// ErrEmptyCompositeType indicates a composite type definition has no fields.
	ErrEmptyCompositeType = errors.New("composite type must contain at least one field")

	// ErrTooManyTypeFields indicates a composite type exceeds MaxTypeFieldsPerType.
	ErrTooManyTypeFields = errors.New("composite type exceeds maximum field count")

	// ErrDuplicateFieldName indicates two fields of one composite type share a
	// case-folded name.
	ErrDuplicateFieldName = errors.New("duplicate field name in composite type")

	// ErrCompositeDepthExceeded indicates a composite type would exceed
	// MaxCompositeDepth nesting levels.
	ErrCompositeDepthExceeded = errors.New("composite type nesting exceeds maximum depth")

	// ErrTypeSpaceExhausted indicates the uint16 type ID space is exhausted.
	// TypeIDs are never reused, so this is permanent for the database.
	ErrTypeSpaceExhausted = errors.New("type ID space exhausted")

	// ErrDuplicateColumnName indicates two logical columns of one table share
	// a case-folded name.
	ErrDuplicateColumnName = errors.New("duplicate column name in table")

	// ErrTypeInUse indicates a type or enum cannot be dropped because other
	// catalog objects (tables, columns, nested fields) still depend on it.
	ErrTypeInUse = errors.New("type is in use and cannot be dropped")

	// ErrRecursiveCompositeType indicates a cyclic composite type definition.
	ErrRecursiveCompositeType = errors.New("recursive or cyclic composite type definition detected")

	// ErrTableReferenced indicates a table cannot be dropped because a foreign
	// key in another table references it.
	ErrTableReferenced = errors.New("table is referenced by a foreign key")

	// ErrUnsupportedColumnType indicates a column type that cannot be used in
	// this context (e.g. a composite column added by ALTER TABLE).
	ErrUnsupportedColumnType = errors.New("unsupported column type")
)

// TableSchema defines a table's schema in memory using offsets into the string arena.
type TableSchema struct {
	TableID     uint32
	NameOffset  uint32 // Byte offset into the global string arena
	NameLen     uint16 // Length of table name in bytes
	RootPageID  uint32 // Root B+Tree or Heap Page ID
	ColumnStart uint16 // Index into the flat pre-allocated Column array
	ColumnCount uint16 // Total number of columns
	LeafStart   uint16 // Index into the flat LeafColumnSchema array
	LeafCount   uint16 // Total number of physical leaf columns
}

// ColumnSchema defines a column's metadata using offsets into the string arena.
type ColumnSchema struct {
	TableID         uint32
	ColumnID        uint16
	NameOffset      uint32          // Byte offset into the global string arena
	NameLen         uint16          // Length of column name in bytes
	TypeID          encoding.TypeID // Data type identifier
	IsNullable      bool            // Whether NULL values are permitted
	IsPrimary       bool            // Primary key column
	IsUnique        bool            // Unique constraint column
	IsAutoIncrement bool            // Identity column: the engine generates its value
	FieldOffset     uint16          // Byte offset in physical fixed tuple or slot index
	Default         ColumnDefault   // Default value applied to an omitted column
	ForeignKey      *ForeignKey     // Foreign-key constraint, or nil
	Check           string          // CHECK predicate source text, or empty
}

// IndexSchema defines secondary index metadata using offsets into the string arena.
type IndexSchema struct {
	IndexID    uint32
	TableID    uint32
	NameOffset uint32
	NameLen    uint16
	// ColumnOffset/ColumnLen bound the indexed column paths in the arena, joined
	// by a NUL separator in key order (a single path has no separator).
	ColumnOffset uint32
	ColumnLen    uint16
	RootPageID   uint32
	IsUnique     bool
	// IsText marks a full-text (trigram) index over a single text column.
	IsText bool
}

// ColumnDef is used by callers to define new columns when creating a table.
type ColumnDef struct {
	Name          string
	TypeID        encoding.TypeID
	IsNullable    bool
	IsPrimary     bool
	IsUnique      bool
	AutoIncrement bool
	Default       ColumnDefault
	ForeignKey    *ForeignKey
	Check         string
}

// DeleteAction is a foreign key's ON DELETE action.
type DeleteAction uint8

const (
	// DeleteNoAction rejects a delete that would orphan a child row.
	DeleteNoAction DeleteAction = iota
	// DeleteCascade deletes child rows when the parent row is deleted.
	DeleteCascade
	// DeleteRestrict rejects a delete that would orphan a child row.
	DeleteRestrict
	// DeleteSetNull nulls the child's foreign-key column.
	DeleteSetNull
)

// ForeignKey is a column-level foreign-key constraint: the column references
// RefColumn of RefTable.
type ForeignKey struct {
	RefTable  string
	RefColumn string
	OnDelete  DeleteAction
}

// ColumnDefaultKind discriminates a column default.
type ColumnDefaultKind uint8

const (
	// DefaultNone means the column has no default.
	DefaultNone ColumnDefaultKind = iota
	// DefaultNow means the default is the current instant (date.now).
	DefaultNow
	// DefaultLiteral means the default is the constant Value.
	DefaultLiteral
)

// ColumnDefault is a column's default value: the current instant, a constant,
// or nothing. Value holds the constant when Kind is DefaultLiteral.
type ColumnDefault struct {
	Kind  ColumnDefaultKind
	Value any
}
