package catalog

import (
	"encoding/binary"
	"errors"
	"math"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

var (
	// ErrEnumTypeNotFound indicates an enum type was not found in the catalog.
	ErrEnumTypeNotFound = errors.New("enum type not found in catalog")

	// ErrEnumValueNotFound indicates the requested value or index does not exist in the enum.
	ErrEnumValueNotFound = errors.New("enum value not found")

	// ErrEmptyEnumType indicates an enum type definition has no values.
	ErrEmptyEnumType = errors.New("enum type must contain at least one value")

	// ErrEnumTooManyValues indicates an enum type exceeds the uint16 value index space.
	ErrEnumTooManyValues = errors.New("enum type exceeds maximum value count")
)

// maxEnumValues is the maximum number of enum values (sentinel EnumNullSentinel reserved for NULL).
const maxEnumValues = int(encoding.EnumNullSentinel)

// EnumTypeSchema defines a user-defined ENUM type schema.
//
// Identity: the enum's unified registry identity is its TypeID — there is
// no separate EnumID. The physical encoding is 2B TypeID + 2B value index.
// Name is the case-folded canonical form; declaration order of Values is the
// on-disk identity of value indices and must never be reordered.
type EnumTypeSchema struct {
	TypeID encoding.TypeID
	Name   string
	Values []string
}

// AddEnumType registers a user-defined ENUM type with its ordered value list.
// Value indices are assigned by position: the first value gets index 0.
func (c *Catalog) AddEnumType(name string, values []string) (*EnumTypeSchema, error) {
	if len(values) == 0 {
		return nil, ErrEmptyEnumType
	}
	if len(values) > maxEnumValues {
		return nil, ErrEnumTooManyValues
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.lookupTypeIDLocked(name); exists {
		return nil, ErrTypeAlreadyExists
	}

	typeID, err := c.allocateTypeIDLocked()
	if err != nil {
		return nil, err
	}

	et := &EnumTypeSchema{
		TypeID: typeID,
		Name:   foldTypeName(name),
		Values: append([]string(nil), values...),
	}
	c.registerTypeLocked(&typeEntry{kind: TypeKindEnum, enum: et})
	c.BumpEpochLocked()
	return et, nil
}

// EnumTypes returns a copy of all registered enum type schemas in registration order.
func (c *Catalog) EnumTypes() []*EnumTypeSchema {
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make([]*EnumTypeSchema, 0, len(c.typeOrder))
	for _, id := range c.typeOrder {
		if entry := c.typesByID[id]; entry != nil && entry.kind == TypeKindEnum {
			out = append(out, entry.enum)
		}
	}
	return out
}

// GetEnumTypeByName retrieves an enum type schema by (case-folded) name.
func (c *Catalog) GetEnumTypeByName(name string) (*EnumTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	id, ok := c.typesByName[foldTypeName(name)]
	if !ok {
		return nil, false
	}
	entry := c.typesByID[id]
	if entry == nil || entry.kind != TypeKindEnum {
		return nil, false
	}
	return entry.enum, true
}

// GetEnumTypeByID retrieves an enum type schema by its unified TypeID.
func (c *Catalog) GetEnumTypeByID(typeID encoding.TypeID) (*EnumTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.typesByID[typeID]
	if !ok || entry.kind != TypeKindEnum {
		return nil, false
	}
	return entry.enum, true
}

// EnumValueIndex returns the 16-bit value index for the given enum value name.
func (c *Catalog) EnumValueIndex(typeID encoding.TypeID, value string) (uint16, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.typesByID[typeID]
	if !ok || entry.kind != TypeKindEnum {
		return 0, ErrEnumTypeNotFound
	}
	for i, v := range entry.enum.Values {
		if v == value {
			return uint16(i), nil
		}
	}
	return 0, ErrEnumValueNotFound
}

// EnumValueByIndex returns the enum value name for the given 16-bit value index.
func (c *Catalog) EnumValueByIndex(typeID, index encoding.TypeID) (string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.typesByID[typeID]
	if !ok || entry.kind != TypeKindEnum {
		return "", ErrEnumTypeNotFound
	}
	if int(index) >= len(entry.enum.Values) {
		return "", ErrEnumValueNotFound
	}
	return entry.enum.Values[index], nil
}

// ValidateEnumIndex checks whether the given value index is valid for the enum type.
// The NULL sentinel (EnumNullSentinel) is always valid.
func (c *Catalog) ValidateEnumIndex(typeID, index encoding.TypeID) error {
	if index == encoding.TypeID(encoding.EnumNullSentinel) {
		return nil
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.typesByID[typeID]
	if !ok || entry.kind != TypeKindEnum {
		return ErrEnumTypeNotFound
	}
	if int(index) >= len(entry.enum.Values) {
		return ErrEnumValueNotFound
	}
	return nil
}

// IsEnumNull reports whether the given 16-bit value index is the NULL sentinel.
func IsEnumNull(valueIndex uint16) bool {
	return valueIndex == encoding.EnumNullSentinel
}

// EncodeEnum serializes an ENUM value into dst as EnumSize bytes (uint16 TypeID +
// uint16 ValueIndex) in Little-Endian format. The embedded TypeID is a
// consistency tag; the column schema's TypeID remains authoritative.
func EncodeEnum(dst []byte, typeID, valueIndex uint16) error {
	if len(dst) < encoding.EnumSize {
		return encoding.ErrBufferTooSmall
	}
	binary.LittleEndian.PutUint16(dst[0:2], typeID)
	binary.LittleEndian.PutUint16(dst[2:4], valueIndex)
	return nil
}

// DecodeEnum deserializes an ENUM value from src as 2-byte uint16 TypeID +
// 2-byte uint16 ValueIndex in Little-Endian format.
func DecodeEnum(src []byte) (typeID, valueIndex uint16, err error) {
	if len(src) < encoding.EnumSize {
		return 0, 0, encoding.ErrBufferTooSmall
	}
	typeID = binary.LittleEndian.Uint16(src[0:2])
	valueIndex = binary.LittleEndian.Uint16(src[2:4])
	return typeID, valueIndex, nil
}

// encodeSysEnumsRow encodes an enum value row for the sys_enums table (SysEnumsPageID).
// Layout: 4B header + 16B fixed (type_id 8B, value_index 8B) + var payload (name\0value_string).
func encodeSysEnumsRow(dst []byte, typeID, valueIndex uint16, enumName, valueString string) []byte {
	combinedLen := len(enumName) + 1 + len(valueString)
	if combinedLen > math.MaxUint16 {
		combinedLen = math.MaxUint16
	}
	rowLen := 4 + 16 + combinedLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	buf[0] = 0x01
	buf[1] = 0x00
	binary.LittleEndian.PutUint16(buf[2:4], uint16(combinedLen))

	binary.LittleEndian.PutUint64(buf[4:12], uint64(typeID))
	binary.LittleEndian.PutUint64(buf[12:20], uint64(valueIndex))

	// Write enumName + 0x00 + valueString directly without string concatenation
	copy(buf[20:], enumName)
	buf[20+len(enumName)] = 0x00
	copy(buf[20+len(enumName)+1:], valueString)
	return buf
}

// decodeSysEnumsRow decodes an enum value row from the sys_enums table (SysEnumsPageID).
func decodeSysEnumsRow(row []byte) (typeID, valueIndex uint16, enumName, valueString string, err error) {
	if len(row) < 20 {
		return 0, 0, "", "", ErrCorruptedCatalog
	}
	if row[0] != 0x01 {
		return 0, 0, "", "", ErrCorruptedCatalog
	}

	combinedLen := int(binary.LittleEndian.Uint16(row[2:4]))
	if len(row) < 20+combinedLen {
		return 0, 0, "", "", ErrCorruptedCatalog
	}

	rawTypeID := binary.LittleEndian.Uint64(row[4:12])
	rawValueIndex := binary.LittleEndian.Uint64(row[12:20])
	if rawTypeID > math.MaxUint16 || rawValueIndex > math.MaxUint16 {
		return 0, 0, "", "", ErrCorruptedCatalog
	}
	typeID = uint16(rawTypeID)
	valueIndex = uint16(rawValueIndex)

	combined := string(row[20 : 20+combinedLen])
	parts := splitNUL(combined)
	if len(parts) != 2 {
		return 0, 0, "", "", ErrCorruptedCatalog
	}
	enumName = parts[0]
	valueString = parts[1]

	return typeID, valueIndex, enumName, valueString, nil
}
