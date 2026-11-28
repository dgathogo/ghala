package catalog

import (
	"errors"
	"slices"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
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
// sys_types, sys_enums) into slotted pages for SysTablesPageID–SysEnumsPageID.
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
	createdTZ := encoding.TimestampTZFromTime(createdAt)

	var rowBuf [512]byte

	// SysTablesPageID: sys_tables
	sysTablesPage := pages[SysTablesPageID]
	for i := range c.tables {
		tbl := &c.tables[i]
		nameBytes := c.arena[tbl.NameOffset : tbl.NameOffset+uint32(tbl.NameLen)]
		rowBytes, err := encodeSysTablesRow(
			rowBuf[:],
			tbl.TableID,
			nameBytes,
			tbl.RootPageID,
			createdTZ,
		)
		if err != nil {
			return nil, err
		}
		if _, err := sysTablesPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}

	// SysColumnsPageID: sys_columns (logical rows, then physical leaf rows)
	sysColumnsPage := pages[SysColumnsPageID]
	for i := range c.columns {
		col := &c.columns[i]
		nameBytes := c.arena[col.NameOffset : col.NameOffset+uint32(col.NameLen)]
		rowBytes, err := encodeSysColumnRowV2(rowBuf[:], *col, nameBytes)
		if err != nil {
			return nil, err
		}
		if _, err := sysColumnsPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}
	for i := range c.leaves {
		rowBytes := encodeSysLeafRowV2(rowBuf[:], c.leaves[i])
		if _, err := sysColumnsPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}

	// SysIndexesPageID: sys_indexes
	sysIndexesPage := pages[SysIndexesPageID]
	for i := range c.indexes {
		idx := &c.indexes[i]
		nameBytes := c.arena[idx.NameOffset : idx.NameOffset+uint32(idx.NameLen)]
		colBytes := c.arena[idx.ColumnOffset : idx.ColumnOffset+uint32(idx.ColumnLen)]
		rowBytes := encodeSysIndexesRow(
			rowBuf[:], idx.IndexID, idx.TableID, nameBytes, idx.RootPageID, idx.IsUnique, idx.IsText, colBytes,
		)
		if _, err := sysIndexesPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}

	// SysTypesPageID: sys_types (composite rows, then sorted tombstone rows)
	sysTypesPage := pages[SysTypesPageID]
	for _, id := range c.typeOrder {
		entry := c.typesByID[id]
		if entry == nil || entry.kind != TypeKindComposite {
			continue
		}
		ct := entry.composite
		rowBytes := encodeSysCompositeRowV2(rowBuf[:], ct)
		if _, err := sysTypesPage.Insert(rowBytes); err != nil {
			return nil, err
		}
	}
	if len(c.tombstonedTypeIDs) > 0 {
		tombIDs := make([]encoding.TypeID, 0, len(c.tombstonedTypeIDs))
		for id := range c.tombstonedTypeIDs {
			tombIDs = append(tombIDs, id)
		}
		slices.Sort(tombIDs)
		for _, id := range tombIDs {
			rowBytes := encodeSysTombstoneRowV2(rowBuf[:], id)
			if _, err := sysTypesPage.Insert(rowBytes); err != nil {
				return nil, err
			}
		}
	}

	// SysEnumsPageID: sys_enums (one row per enum value)
	sysEnumsPage := pages[SysEnumsPageID]
	for _, id := range c.typeOrder {
		entry := c.typesByID[id]
		if entry == nil || entry.kind != TypeKindEnum {
			continue
		}
		et := entry.enum
		for _, m := range et.Members {
			rowBytes := encodeSysEnumsRow(
				rowBuf[:],
				uint16(et.TypeID),
				uint16(m.Value),
				et.Name,
				m.Name,
			)
			if _, err := sysEnumsPage.Insert(rowBytes); err != nil {
				return nil, err
			}
		}
	}

	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		if sp, ok := pages[pageID]; ok {
			sp.SetPageLSN(c.pageLSNs[pageID])
		}
	}

	return pages, nil
}

// RestoreFromPages replaces the catalog's in-memory state from a previously
// serialized page snapshot, used to roll back in-memory catalog mutations when
// WAL logging or persistence fails during DDL.
func (c *Catalog) RestoreFromPages(pages map[uint32]*page.SlottedPage) error {
	restored, err := DeserializeCatalog(pages)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.arena = restored.arena
	c.tables = restored.tables
	c.columns = restored.columns
	c.indexes = restored.indexes
	c.leaves = restored.leaves
	c.typesByID = restored.typesByID
	c.typesByName = restored.typesByName
	c.typeOrder = restored.typeOrder
	c.tombstonedTypeIDs = restored.tombstonedTypeIDs
	c.nextTableID = restored.nextTableID
	c.nextIndexID = restored.nextIndexID
	c.nextTypeID = restored.nextTypeID
	c.pageLSNs = restored.pageLSNs
	return nil
}

// Save serializes the catalog and persists the system catalog pages directly to storage via storage.IO.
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

// DeserializeCatalog reconstructs an in-memory Catalog from SysTablesPageID–SysEnumsPageID slotted pages.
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

	// Load sys_tables (SysTablesPageID)
	sysTablesPage := pages[SysTablesPageID]
	tableSlots := sysTablesPage.SlotCount()

	// Pre-read slot counts to size initial capacities
	sysColumnsPage := pages[SysColumnsPageID]
	colSlots := sysColumnsPage.SlotCount()
	sysIndexesPage := pages[SysIndexesPageID]
	idxSlots := sysIndexesPage.SlotCount()

	cat := &Catalog{
		arena:       make([]byte, 0, 4096),
		tables:      make([]TableSchema, 0, tableSlots),
		columns:     make([]ColumnSchema, 0, colSlots),
		indexes:     make([]IndexSchema, 0, idxSlots),
		typesByID:   make(map[encoding.TypeID]*typeEntry, 16),
		typesByName: make(map[string]encoding.TypeID, 16),
		// typeOrder and tombstonedTypeIDs grow lazily on first use.
		nextTypeID:  int(encoding.FirstUserTypeID),
		nextIndexID: 1,
	}
	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		cat.pageLSNs[pageID] = pages[pageID].PageLSN()
	}
	cat.registerBaseTypes()

	var maxTableID uint32
	var firstCreated encoding.TimestampTZ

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
			// Restore the catalog creation timestamp so re-serialization after
			// a reload is byte-stable: a discarded timestamp would re-stamp
			// all tables with time.Now() on every checkpoint.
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

	// Load sys_columns (SysColumnsPageID): kind-discriminated rows route logical
	// columns and physical leaves into their respective stores.
	for i := range colSlots {
		row, err := sysColumnsPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		parsed, err := decodeSysColumnRowV2(row)
		if err != nil {
			return nil, err
		}

		if parsed.kind == sysColKindLeaf {
			cat.leaves = append(cat.leaves, LeafColumnSchema{
				TableID:         parsed.tableID,
				ColumnID:        parsed.columnID,
				ParentColumnID:  parsed.parentID,
				FieldPath:       parsed.path,
				LogicalName:     string(parsed.name),
				TypeID:          parsed.typeID,
				Nullable:        parsed.nullable,
				PhysicalOrdinal: parsed.ordinal,
			})
			continue
		}

		cNameOffset, err := safeUint32(len(cat.arena))
		if err != nil {
			return nil, err
		}
		cNameLen, err := safeUint16(len(parsed.name))
		if err != nil {
			return nil, err
		}
		cat.arena = append(cat.arena, parsed.name...)

		cat.columns = append(cat.columns, ColumnSchema{
			TableID:         parsed.tableID,
			ColumnID:        parsed.columnID,
			NameOffset:      cNameOffset,
			NameLen:         cNameLen,
			TypeID:          parsed.typeID,
			IsNullable:      parsed.nullable,
			IsPrimary:       parsed.isPrimary,
			IsUnique:        parsed.isUnique,
			IsAutoIncrement: parsed.isAutoIncrement,
			FieldOffset:     parsed.fieldOffset,
			Default:         parsed.def,
			ForeignKey:      parsed.fk,
			Check:           parsed.check,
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

	// Link leaves to tables (serialized contiguously per table)
	for i := range cat.tables {
		tbl := &cat.tables[i]
		var start uint16
		var count uint16
		found := false
		for j := range cat.leaves {
			if cat.leaves[j].TableID == tbl.TableID {
				if !found {
					start = uint16(j)
					found = true
				}
				count++
			}
		}
		tbl.LeafStart = start
		tbl.LeafCount = count
	}

	// Load sys_indexes (SysIndexesPageID)
	for i := range idxSlots {
		row, err := sysIndexesPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		indexID, tableID, idxNameBytes, rootPageID, isUnique, isText, idxColBytes, err := decodeSysIndexesRow(
			row,
		)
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

		idxColOffset, err := safeUint32(len(cat.arena))
		if err != nil {
			return nil, err
		}
		idxColLen, err := safeUint16(len(idxColBytes))
		if err != nil {
			return nil, err
		}
		cat.arena = append(cat.arena, idxColBytes...)

		cat.indexes = append(cat.indexes, IndexSchema{
			IndexID:      indexID,
			TableID:      tableID,
			NameOffset:   idxNameOffset,
			NameLen:      idxNameLen,
			ColumnOffset: idxColOffset,
			ColumnLen:    idxColLen,
			RootPageID:   rootPageID,
			IsUnique:     isUnique,
			IsText:       isText,
		})
		if indexID >= cat.nextIndexID {
			cat.nextIndexID = indexID + 1
		}
	}

	// Load sys_types (SysTypesPageID): kind-discriminated rows are composites or tombstones; both
	// advance the watermark monotonically (type IDs are never reused).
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

		kind, typeID, name, fields, err := decodeSysTypeRowV2(row)
		if err != nil {
			return nil, err
		}

		if kind == sysTypeKindTombstone {
			if cat.tombstonedTypeIDs == nil {
				cat.tombstonedTypeIDs = make(map[encoding.TypeID]struct{}, 4)
			}
			cat.tombstonedTypeIDs[typeID] = struct{}{}
			if int(typeID) >= cat.nextTypeID {
				cat.nextTypeID = int(typeID) + 1
			}
			continue
		}

		cat.restoreCompositeLocked(&CompositeTypeSchema{
			TypeID: typeID,
			Name:   name,
			Fields: fields,
		})
	}
	if err := cat.computeCompositeDepthsLocked(); err != nil {
		return nil, ErrCorruptedCatalog
	}

	// Load sys_enums (SysEnumsPageID): one row per enum value, grouped by (typeID, name)
	sysEnumsPage := pages[SysEnumsPageID]
	enumSlots := sysEnumsPage.SlotCount()
	var enumOrder []encoding.TypeID
	var enumByID map[uint16]*EnumTypeSchema
	if enumSlots > 0 {
		enumByID = make(map[uint16]*EnumTypeSchema, enumSlots)
	}
	for i := range enumSlots {
		row, err := sysEnumsPage.Get(i)
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) {
				continue
			}
			return nil, ErrCorruptedCatalog
		}

		enumID, memberValue, enumName, valueString, err := decodeSysEnumsRow(row)
		if err != nil {
			return nil, err
		}

		et, ok := enumByID[enumID]
		if !ok {
			et = &EnumTypeSchema{
				TypeID:  encoding.TypeID(enumID),
				Name:    enumName,
				Members: make([]EnumMember, 0, 4),
			}
			enumByID[enumID] = et
			enumOrder = append(enumOrder, encoding.TypeID(enumID))
		}

		// Rows are written in declaration order, so appending in slot order
		// preserves it. The value field is the declared 16-bit member value,
		// bit-extended from int16.
		et.Members = append(et.Members, EnumMember{Name: valueString, Value: int16(memberValue)})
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

// LoadCatalog reads the system catalog pages from storage.IO and reconstructs the in-memory catalog.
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
