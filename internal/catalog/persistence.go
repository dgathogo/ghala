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
// sys_types, sys_enums) into slotted pages starting at SysTablesPageID–SysEnumsPageID.
// When a system table exceeds one 8 KiB page, continuation pages are chained via NextPageID.
func (c *Catalog) SerializePages() (map[uint32]*page.SlottedPage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	pages := make(map[uint32]*page.SlottedPage, 5)
	tails := make(map[uint32]uint32, 5)
	usedOverflow := [SysEnumsPageID + 1]int{}
	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		pages[pageID] = page.NewSlottedPage(page.PageTypeHeap)
		tails[pageID] = pageID
	}

	insertRow := func(rootID uint32, row []byte) error {
		curID := tails[rootID]
		curPage := pages[curID]
		if _, err := curPage.Insert(row); err == nil {
			return nil
		} else if !errors.Is(err, page.ErrPageFull) {
			return err
		}
		var nextID uint32
		idx := usedOverflow[rootID]
		if idx < len(c.overflowPages[rootID]) {
			nextID = c.overflowPages[rootID][idx]
		} else {
			if c.allocPage == nil {
				return page.ErrPageFull
			}
			allocID, aerr := c.allocPage()
			if aerr != nil {
				return aerr
			}
			nextID = allocID
			c.overflowPages[rootID] = append(c.overflowPages[rootID], nextID)
		}
		usedOverflow[rootID]++
		curPage.SetNextPageID(page.ID(nextID))
		nextPage := page.NewSlottedPage(page.PageTypeHeap)
		pages[nextID] = nextPage
		tails[rootID] = nextID
		_, err := nextPage.Insert(row)
		return err
	}

	createdAt := c.createdAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	createdTZ := encoding.TimestampTZFromTime(createdAt)

	rowBuf := make([]byte, page.MaxRowSize)

	// SysTablesPageID: sys_tables
	for i := range c.tables {
		tbl := &c.tables[i]
		nameBytes := c.arena[tbl.NameOffset : tbl.NameOffset+uint32(tbl.NameLen)]
		rowBytes, err := encodeSysTablesRow(
			rowBuf,
			tbl.TableID,
			nameBytes,
			tbl.RootPageID,
			createdTZ,
		)
		if err != nil {
			return nil, err
		}
		if err := insertRow(SysTablesPageID, rowBytes); err != nil {
			return nil, err
		}
	}

	// SysColumnsPageID: sys_columns (logical rows, then physical leaf rows)
	for i := range c.columns {
		col := &c.columns[i]
		nameBytes := c.arena[col.NameOffset : col.NameOffset+uint32(col.NameLen)]
		rowBytes, err := encodeSysColumnRowV2(rowBuf, *col, nameBytes)
		if err != nil {
			return nil, err
		}
		if err := insertRow(SysColumnsPageID, rowBytes); err != nil {
			return nil, err
		}
	}
	for i := range c.leaves {
		rowBytes := encodeSysLeafRowV2(rowBuf, c.leaves[i])
		if err := insertRow(SysColumnsPageID, rowBytes); err != nil {
			return nil, err
		}
	}

	// SysIndexesPageID: sys_indexes
	for i := range c.indexes {
		idx := &c.indexes[i]
		nameBytes := c.arena[idx.NameOffset : idx.NameOffset+uint32(idx.NameLen)]
		colBytes := c.arena[idx.ColumnOffset : idx.ColumnOffset+uint32(idx.ColumnLen)]
		rowBytes := encodeSysIndexesRow(
			rowBuf, idx.IndexID, idx.TableID, nameBytes, idx.RootPageID, idx.IsUnique, idx.IsText, colBytes,
		)
		if err := insertRow(SysIndexesPageID, rowBytes); err != nil {
			return nil, err
		}
	}

	// SysTypesPageID: sys_types (composite rows, then sorted tombstone rows)
	for _, id := range c.typeOrder {
		entry := c.typesByID[id]
		if entry == nil || entry.kind != TypeKindComposite {
			continue
		}
		ct := entry.composite
		rowBytes := encodeSysCompositeRowV2(rowBuf, ct)
		if err := insertRow(SysTypesPageID, rowBytes); err != nil {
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
			rowBytes := encodeSysTombstoneRowV2(rowBuf, id)
			if err := insertRow(SysTypesPageID, rowBytes); err != nil {
				return nil, err
			}
		}
	}

	// SysEnumsPageID: sys_enums (one row per enum value)
	for _, id := range c.typeOrder {
		entry := c.typesByID[id]
		if entry == nil || entry.kind != TypeKindEnum {
			continue
		}
		et := entry.enum
		for _, m := range et.Members {
			rowBytes := encodeSysEnumsRow(
				rowBuf,
				uint16(et.TypeID),
				uint16(m.Value),
				et.Name,
				m.Name,
			)
			if err := insertRow(SysEnumsPageID, rowBytes); err != nil {
				return nil, err
			}
		}
	}

	for pageID, sp := range pages {
		if lsn, ok := c.pageLSNs[pageID]; ok {
			sp.SetPageLSN(lsn)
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
	c.overflowPages = restored.overflowPages
	return nil
}

// Save serializes the catalog and persists all system catalog pages (including
// any chained continuation pages) directly to storage via storage.IO.
func (c *Catalog) Save(io storage.IO) error {
	pages, err := c.SerializePages()
	if err != nil {
		return err
	}

	ids := make([]uint32, 0, len(pages))
	for pageID := range pages {
		ids = append(ids, pageID)
	}
	slices.Sort(ids)
	for _, pageID := range ids {
		sp := pages[pageID]
		sp.StampChecksum()
		if err := io.WritePage(page.ID(pageID), sp.Data()); err != nil {
			return err
		}
	}
	return nil
}

// catalogChain collects all slotted pages belonging to the chain rooted at rootID.
func catalogChain(pages map[uint32]*page.SlottedPage, rootID uint32) ([]*page.SlottedPage, []uint32, error) {
	var chain []*page.SlottedPage
	var overflowIDs []uint32
	seen := make(map[uint32]struct{}, 4)
	curID := rootID
	for curID != 0 {
		if _, dup := seen[curID]; dup {
			return nil, nil, ErrCorruptedCatalog
		}
		seen[curID] = struct{}{}
		sp, ok := pages[curID]
		if !ok || sp == nil || sp.PageType() != page.PageTypeHeap {
			return nil, nil, ErrCorruptedCatalog
		}
		chain = append(chain, sp)
		if curID != rootID {
			overflowIDs = append(overflowIDs, curID)
		}
		curID = uint32(sp.NextPageID())
	}
	return chain, overflowIDs, nil
}

// DeserializeCatalog reconstructs an in-memory Catalog from SysTablesPageID–SysEnumsPageID
// slotted pages and any chained continuation pages.
func DeserializeCatalog(pages map[uint32]*page.SlottedPage) (*Catalog, error) {
	if pages == nil {
		return nil, ErrCorruptedCatalog
	}

	var chains [SysEnumsPageID + 1][]*page.SlottedPage
	var overflow [SysEnumsPageID + 1][]uint32
	for pageID := SysTablesPageID; pageID <= SysEnumsPageID; pageID++ {
		ch, ov, err := catalogChain(pages, pageID)
		if err != nil {
			return nil, err
		}
		chains[pageID] = ch
		overflow[pageID] = ov
	}

	countSlots := func(ch []*page.SlottedPage) int {
		total := 0
		for _, sp := range ch {
			total += int(sp.SlotCount())
		}
		return total
	}

	cat := &Catalog{
		arena:         make([]byte, 0, 4096),
		tables:        make([]TableSchema, 0, countSlots(chains[SysTablesPageID])),
		columns:       make([]ColumnSchema, 0, countSlots(chains[SysColumnsPageID])),
		indexes:       make([]IndexSchema, 0, countSlots(chains[SysIndexesPageID])),
		typesByID:     make(map[encoding.TypeID]*typeEntry, 16),
		typesByName:   make(map[string]encoding.TypeID, 16),
		nextTypeID:    int(encoding.FirstUserTypeID),
		nextIndexID:   1,
		pageLSNs:      make(map[uint32]uint64, len(pages)),
		overflowPages: overflow,
	}
	for pageID, sp := range pages {
		if sp != nil {
			cat.pageLSNs[pageID] = sp.PageLSN()
		}
	}
	cat.registerBaseTypes()

	var maxTableID uint32
	var firstCreated encoding.TimestampTZ
	firstRow := true

	for _, sp := range chains[SysTablesPageID] {
		for i := range sp.SlotCount() {
			row, err := sp.Get(i)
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
			if firstRow {
				firstCreated = createdTZ
				firstRow = false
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
	}

	// Load sys_columns (SysColumnsPageID): kind-discriminated rows route logical
	// columns and physical leaves into their respective stores.
	for _, sp := range chains[SysColumnsPageID] {
		for i := range sp.SlotCount() {
			row, err := sp.Get(i)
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
	for _, sp := range chains[SysIndexesPageID] {
		for i := range sp.SlotCount() {
			row, err := sp.Get(i)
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
	}

	// Load sys_types (SysTypesPageID): kind-discriminated rows are composites or tombstones; both
	// advance the watermark monotonically (type IDs are never reused).
	for _, sp := range chains[SysTypesPageID] {
		for i := range sp.SlotCount() {
			row, err := sp.Get(i)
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
	}
	if err := cat.computeCompositeDepthsLocked(); err != nil {
		return nil, ErrCorruptedCatalog
	}

	// Load sys_enums (SysEnumsPageID): one row per enum value, grouped by (typeID, name)
	enumSlots := countSlots(chains[SysEnumsPageID])
	var enumOrder []encoding.TypeID
	var enumByID map[uint16]*EnumTypeSchema
	if enumSlots > 0 {
		enumByID = make(map[uint16]*EnumTypeSchema, enumSlots)
	}
	for _, sp := range chains[SysEnumsPageID] {
		for i := range sp.SlotCount() {
			row, err := sp.Get(i)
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

			et.Members = append(et.Members, EnumMember{Name: valueString, Value: int16(memberValue)})
		}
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

// LoadCatalog reads the system catalog pages (including any chained continuation
// pages) from storage.IO and reconstructs the in-memory catalog.
func LoadCatalog(io storage.IO) (*Catalog, error) {
	pages := make(map[uint32]*page.SlottedPage, 5)
	for rootID := SysTablesPageID; rootID <= SysEnumsPageID; rootID++ {
		curID := rootID
		for curID != 0 {
			if _, exists := pages[curID]; exists {
				return nil, ErrCorruptedCatalog
			}
			buf := make([]byte, page.PageSize)
			if err := io.ReadPage(page.ID(curID), buf); err != nil {
				return nil, err
			}
			sp, err := page.WrapSlottedPage(buf)
			if err != nil {
				return nil, err
			}
			if err := sp.VerifyChecksum(); err != nil {
				return nil, err
			}
			pages[curID] = sp
			curID = uint32(sp.NextPageID())
		}
	}

	return DeserializeCatalog(pages)
}
