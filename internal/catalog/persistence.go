package catalog

import (
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// ErrCorruptedCatalog indicates the catalog slotted pages contain invalid data or layout.
var ErrCorruptedCatalog = errors.New("corrupted catalog on-disk state")

// SetCreatedAt sets the default creation timestamp for catalog tables.
func (c *Catalog) SetCreatedAt(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.createdAt = t
}

// SerializePages serializes all in-memory catalog metadata (sys_tables, sys_columns, sys_indexes,
// sys_types, sys_enums) into 8KB slotted pages for Page IDs 2–6.
func (c *Catalog) SerializePages() (map[uint32]*page.SlottedPage, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	pages := make(map[uint32]*page.SlottedPage, 5)
	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		pages[pageID] = page.NewSlottedPage(page.PageTypeHeap)
	}

	createdAt := c.createdAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	createdTZ := TimestampTZFromTime(createdAt)

	var rowBuf [512]byte

	// Page 2: sys_tables
	sysTablesPage := pages[SysTablesPageID]
	for i := range c.tables {
		tbl := &c.tables[i]
		nameBytes := c.arena[tbl.NameOffset : tbl.NameOffset+uint32(tbl.NameLen)]
		rowBytes, err := encodeSysTablesRow(rowBuf[:], tbl.TableID, nameBytes, tbl.RootPageID, createdTZ)
		if err != nil {
			return nil, err
		}
		if _, err := sysTablesPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}

	// Page 3: sys_columns
	sysColumnsPage := pages[SysColumnsPageID]
	for i := range c.columns {
		col := &c.columns[i]
		nameBytes := c.arena[col.NameOffset : col.NameOffset+uint32(col.NameLen)]
		rowBytes := encodeSysColumnsRow(
			rowBuf[:],
			col.TableID,
			col.ColumnID,
			nameBytes,
			col.TypeID,
			col.IsNullable,
			col.FieldOffset,
		)
		if _, err := sysColumnsPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}

	// Page 4: sys_indexes
	sysIndexesPage := pages[SysIndexesPageID]
	for i := range c.indexes {
		idx := &c.indexes[i]
		nameBytes := c.arena[idx.NameOffset : idx.NameOffset+uint32(idx.NameLen)]
		rowBytes := encodeSysIndexesRow(rowBuf[:], idx.IndexID, idx.TableID, nameBytes, idx.RootPageID, idx.IsUnique)
		if _, err := sysIndexesPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}

	// Page 5: sys_types (one row per registered composite type)
	sysTypesPage := pages[SysTypesPageID]
	for _, id := range c.typeOrder {
		entry := c.typesByID[id]
		if entry == nil || entry.kind != TypeKindComposite {
			continue
		}
		ct := entry.composite
		rowBytes := encodeSysTypesRow(rowBuf[:], ct.TypeID, ct.Name, ct.Fields)
		if _, err := sysTypesPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}

	// Page 6: sys_enums (one row per enum value)
	sysEnumsPage := pages[SysEnumsPageID]
	for _, id := range c.typeOrder {
		entry := c.typesByID[id]
		if entry == nil || entry.kind != TypeKindEnum {
			continue
		}
		et := entry.enum
		for valueIndex, valueString := range et.Values {
			rowBytes := encodeSysEnumsRow(rowBuf[:], uint16(et.TypeID), uint16(valueIndex), et.Name, valueString)
			if _, err := sysEnumsPage.Insert(rowBytes); err != nil {
				return nil, err
			}
		}
	}

	return pages, nil
}

// Save serializes the catalog and persists Pages 2–6 directly to storage via storage.IO.
func (c *Catalog) Save(io storage.IO) error {
	pages, err := c.SerializePages()
	if err != nil {
		return err
	}

	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		sp := pages[pageID]
		if err := io.WritePage(page.ID(pageID), sp.Data()); err != nil {
			return err
		}
	}
	return nil
}

// DeserializeCatalog reconstructs an in-memory Catalog from Page 2–6 slotted pages.
func DeserializeCatalog(pages map[uint32]*page.SlottedPage) (*Catalog, error) {
	if pages == nil {
		return nil, ErrCorruptedCatalog
	}

	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		sp, ok := pages[pageID]
		if !ok || sp == nil || sp.PageType() != page.PageTypeHeap {
			return nil, ErrCorruptedCatalog
		}
	}

	// Load sys_tables (Page 2)
	sysTablesPage := pages[SysTablesPageID]
	tableSlots := sysTablesPage.SlotCount()

	// Pre-read slot counts to size initial capacities
	sysColumnsPage := pages[SysColumnsPageID]
	colSlots := sysColumnsPage.SlotCount()
	sysIndexesPage := pages[SysIndexesPageID]
	idxSlots := sysIndexesPage.SlotCount()

	cat := &Catalog{
		arena:             make([]byte, 0, 4096),
		tables:            make([]TableSchema, 0, tableSlots),
		columns:           make([]ColumnSchema, 0, colSlots),
		indexes:           make([]IndexSchema, 0, idxSlots),
		typesByID:         make(map[TypeID]*typeEntry, 32),
		typesByName:       make(map[string]TypeID, 32),
		typeOrder:         make([]TypeID, 0, 16),
		tombstonedTypeIDs: make(map[TypeID]struct{}),
		nextTypeID:        int(FirstUserTypeID),
	}
	cat.registerBaseTypes()

	var maxTableID uint32
	var firstCreated TimestampTZ

	for i := range tableSlots {
		row, err := sysTablesPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		tableID, nameBytes, rootPageID, createdTZ, err := decodeSysTablesRow(row)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			// Restore the catalog creation timestamp so re-serialization is
			// stable; previously it was discarded and every checkpoint after a
			// reload re-stamped all tables with time.Now().
			firstCreated = createdTZ
		}

		nameOffset, err := safeUint32(len(cat.arena))
		if err != nil {
			return nil, err
		}
		nameLen, err := safeUint16(len(nameBytes))
		if err != nil {
			return nil, err
		}
		cat.arena = append(cat.arena, nameBytes...)

		cat.tables = append(cat.tables, TableSchema{
			TableID:     tableID,
			NameOffset:  nameOffset,
			NameLen:     nameLen,
			RootPageID:  rootPageID,
			ColumnStart: 0,
			ColumnCount: 0,
		})

		if tableID > maxTableID {
			maxTableID = tableID
		}
	}

	// Load sys_columns (Page 3)
	for i := range colSlots {
		row, err := sysColumnsPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		tableID, colID, cNameBytes, typeID, isNullable, fieldOffset, err := decodeSysColumnsRow(row)
		if err != nil {
			return nil, err
		}

		cNameOffset, err := safeUint32(len(cat.arena))
		if err != nil {
			return nil, err
		}
		cNameLen, err := safeUint16(len(cNameBytes))
		if err != nil {
			return nil, err
		}
		cat.arena = append(cat.arena, cNameBytes...)

		cat.columns = append(cat.columns, ColumnSchema{
			TableID:     tableID,
			ColumnID:    colID,
			NameOffset:  cNameOffset,
			NameLen:     cNameLen,
			TypeID:      typeID,
			IsNullable:  isNullable,
			FieldOffset: fieldOffset,
		})
	}

	// Link columns to tables
	for i := range cat.tables {
		tbl := &cat.tables[i]
		var start uint16
		var count uint16
		found := false
		for j := range cat.columns {
			if cat.columns[j].TableID == tbl.TableID {
				if !found {
					start = uint16(j)
					found = true
				}
				count++
			}
		}
		tbl.ColumnStart = start
		tbl.ColumnCount = count
	}

	// Load sys_indexes (Page 4)
	for i := range idxSlots {
		row, err := sysIndexesPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		indexID, tableID, idxNameBytes, rootPageID, isUnique, err := decodeSysIndexesRow(row)
		if err != nil {
			return nil, err
		}

		idxNameOffset, err := safeUint32(len(cat.arena))
		if err != nil {
			return nil, err
		}
		idxNameLen, err := safeUint16(len(idxNameBytes))
		if err != nil {
			return nil, err
		}
		cat.arena = append(cat.arena, idxNameBytes...)

		cat.indexes = append(cat.indexes, IndexSchema{
			IndexID:    indexID,
			TableID:    tableID,
			NameOffset: idxNameOffset,
			NameLen:    idxNameLen,
			RootPageID: rootPageID,
			IsUnique:   isUnique,
		})
	}

	// Load sys_types (Page 5): composites restore under their persisted TypeIDs
	sysTypesPage := pages[SysTypesPageID]
	typesSlots := sysTypesPage.SlotCount()
	for i := range typesSlots {
		row, err := sysTypesPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		typeID, name, fields, err := decodeSysTypesRow(row)
		if err != nil {
			return nil, err
		}

		cat.restoreCompositeLocked(&CompositeTypeSchema{
			TypeID: typeID,
			Name:   name,
			Fields: fields,
		})
	}
	cat.computeCompositeDepthsLocked()

	// Load sys_enums (Page 6): one row per enum value, grouped by (typeID, name)
	sysEnumsPage := pages[SysEnumsPageID]
	enumSlots := sysEnumsPage.SlotCount()
	enumOrder := make([]TypeID, 0, 8)
	enumByID := make(map[uint16]*EnumTypeSchema, 8)
	for i := range enumSlots {
		row, err := sysEnumsPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		enumID, valueIndex, enumName, valueString, err := decodeSysEnumsRow(row)
		if err != nil {
			return nil, err
		}

		et, ok := enumByID[enumID]
		if !ok {
			et = &EnumTypeSchema{
				TypeID: TypeID(enumID),
				Name:   enumName,
				Values: make([]string, 0, 4),
			}
			enumByID[enumID] = et
			enumOrder = append(enumOrder, TypeID(enumID))
		}

		// Expand value slice to fit the value index
		for int(valueIndex) >= len(et.Values) {
			et.Values = append(et.Values, "")
		}
		et.Values[valueIndex] = valueString
	}

	// Preserve registration order and advance the watermark monotonically
	for _, typeID := range enumOrder {
		cat.restoreEnumLocked(enumByID[uint16(typeID)])
	}

	cat.nextTableID = maxTableID + 1
	if cat.nextTableID <= SysEnumsTableID {
		cat.nextTableID = SysEnumsTableID + 1
	}

	if firstCreated.Nanos != 0 {
		cat.createdAt = firstCreated.ToTime()
	}

	return cat, nil
}

// LoadCatalog reads Pages 2–6 from storage.IO and reconstructs the in-memory catalog.
func LoadCatalog(io storage.IO) (*Catalog, error) {
	pages := make(map[uint32]*page.SlottedPage, 5)
	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		buf := make([]byte, page.PageSize)
		if err := io.ReadPage(page.ID(pageID), buf); err != nil {
			return nil, err
		}
		sp, err := page.WrapSlottedPage(buf)
		if err != nil {
			return nil, err
		}
		pages[pageID] = sp
	}

	return DeserializeCatalog(pages)
}

// Row encoding & decoding helpers

func encodeSysTablesRow(
	dst []byte,
	tableID uint32,
	name []byte,
	rootPageID uint32,
	createdTZ TimestampTZ,
) ([]byte, error) {
	nameLen := len(name)
	rowLen := 4 + 26 + nameLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	// Header: 1B flags (0x01 Live), 1B nulls (0x00), 2B var end-offsets
	buf[0] = 0x01
	buf[1] = 0x00
	binary.LittleEndian.PutUint16(buf[2:4], uint16(nameLen))

	// Fixed fields: table_id (8B), root_page_id (8B), created_at (10B)
	binary.LittleEndian.PutUint64(buf[4:12], uint64(tableID))
	binary.LittleEndian.PutUint64(buf[12:20], uint64(rootPageID))
	if err := EncodeTimestampTZ(buf[20:30], createdTZ); err != nil {
		return nil, err
	}

	// Var field: table_name
	copy(buf[30:], name)
	return buf, nil
}

func decodeSysTablesRow(row []byte) (tableID uint32, name []byte, rootPageID uint32, createdTZ TimestampTZ, err error) {
	if len(row) < 30 {
		return 0, nil, 0, TimestampTZ{}, ErrCorruptedCatalog
	}
	if row[0] != 0x01 {
		return 0, nil, 0, TimestampTZ{}, ErrCorruptedCatalog
	}

	nameLen := int(binary.LittleEndian.Uint16(row[2:4]))
	if len(row) < 30+nameLen {
		return 0, nil, 0, TimestampTZ{}, ErrCorruptedCatalog
	}

	rawTableID := binary.LittleEndian.Uint64(row[4:12])
	rawRootPageID := binary.LittleEndian.Uint64(row[12:20])
	if rawTableID > math.MaxUint32 || rawRootPageID > math.MaxUint32 {
		return 0, nil, 0, TimestampTZ{}, ErrCorruptedCatalog
	}
	tableID = uint32(rawTableID)
	rootPageID = uint32(rawRootPageID)

	createdTZ, err = DecodeTimestampTZ(row[20:30])
	if err != nil {
		return 0, nil, 0, TimestampTZ{}, ErrCorruptedCatalog
	}

	name = row[30 : 30+nameLen]
	return tableID, name, rootPageID, createdTZ, nil
}

func encodeSysColumnsRow(
	dst []byte,
	tableID uint32,
	colID uint16,
	name []byte,
	typeID TypeID,
	isNullable bool,
	fieldOffset uint16,
) []byte {
	nameLen := len(name)
	rowLen := 4 + 33 + nameLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	buf[0] = 0x01
	buf[1] = 0x00
	binary.LittleEndian.PutUint16(buf[2:4], uint16(nameLen))

	binary.LittleEndian.PutUint64(buf[4:12], uint64(tableID))
	binary.LittleEndian.PutUint64(buf[12:20], uint64(colID))
	binary.LittleEndian.PutUint64(buf[20:28], uint64(typeID))
	if isNullable {
		buf[28] = 0x01
	} else {
		buf[28] = 0x00
	}
	binary.LittleEndian.PutUint64(buf[29:37], uint64(fieldOffset))

	copy(buf[37:], name)
	return buf
}

func decodeSysColumnsRow(
	row []byte,
) (tableID uint32, colID uint16, name []byte, typeID TypeID, isNullable bool, fieldOffset uint16, err error) {
	if len(row) < 37 {
		return 0, 0, nil, 0, false, 0, ErrCorruptedCatalog
	}
	if row[0] != 0x01 {
		return 0, 0, nil, 0, false, 0, ErrCorruptedCatalog
	}

	nameLen := int(binary.LittleEndian.Uint16(row[2:4]))
	if len(row) < 37+nameLen {
		return 0, 0, nil, 0, false, 0, ErrCorruptedCatalog
	}

	rawTableID := binary.LittleEndian.Uint64(row[4:12])
	rawColID := binary.LittleEndian.Uint64(row[12:20])
	rawTypeID := binary.LittleEndian.Uint64(row[20:28])
	rawFieldOffset := binary.LittleEndian.Uint64(row[29:37])
	if rawTableID > math.MaxUint32 || rawColID > math.MaxUint16 ||
		rawTypeID > math.MaxUint16 || rawFieldOffset > math.MaxUint16 {
		return 0, 0, nil, 0, false, 0, ErrCorruptedCatalog
	}
	tableID = uint32(rawTableID)
	colID = uint16(rawColID)
	typeID = TypeID(rawTypeID)
	isNullable = row[28] == 0x01
	fieldOffset = uint16(rawFieldOffset)

	name = row[37 : 37+nameLen]
	return tableID, colID, name, typeID, isNullable, fieldOffset, nil
}

func encodeSysIndexesRow(dst []byte, indexID, tableID uint32, name []byte, rootPageID uint32, isUnique bool) []byte {
	nameLen := len(name)
	rowLen := 4 + 25 + nameLen
	buf := dst
	if len(buf) < rowLen {
		buf = make([]byte, rowLen)
	} else {
		buf = buf[:rowLen]
	}

	buf[0] = 0x01
	buf[1] = 0x00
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
	return buf
}

func decodeSysIndexesRow(
	row []byte,
) (indexID, tableID uint32, name []byte, rootPageID uint32, isUnique bool, err error) {
	if len(row) < 29 {
		return 0, 0, nil, 0, false, ErrCorruptedCatalog
	}
	if row[0] != 0x01 {
		return 0, 0, nil, 0, false, ErrCorruptedCatalog
	}

	nameLen := int(binary.LittleEndian.Uint16(row[2:4]))
	if len(row) < 29+nameLen {
		return 0, 0, nil, 0, false, ErrCorruptedCatalog
	}

	rawIndexID := binary.LittleEndian.Uint64(row[4:12])
	rawTableID := binary.LittleEndian.Uint64(row[12:20])
	rawRootPageID := binary.LittleEndian.Uint64(row[20:28])
	if rawIndexID > math.MaxUint32 || rawTableID > math.MaxUint32 || rawRootPageID > math.MaxUint32 {
		return 0, 0, nil, 0, false, ErrCorruptedCatalog
	}
	indexID = uint32(rawIndexID)
	tableID = uint32(rawTableID)
	rootPageID = uint32(rawRootPageID)
	isUnique = row[28] == 0x01

	name = row[29 : 29+nameLen]
	return indexID, tableID, name, rootPageID, isUnique, nil
}

func encodeSysTypesRow(dst []byte, typeID TypeID, name string, fields []ColumnDef) []byte {
	encodedFields := encodeCompositeFieldDefs(fields)
	combinedLen := len(name) + 1 + len(encodedFields)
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
	binary.LittleEndian.PutUint64(buf[12:20], uint64(len(fields)))

	copy(buf[20:], name)
	buf[20+len(name)] = 0x00
	copy(buf[20+len(name)+1:], encodedFields)
	return buf
}

func decodeSysTypesRow(row []byte) (typeID TypeID, name string, fields []ColumnDef, err error) {
	if len(row) < 20 {
		return 0, "", nil, ErrCorruptedCatalog
	}
	if row[0] != 0x01 {
		return 0, "", nil, ErrCorruptedCatalog
	}

	nameLen := int(binary.LittleEndian.Uint16(row[2:4]))
	if len(row) < 20+nameLen {
		return 0, "", nil, ErrCorruptedCatalog
	}

	rawTypeID := binary.LittleEndian.Uint64(row[4:12])
	if rawTypeID > math.MaxUint16 {
		return 0, "", nil, ErrCorruptedCatalog
	}
	typeID = TypeID(rawTypeID)

	combined := string(row[20 : 20+nameLen])
	parts := strings.SplitN(combined, "\x00", 2)
	name = parts[0]
	if len(parts) > 1 {
		fields = decodeCompositeFieldDefs(parts[1])
	}

	return typeID, name, fields, nil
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
