package catalog

import (
	"encoding/binary"
	"errors"
	"math"
)

var (
	// ErrEnumAlreadyExists indicates an enum type with the same name is already registered.
	ErrEnumAlreadyExists = errors.New("enum type already exists in catalog")

	// ErrEnumTypeNotFound indicates an enum type was not found in the catalog.
	ErrEnumTypeNotFound = errors.New("enum type not found in catalog")

	// ErrEnumValueNotFound indicates the requested value or index does not exist in the enum.
	ErrEnumValueNotFound = errors.New("enum value not found")

	// ErrEmptyEnumType indicates an enum type definition has no values.
	ErrEmptyEnumType = errors.New("enum type must contain at least one value")

	// ErrEnumTooManyValues indicates an enum type exceeds the uint16 value index space.
	ErrEnumTooManyValues = errors.New("enum type exceeds maximum value count")
)

// EnumNullSentinel is the reserved 16-bit value index marking a NULL enum.
// It is distinct from the first enum value (index 0).
const EnumNullSentinel uint16 = 0xFFFF

// maxEnumValues is the maximum number of enum values (sentinel 0xFFFF reserved for NULL).
const maxEnumValues = int(EnumNullSentinel)

// EnumTypeSchema defines a user-defined ENUM type schema.
type EnumTypeSchema struct {
	EnumID uint16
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

	for _, et := range c.enumTypes {
		if et.Name == name {
			return nil, ErrEnumAlreadyExists
		}
	}

	enumID := c.nextEnumID
	if enumID == 0 {
		enumID = 1
	}
	c.nextEnumID = enumID + 1

	et := &EnumTypeSchema{
		EnumID: enumID,
		Name:   name,
		Values: append([]string(nil), values...),
	}

	c.enumTypes = append(c.enumTypes, et)
	return et, nil
}

// EnumTypes returns a copy of all registered enum type schemas.
func (c *Catalog) EnumTypes() []*EnumTypeSchema {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*EnumTypeSchema, len(c.enumTypes))
	copy(out, c.enumTypes)
	return out
}

// GetEnumTypeByName retrieves an enum type schema by name.
func (c *Catalog) GetEnumTypeByName(name string) (*EnumTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, et := range c.enumTypes {
		if et.Name == name {
			return et, true
		}
	}
	return nil, false
}

// GetEnumTypeByID retrieves an enum type schema by its unique EnumID.
func (c *Catalog) GetEnumTypeByID(enumID uint16) (*EnumTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, et := range c.enumTypes {
		if et.EnumID == enumID {
			return et, true
		}
	}
	return nil, false
}

// EnumValueIndex returns the 16-bit value index for the given enum value name.
func (c *Catalog) EnumValueIndex(enumID uint16, value string) (uint16, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, et := range c.enumTypes {
		if et.EnumID != enumID {
			continue
		}
		for i, v := range et.Values {
			if v == value {
				return uint16(i), nil
			}
		}
		return 0, ErrEnumValueNotFound
	}
	return 0, ErrEnumTypeNotFound
}

// EnumValueByIndex returns the enum value name for the given 16-bit value index.
func (c *Catalog) EnumValueByIndex(enumID, index uint16) (string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, et := range c.enumTypes {
		if et.EnumID != enumID {
			continue
		}
		if int(index) >= len(et.Values) {
			return "", ErrEnumValueNotFound
		}
		return et.Values[index], nil
	}
	return "", ErrEnumTypeNotFound
}

// ValidateEnumIndex checks whether the given value index is valid for the enum type.
// The NULL sentinel (0xFFFF) is always valid.
func (c *Catalog) ValidateEnumIndex(enumID, index uint16) error {
	if index == EnumNullSentinel {
		return nil
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, et := range c.enumTypes {
		if et.EnumID == enumID {
			if int(index) >= len(et.Values) {
				return ErrEnumValueNotFound
			}
			return nil
		}
	}
	return ErrEnumTypeNotFound
}

// IsEnumNull reports whether the given 16-bit value index is the NULL sentinel.
func IsEnumNull(valueIndex uint16) bool {
	return valueIndex == EnumNullSentinel
}

// EncodeEnum serializes an ENUM value into dst as 2-byte uint16 EnumID + 2-byte uint16
// ValueIndex in Little-Endian format.
func EncodeEnum(dst []byte, enumID, valueIndex uint16) error {
	if len(dst) < EnumSize {
		return ErrBufferTooSmall
	}
	binary.LittleEndian.PutUint16(dst[0:2], enumID)
	binary.LittleEndian.PutUint16(dst[2:4], valueIndex)
	return nil
}

// DecodeEnum deserializes an ENUM value from src as 2-byte uint16 EnumID + 2-byte uint16
// ValueIndex in Little-Endian format.
func DecodeEnum(src []byte) (enumID, valueIndex uint16, err error) {
	if len(src) < EnumSize {
		return 0, 0, ErrBufferTooSmall
	}
	enumID = binary.LittleEndian.Uint16(src[0:2])
	valueIndex = binary.LittleEndian.Uint16(src[2:4])
	return enumID, valueIndex, nil
}

// encodeSysEnumsRow encodes an enum value row for the sys_enums table (Page 6).
// Layout: 4B header + 16B fixed (enum_id 8B, value_index 8B) + var payload (name\0value_string).
func encodeSysEnumsRow(dst []byte, enumID, valueIndex uint16, enumName, valueString string) []byte {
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

	binary.LittleEndian.PutUint64(buf[4:12], uint64(enumID))
	binary.LittleEndian.PutUint64(buf[12:20], uint64(valueIndex))

	// Write enumName + 0x00 + valueString directly without string concatenation
	copy(buf[20:], enumName)
	buf[20+len(enumName)] = 0x00
	copy(buf[20+len(enumName)+1:], valueString)
	return buf
}

// decodeSysEnumsRow decodes an enum value row from the sys_enums table (Page 6).
func decodeSysEnumsRow(row []byte) (enumID, valueIndex uint16, enumName, valueString string, err error) {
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

	rawEnumID := binary.LittleEndian.Uint64(row[4:12])
	rawValueIndex := binary.LittleEndian.Uint64(row[12:20])
	if rawEnumID > math.MaxUint16 || rawValueIndex > math.MaxUint16 {
		return 0, 0, "", "", ErrCorruptedCatalog
	}
	enumID = uint16(rawEnumID)
	valueIndex = uint16(rawValueIndex)

	combined := string(row[20 : 20+combinedLen])
	parts := splitNUL(combined)
	if len(parts) != 2 {
		return 0, 0, "", "", ErrCorruptedCatalog
	}
	enumName = parts[0]
	valueString = parts[1]

	return enumID, valueIndex, enumName, valueString, nil
}
