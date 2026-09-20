package catalog

import (
	"errors"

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

// TypeID represents ZenithDB's primitive and user-defined type identifiers.
type TypeID = encoding.TypeID

const (
	// TypeInt represents a 64-bit signed integer (INT / BIGINT).
	TypeInt = encoding.TypeInt

	// TypeBoolean represents an 8-bit boolean (0x00 = false, 0x01 = true).
	TypeBoolean = encoding.TypeBoolean

	// TypeDouble represents an IEEE 754 64-bit float.
	TypeDouble = encoding.TypeDouble

	// TypeUUID represents a 16-byte raw binary array (RFC 4122).
	TypeUUID = encoding.TypeUUID

	// TypeTimestampTZ represents a 10-byte timestamp with timezone (8B epoch nanos + 2B min offset).
	TypeTimestampTZ = encoding.TypeTimestampTZ

	// TypeDecimal represents a 9-byte arbitrary decimal (8B unscaled int + 1B scale).
	TypeDecimal = encoding.TypeDecimal

	// TypeVarchar represents a variable-length UTF-8 string (2B length prefix + bytes).
	TypeVarchar = encoding.TypeVarchar

	// TypeBlob represents variable-length raw binary data (2B length prefix + bytes).
	TypeBlob = encoding.TypeBlob

	// TypeEnum represents a 16-bit enum reference (2B EnumID + 2B ValueIndex).
	TypeEnum = encoding.TypeEnum

	// TypeJSONB represents a binary-encoded JSON structure.
	TypeJSONB = encoding.TypeJSONB

	// TypeComposite represents a flattened user-defined composite type.
	TypeComposite = encoding.TypeComposite
)

// Re-export primitive sizes, types, and helpers from encoding.
const (
	// EnumSize is the on-disk size in bytes for ENUM (2B EnumID + 2B ValueIndex).
	EnumSize = encoding.EnumSize

	// IntSize is the on-disk size in bytes for INT / BIGINT (8B).
	IntSize = encoding.IntSize

	// BooleanSize is the on-disk size in bytes for BOOLEAN (1B).
	BooleanSize = encoding.BooleanSize

	// DoubleSize is the on-disk size in bytes for DOUBLE (8B).
	DoubleSize = encoding.DoubleSize

	// UUIDSize is the on-disk size in bytes for UUID (16B).
	UUIDSize = encoding.UUIDSize

	// TimestampTZSize is the on-disk size in bytes for TIMESTAMP WITH TIMEZONE (10B).
	TimestampTZSize = encoding.TimestampTZSize

	// DecimalSize is the on-disk size in bytes for DECIMAL (9B).
	DecimalSize = encoding.DecimalSize
)

// TimestampTZ represents a 10-byte timestamp with timezone.
type TimestampTZ = encoding.TimestampTZ

var (
	// TimestampTZFromTime converts a time.Time into TimestampTZ.
	TimestampTZFromTime = encoding.TimestampTZFromTime

	// EncodeTimestampTZ serializes TimestampTZ into dst.
	EncodeTimestampTZ = encoding.EncodeTimestampTZ

	// DecodeTimestampTZ deserializes TimestampTZ from src.
	DecodeTimestampTZ = encoding.DecodeTimestampTZ

	// ErrBufferTooSmall indicates buffer is smaller than required encoding size.
	ErrBufferTooSmall = encoding.ErrBufferTooSmall
)

var (
	// ErrTableNotFound indicates a table does not exist in the catalog.
	ErrTableNotFound = errors.New("table not found in catalog")

	// ErrTableAlreadyExists indicates a table with the same name already exists.
	ErrTableAlreadyExists = errors.New("table already exists in catalog")

	// ErrColumnNotFound indicates a column does not exist in the table schema.
	ErrColumnNotFound = errors.New("column not found in catalog")

	// ErrSystemTableLocked indicates an attempt was made to modify system catalog tables directly.
	ErrSystemTableLocked = errors.New("system table cannot be modified directly")

	// ErrNameTooLong indicates an identifier exceeds the 65535 byte length limit.
	ErrNameTooLong = errors.New("identifier name exceeds uint16 limit")

	// ErrTooManyColumns indicates column count exceeds uint16 limit.
	ErrTooManyColumns = errors.New("column count exceeds uint16 limit")

	// ErrArenaOverflow indicates the string arena exceeds uint32 limit.
	ErrArenaOverflow = errors.New("string arena exceeds 4GB limit")
)

// TableSchema defines a table's schema in memory using offsets into the string arena.
type TableSchema struct {
	TableID     uint32
	NameOffset  uint32 // Byte offset into the global string arena
	NameLen     uint16 // Length of table name in bytes
	RootPageID  uint32 // Root B+Tree or Heap Page ID
	ColumnStart uint16 // Index into the flat pre-allocated Column array
	ColumnCount uint16 // Total number of columns
}

// ColumnSchema defines a column's metadata using offsets into the string arena.
type ColumnSchema struct {
	TableID     uint32
	ColumnID    uint16
	NameOffset  uint32 // Byte offset into the global string arena
	NameLen     uint16 // Length of column name in bytes
	TypeID      TypeID // Data type identifier
	IsNullable  bool   // Whether NULL values are permitted
	FieldOffset uint16 // Byte offset in physical fixed tuple or slot index
}

// IndexSchema defines secondary index metadata using offsets into the string arena.
type IndexSchema struct {
	IndexID    uint32
	TableID    uint32
	NameOffset uint32
	NameLen    uint16
	RootPageID uint32
	IsUnique   bool
}

// ColumnDef is used by callers to define new columns when creating a table.
type ColumnDef struct {
	Name       string
	TypeID     TypeID
	IsNullable bool
}
