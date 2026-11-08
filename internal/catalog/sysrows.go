package catalog

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Row encoding & decoding helpers

func encodeSysTablesRow(
	dst []byte,
	tableID uint32,
	name []byte,
	rootPageID uint32,
	createdTZ encoding.TimestampTZ,
) ([]byte, error) {
	nameLen := len(name)
	rowLen := 4 + 26 + nameLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	// Header: 1B tag (sysTablesRowTag), 1B nulls, 2B var end-offsets
	buf[0] = sysTablesRowTag
	buf[1] = 0x00
	binary.LittleEndian.PutUint16(buf[2:4], uint16(nameLen))

	// Fixed fields: table_id (8B), root_page_id (8B), created_at (10B)
	binary.LittleEndian.PutUint64(buf[4:12], uint64(tableID))
	binary.LittleEndian.PutUint64(buf[12:20], uint64(rootPageID))
	if err := encoding.EncodeTimestampTZ(buf[20:30], createdTZ); err != nil {
		return nil, err
	}

	// Var field: table_name
	copy(buf[30:], name)
	return buf, nil
}

func decodeSysTablesRow(
	row []byte,
) (tableID uint32, name []byte, rootPageID uint32, createdTZ encoding.TimestampTZ, err error) {
	if len(row) < 30 {
		return 0, nil, 0, encoding.TimestampTZ{}, ErrCorruptedCatalog
	}
	if row[0] != sysTablesRowTag {
		return 0, nil, 0, encoding.TimestampTZ{}, ErrCorruptedCatalog
	}

	nameLen := int(binary.LittleEndian.Uint16(row[2:4]))
	if len(row) < 30+nameLen {
		return 0, nil, 0, encoding.TimestampTZ{}, ErrCorruptedCatalog
	}

	rawTableID := binary.LittleEndian.Uint64(row[4:12])
	rawRootPageID := binary.LittleEndian.Uint64(row[12:20])
	if rawTableID > math.MaxUint32 || rawRootPageID > math.MaxUint32 {
		return 0, nil, 0, encoding.TimestampTZ{}, ErrCorruptedCatalog
	}
	tableID = uint32(rawTableID)
	rootPageID = uint32(rawRootPageID)

	createdTZ, err = encoding.DecodeTimestampTZ(row[20:30])
	if err != nil {
		return 0, nil, 0, encoding.TimestampTZ{}, ErrCorruptedCatalog
	}

	name = row[30 : 30+nameLen]
	return tableID, name, rootPageID, createdTZ, nil
}

// Catalog row format v2: kind-discriminated rows tagged with sysRowTagV2.
//   - sys_columns page: sysColKindLogical = logical column, sysColKindLeaf = physical leaf column.
//   - sys_types page: sysTypeKindComposite = composite type, sysTypeKindTombstone = tombstone (dropped ID).
const (
	sysTablesRowTag      byte = 0x01
	sysRowTagV2          byte = 0x02
	sysColKindLogical    byte = 1
	sysColKindLeaf       byte = 2
	sysTypeKindComposite byte = 1
	sysTypeKindTombstone byte = 2

	sysColFlagNullable      byte = 1 << 0
	sysColFlagPrimary       byte = 1 << 1
	sysColFlagUnique        byte = 1 << 2
	sysColFlagAutoIncrement byte = 1 << 3
	sysColFlagHasDefault    byte = 1 << 4
	sysColFlagHasForeignKey byte = 1 << 5
	sysColFlagHasCheck      byte = 1 << 6

	// Column default blob tags, appended after the column name when
	// sysColFlagHasDefault is set.
	sysDefaultKindNow     byte = 1
	sysDefaultKindLiteral byte = 2

	sysDefaultValNull  byte = 0
	sysDefaultValInt   byte = 1
	sysDefaultValFloat byte = 2
	sysDefaultValBool  byte = 3
	sysDefaultValText  byte = 4
)

// sysColumnRowV2 is the neutral decode form of a v2 sys_columns row.
type sysColumnRowV2 struct {
	kind            byte
	tableID         uint32
	columnID        uint16
	parentID        uint16
	typeID          encoding.TypeID
	nullable        bool
	isPrimary       bool
	isUnique        bool
	isAutoIncrement bool
	fieldOffset     uint16
	path            []FieldID
	ordinal         uint16
	name            []byte
	def             ColumnDefault
	fk              *ForeignKey
	check           string
}

// encodeSysColumnRowV2 serializes a logical column row. The column default, if
// any, is appended after the name.
func encodeSysColumnRowV2(dst []byte, col ColumnSchema, name []byte) ([]byte, error) {
	var flags byte
	if col.IsNullable {
		flags |= sysColFlagNullable
	}
	if col.IsPrimary {
		flags |= sysColFlagPrimary
	}
	if col.IsUnique {
		flags |= sysColFlagUnique
	}
	if col.IsAutoIncrement {
		flags |= sysColFlagAutoIncrement
	}
	if col.Default.Kind != DefaultNone {
		flags |= sysColFlagHasDefault
	}
	if col.ForeignKey != nil {
		flags |= sysColFlagHasForeignKey
	}
	if col.Check != "" {
		flags |= sysColFlagHasCheck
	}

	buf := dst[:0]
	buf = append(buf, sysRowTagV2, sysColKindLogical)
	buf = binary.LittleEndian.AppendUint32(buf, col.TableID)
	buf = binary.LittleEndian.AppendUint16(buf, col.ColumnID)
	buf = binary.LittleEndian.AppendUint16(buf, 0) // parent
	buf = binary.LittleEndian.AppendUint16(buf, uint16(col.TypeID))
	buf = append(buf, flags)
	buf = binary.LittleEndian.AppendUint16(buf, col.FieldOffset)
	buf = append(buf, 0)                           // pathLen
	buf = binary.LittleEndian.AppendUint16(buf, 0) // ordinal
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(name)))
	buf = append(buf, name...)
	buf, err := appendColumnDefault(buf, col.Default)
	if err != nil {
		return nil, err
	}
	buf = appendForeignKey(buf, col.ForeignKey)
	if col.Check != "" {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(col.Check)))
		buf = append(buf, col.Check...)
	}
	return buf, nil
}

// appendForeignKey appends a foreign-key blob to a sys_columns row.
func appendForeignKey(dst []byte, fk *ForeignKey) []byte {
	if fk == nil {
		return dst
	}
	dst = append(dst, byte(fk.OnDelete))
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(fk.RefTable)))
	dst = append(dst, fk.RefTable...)
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(fk.RefColumn)))
	return append(dst, fk.RefColumn...)
}

// decodeForeignKey parses a foreign-key blob appended to a sys_columns row,
// returning the constraint and the number of bytes it consumed.
func decodeForeignKey(b []byte) (*ForeignKey, int, error) {
	if len(b) < 1 {
		return nil, 0, ErrCorruptedCatalog
	}
	onDelete := DeleteAction(b[0])
	if onDelete > DeleteSetNull {
		return nil, 0, ErrCorruptedCatalog
	}
	rest := b[1:]
	if len(rest) < 2 {
		return nil, 0, ErrCorruptedCatalog
	}
	tableLen := int(binary.LittleEndian.Uint16(rest[0:2]))
	rest = rest[2:]
	if len(rest) < tableLen+2 {
		return nil, 0, ErrCorruptedCatalog
	}
	table := string(rest[:tableLen])
	rest = rest[tableLen:]
	colLen := int(binary.LittleEndian.Uint16(rest[0:2]))
	rest = rest[2:]
	if len(rest) < colLen {
		return nil, 0, ErrCorruptedCatalog
	}
	return &ForeignKey{
		RefTable:  table,
		RefColumn: string(rest[:colLen]),
		OnDelete:  onDelete,
	}, 1 + 2 + tableLen + 2 + colLen, nil
}

// appendColumnDefault appends a column default blob to a sys_columns row.
func appendColumnDefault(dst []byte, def ColumnDefault) ([]byte, error) {
	switch def.Kind {
	case DefaultNone:
		return dst, nil
	case DefaultNow:
		return append(dst, sysDefaultKindNow), nil
	case DefaultLiteral:
		dst = append(dst, sysDefaultKindLiteral)
		switch v := def.Value.(type) {
		case nil:
			return append(dst, sysDefaultValNull), nil
		case int64:
			dst = append(dst, sysDefaultValInt)
			return binary.LittleEndian.AppendUint64(dst, uint64(v)), nil
		case float64:
			dst = append(dst, sysDefaultValFloat)
			return binary.LittleEndian.AppendUint64(dst, math.Float64bits(v)), nil
		case bool:
			b := byte(0)
			if v {
				b = 1
			}
			return append(dst, sysDefaultValBool, b), nil
		case string:
			dst = append(dst, sysDefaultValText)
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(v)))
			return append(dst, v...), nil
		default:
			return nil, fmt.Errorf("catalog: unsupported default value type %T", def.Value)
		}
	default:
		return nil, fmt.Errorf("catalog: unknown default kind %d", def.Kind)
	}
}

// encodeSysLeafRowV2 serializes a physical leaf column row.
func encodeSysLeafRowV2(dst []byte, leaf LeafColumnSchema) []byte {
	nameLen := len(leaf.LogicalName)
	pathLen := len(leaf.FieldPath)
	rowLen := 20 + nameLen + 2*pathLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	buf[0] = sysRowTagV2
	buf[1] = sysColKindLeaf
	binary.LittleEndian.PutUint32(buf[2:6], leaf.TableID)
	binary.LittleEndian.PutUint16(buf[6:8], leaf.ColumnID)
	binary.LittleEndian.PutUint16(buf[8:10], leaf.ParentColumnID)
	binary.LittleEndian.PutUint16(buf[10:12], uint16(leaf.TypeID))
	var flags byte
	if leaf.Nullable {
		flags = sysColFlagNullable
	}
	buf[12] = flags
	binary.LittleEndian.PutUint16(buf[13:15], 0) // fieldOffset
	buf[15] = byte(pathLen)
	binary.LittleEndian.PutUint16(buf[16:18], leaf.PhysicalOrdinal)
	binary.LittleEndian.PutUint16(buf[18:20], uint16(nameLen))
	copy(buf[20:], leaf.LogicalName)
	for i, id := range leaf.FieldPath {
		binary.LittleEndian.PutUint16(buf[20+nameLen+2*i:], uint16(id))
	}
	return buf
}

// decodeSysColumnRowV2 parses a v2 sys_columns row (logical or leaf).
func decodeSysColumnRowV2(row []byte) (sysColumnRowV2, error) {
	if len(row) < 20 || row[0] != sysRowTagV2 {
		return sysColumnRowV2{}, ErrCorruptedCatalog
	}
	kind := row[1]
	if kind != sysColKindLogical && kind != sysColKindLeaf {
		return sysColumnRowV2{}, ErrCorruptedCatalog
	}

	parsed := sysColumnRowV2{kind: kind}
	parsed.tableID = binary.LittleEndian.Uint32(row[2:6])
	parsed.columnID = binary.LittleEndian.Uint16(row[6:8])
	parsed.parentID = binary.LittleEndian.Uint16(row[8:10])
	parsed.typeID = encoding.TypeID(binary.LittleEndian.Uint16(row[10:12]))
	flags := row[12]
	parsed.nullable = flags&sysColFlagNullable != 0
	parsed.isPrimary = flags&sysColFlagPrimary != 0
	parsed.isUnique = flags&sysColFlagUnique != 0
	parsed.isAutoIncrement = flags&sysColFlagAutoIncrement != 0
	parsed.fieldOffset = binary.LittleEndian.Uint16(row[13:15])
	pathLen := int(row[15])
	parsed.ordinal = binary.LittleEndian.Uint16(row[16:18])
	nameLen := int(binary.LittleEndian.Uint16(row[18:20]))
	if len(row) < 20+nameLen+2*pathLen {
		return sysColumnRowV2{}, ErrCorruptedCatalog
	}
	if parsed.columnID == 0 {
		return sysColumnRowV2{}, ErrCorruptedCatalog
	}
	if kind == sysColKindLogical {
		if pathLen != 0 {
			return sysColumnRowV2{}, ErrCorruptedCatalog
		}
	} else if parsed.parentID == 0 || pathLen == 0 {
		// Every physical leaf must name its logical parent column and carry
		// at least one field ID — otherwise the identity mapping is broken.
		return sysColumnRowV2{}, ErrCorruptedCatalog
	}

	parsed.name = row[20 : 20+nameLen]
	if pathLen > 0 {
		parsed.path = make([]FieldID, pathLen)
		for i := range pathLen {
			id := binary.LittleEndian.Uint16(row[20+nameLen+2*i:])
			if id == 0 {
				return sysColumnRowV2{}, ErrCorruptedCatalog
			}
			parsed.path[i] = FieldID(id)
		}
	}
	if kind == sysColKindLogical {
		rest := row[20+nameLen:]
		if flags&sysColFlagHasDefault != 0 {
			def, n, err := decodeColumnDefault(rest)
			if err != nil {
				return sysColumnRowV2{}, err
			}
			parsed.def = def
			rest = rest[n:]
		}
		if flags&sysColFlagHasForeignKey != 0 {
			fk, n, err := decodeForeignKey(rest)
			if err != nil {
				return sysColumnRowV2{}, err
			}
			parsed.fk = fk
			rest = rest[n:]
		}
		if flags&sysColFlagHasCheck != 0 {
			if len(rest) < 4 {
				return sysColumnRowV2{}, ErrCorruptedCatalog
			}
			n := uint64(binary.LittleEndian.Uint32(rest[0:4]))
			if uint64(len(rest)) < 4+n {
				return sysColumnRowV2{}, ErrCorruptedCatalog
			}
			parsed.check = string(rest[4 : 4+n])
		}
	}
	return parsed, nil
}

// decodeColumnDefault parses a column default blob appended to a sys_columns
// row, returning the blob and the number of bytes it consumed.
func decodeColumnDefault(b []byte) (ColumnDefault, int, error) {
	if len(b) == 0 {
		return ColumnDefault{}, 0, ErrCorruptedCatalog
	}
	switch b[0] {
	case sysDefaultKindNow:
		return ColumnDefault{Kind: DefaultNow}, 1, nil
	case sysDefaultKindLiteral:
		if len(b) < 2 {
			return ColumnDefault{}, 0, ErrCorruptedCatalog
		}
		switch b[1] {
		case sysDefaultValNull:
			return ColumnDefault{Kind: DefaultLiteral}, 2, nil
		case sysDefaultValInt:
			if len(b) < 10 {
				return ColumnDefault{}, 0, ErrCorruptedCatalog
			}
			return ColumnDefault{
				Kind:  DefaultLiteral,
				Value: int64(binary.LittleEndian.Uint64(b[2:10])),
			}, 10, nil
		case sysDefaultValFloat:
			if len(b) < 10 {
				return ColumnDefault{}, 0, ErrCorruptedCatalog
			}
			return ColumnDefault{
				Kind:  DefaultLiteral,
				Value: math.Float64frombits(binary.LittleEndian.Uint64(b[2:10])),
			}, 10, nil
		case sysDefaultValBool:
			if len(b) < 3 {
				return ColumnDefault{}, 0, ErrCorruptedCatalog
			}
			return ColumnDefault{Kind: DefaultLiteral, Value: b[2] != 0}, 3, nil
		case sysDefaultValText:
			if len(b) < 6 {
				return ColumnDefault{}, 0, ErrCorruptedCatalog
			}
			n := int(binary.LittleEndian.Uint32(b[2:6]))
			if len(b) < 6+n {
				return ColumnDefault{}, 0, ErrCorruptedCatalog
			}
			return ColumnDefault{Kind: DefaultLiteral, Value: string(b[6 : 6+n])}, 6 + n, nil
		default:
			return ColumnDefault{}, 0, ErrCorruptedCatalog
		}
	default:
		return ColumnDefault{}, 0, ErrCorruptedCatalog
	}
}

// encodeSysCompositeRowV2 serializes a composite type row.
// Layout: tag, kind, typeID u16, nameLen u16, fieldCount u16, name, then per
// field: fieldID u16, nameLen u16, name, typeID u16, notNull u8.
func encodeSysCompositeRowV2(dst []byte, ct *CompositeTypeSchema) []byte {
	nameLen := len(ct.Name)
	fieldsLen := 0
	for _, f := range ct.Fields {
		fieldsLen += 2 + 2 + len(f.Name) + 2 + 1
	}
	rowLen := 8 + nameLen + fieldsLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	buf[0] = sysRowTagV2
	buf[1] = sysTypeKindComposite
	binary.LittleEndian.PutUint16(buf[2:4], uint16(ct.TypeID))
	binary.LittleEndian.PutUint16(buf[4:6], uint16(nameLen))
	binary.LittleEndian.PutUint16(buf[6:8], uint16(len(ct.Fields)))
	off := 8
	copy(buf[off:], ct.Name)
	off += nameLen
	for _, f := range ct.Fields {
		binary.LittleEndian.PutUint16(buf[off:], uint16(f.ID))
		off += 2
		binary.LittleEndian.PutUint16(buf[off:], uint16(len(f.Name)))
		off += 2
		copy(buf[off:], f.Name)
		off += len(f.Name)
		binary.LittleEndian.PutUint16(buf[off:], uint16(f.TypeID))
		off += 2
		if f.NotNull {
			buf[off] = 1
		} else {
			buf[off] = 0
		}
		off++
	}
	return buf
}

// encodeSysTombstoneRowV2 serializes a dropped-type tombstone row.
func encodeSysTombstoneRowV2(dst []byte, typeID encoding.TypeID) []byte {
	const rowLen = 8
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}
	buf[0] = sysRowTagV2
	buf[1] = sysTypeKindTombstone
	binary.LittleEndian.PutUint16(buf[2:4], uint16(typeID))
	binary.LittleEndian.PutUint16(buf[4:6], 0) // nameLen
	binary.LittleEndian.PutUint16(buf[6:8], 0) // fieldCount
	return buf
}

// decodeSysTypeRowV2 parses a v2 sys_types row (composite or tombstone).
func decodeSysTypeRowV2(
	row []byte,
) (kind byte, typeID encoding.TypeID, name string, fields []CompositeField, err error) {
	if len(row) < 8 || row[0] != sysRowTagV2 {
		return 0, 0, "", nil, ErrCorruptedCatalog
	}
	kind = row[1]
	if kind != sysTypeKindComposite && kind != sysTypeKindTombstone {
		return 0, 0, "", nil, ErrCorruptedCatalog
	}

	typeID = encoding.TypeID(binary.LittleEndian.Uint16(row[2:4]))
	nameLen := int(binary.LittleEndian.Uint16(row[4:6]))
	fieldCount := int(binary.LittleEndian.Uint16(row[6:8]))
	if len(row) < 8+nameLen {
		return 0, 0, "", nil, ErrCorruptedCatalog
	}

	name = string(row[8 : 8+nameLen])
	off := 8 + nameLen

	if kind == sysTypeKindTombstone {
		if nameLen != 0 || fieldCount != 0 || off != len(row) {
			return 0, 0, "", nil, ErrCorruptedCatalog
		}
		return kind, typeID, "", nil, nil
	}

	// Composites must carry a name and at least one field, and field IDs must
	// be unique within the type — otherwise leaf paths become ambiguous.
	if nameLen == 0 || fieldCount == 0 || fieldCount > MaxTypeFieldsPerType {
		return 0, 0, "", nil, ErrCorruptedCatalog
	}
	if fieldCount > 0 {
		fields = make([]CompositeField, 0, fieldCount)
	}
	for range fieldCount {
		if off+2 > len(row) {
			return 0, 0, "", nil, ErrCorruptedCatalog
		}
		fieldID := binary.LittleEndian.Uint16(row[off:])
		off += 2
		if off+2 > len(row) || fieldID == 0 {
			return 0, 0, "", nil, ErrCorruptedCatalog
		}
		fNameLen := int(binary.LittleEndian.Uint16(row[off:]))
		off += 2
		if off+fNameLen+2+1 > len(row) {
			return 0, 0, "", nil, ErrCorruptedCatalog
		}
		fName := string(row[off : off+fNameLen])
		off += fNameLen
		fTypeID := encoding.TypeID(binary.LittleEndian.Uint16(row[off:]))
		off += 2
		notNullByte := row[off]
		off++
		if notNullByte > 1 {
			return 0, 0, "", nil, ErrCorruptedCatalog
		}
		fields = append(fields, CompositeField{
			ID:      FieldID(fieldID),
			Name:    fName,
			TypeID:  fTypeID,
			NotNull: notNullByte == 1,
		})
		for j := range len(fields) - 1 {
			if fields[j].ID == fields[len(fields)-1].ID {
				return 0, 0, "", nil, ErrCorruptedCatalog
			}
		}
	}
	if off != len(row) {
		return 0, 0, "", nil, ErrCorruptedCatalog
	}
	return kind, typeID, name, fields, nil
}

func encodeSysIndexesRow(
	dst []byte,
	indexID, tableID uint32,
	name []byte,
	rootPageID uint32,
	isUnique, isText bool,
	column []byte,
) []byte {
	nameLen := len(name)
	colLen := len(column)
	rowLen := 4 + 25 + nameLen + 2 + colLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	buf[0] = sysRowTagV2 // carries the indexed column path
	// buf[1] is a flags byte: bit 0 marks a full-text (trigram) index. Older
	// rows wrote 0x00, so a plain index decodes as IsText=false.
	if isText {
		buf[1] = 0x01
	} else {
		buf[1] = 0x00
	}
	binary.LittleEndian.PutUint16(buf[2:4], uint16(nameLen))

	binary.LittleEndian.PutUint64(buf[4:12], uint64(indexID))
	binary.LittleEndian.PutUint64(buf[12:20], uint64(tableID))
	binary.LittleEndian.PutUint64(buf[20:28], uint64(rootPageID))
	if isUnique {
		buf[28] = 0x01
	} else {
		buf[28] = 0x00
	}

	copy(buf[29:], name)
	binary.LittleEndian.PutUint16(buf[29+nameLen:31+nameLen], uint16(colLen))
	copy(buf[31+nameLen:], column)
	return buf
}

func decodeSysIndexesRow(
	row []byte,
) (indexID, tableID uint32, name []byte, rootPageID uint32, isUnique, isText bool, column []byte, err error) {
	if len(row) < 29 || row[0] != sysRowTagV2 {
		return 0, 0, nil, 0, false, false, nil, ErrCorruptedCatalog
	}

	nameLen := int(binary.LittleEndian.Uint16(row[2:4]))
	if len(row) < 29+nameLen {
		return 0, 0, nil, 0, false, false, nil, ErrCorruptedCatalog
	}

	rawIndexID := binary.LittleEndian.Uint64(row[4:12])
	rawTableID := binary.LittleEndian.Uint64(row[12:20])
	rawRootPageID := binary.LittleEndian.Uint64(row[20:28])
	if rawIndexID > math.MaxUint32 || rawTableID > math.MaxUint32 ||
		rawRootPageID > math.MaxUint32 {
		return 0, 0, nil, 0, false, false, nil, ErrCorruptedCatalog
	}
	indexID = uint32(rawIndexID)
	tableID = uint32(rawTableID)
	rootPageID = uint32(rawRootPageID)
	isUnique = row[28] == 0x01
	isText = row[1]&0x01 == 0x01

	name = row[29 : 29+nameLen]
	if len(row) < 31+nameLen {
		return 0, 0, nil, 0, false, false, nil, ErrCorruptedCatalog
	}
	colLen := int(binary.LittleEndian.Uint16(row[29+nameLen : 31+nameLen]))
	if len(row) < 31+nameLen+colLen {
		return 0, 0, nil, 0, false, false, nil, ErrCorruptedCatalog
	}
	column = row[31+nameLen : 31+nameLen+colLen]
	return indexID, tableID, name, rootPageID, isUnique, isText, column, nil
}

// splitNUL splits a combined string on the first NUL separator byte.
func splitNUL(s string) []string {
	for i := range len(s) {
		if s[i] == 0x00 {
			return []string{s[:i], s[i+1:]}
		}
	}
	return []string{s}
}

// IndexName returns the name of an index from the arena without allocations.
func (c *Catalog) IndexName(idx *IndexSchema) string {
	if idx == nil || idx.NameLen == 0 {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	arenaLen := int64(len(c.arena))
	start := int64(idx.NameOffset)
	end := start + int64(idx.NameLen)
	if start >= arenaLen || end > arenaLen {
		return ""
	}
	return string(c.arena[start:end])
}
