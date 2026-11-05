package catalog

import (
	"fmt"
	"strings"
)

// AddColumn appends a column to an existing table. The new column's ColumnID is
// one past the table's highest ID (logical or leaf), so existing leaf IDs stay
// stable. Composite columns are not supported yet.
func (c *Catalog) AddColumn(tableID uint32, col ColumnDef) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.IsSystemTable(tableID) {
		return ErrSystemTableLocked
	}
	tblIdx := -1
	for i := range c.tables {
		if c.tables[i].TableID == tableID {
			tblIdx = i
			break
		}
	}
	if tblIdx == -1 {
		return ErrTableNotFound
	}

	entry, ok := c.typesByID[col.TypeID]
	if !ok || entry.kind == TypeKindReserved {
		return fmt.Errorf("%w: column %q references type %d", ErrUnknownType, col.Name, col.TypeID)
	}
	if _, isComposite := c.getCompositeTypeLocked(col.TypeID); isComposite {
		return fmt.Errorf("%w: cannot add composite column %q", ErrUnsupportedColumnType, col.Name)
	}

	tbl := &c.tables[tblIdx]
	for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
		if strings.EqualFold(c.columnNameLocked(&c.columns[i]), col.Name) {
			return fmt.Errorf("%w: %q", ErrDuplicateColumnName, col.Name)
		}
	}

	// The new ColumnID continues past every ID in the table's shared logical +
	// leaf space, so no existing leaf is renumbered.
	var maxID uint16
	for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
		if c.columns[i].ColumnID > maxID {
			maxID = c.columns[i].ColumnID
		}
	}
	for i := range c.leaves {
		if c.leaves[i].TableID == tableID && c.leaves[i].ColumnID > maxID {
			maxID = c.leaves[i].ColumnID
		}
	}
	newID, err := safeUint16(int(maxID) + 1)
	if err != nil {
		return err
	}

	// FieldOffset continues past the table's existing columns.
	var fieldOffset uint16
	for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
		fieldOffset += typeSize(c.columns[i].TypeID)
	}

	nameOffset, err := safeUint32(len(c.arena))
	if err != nil {
		return err
	}
	nameLen, err := safeUint16(len(col.Name))
	if err != nil {
		return err
	}
	c.arena = append(c.arena, col.Name...)

	newCol := ColumnSchema{
		TableID:         tableID,
		ColumnID:        newID,
		NameOffset:      nameOffset,
		NameLen:         nameLen,
		TypeID:          col.TypeID,
		IsNullable:      col.IsNullable,
		IsPrimary:       col.IsPrimary,
		IsUnique:        col.IsUnique,
		IsAutoIncrement: col.AutoIncrement,
		FieldOffset:     fieldOffset,
		Default:         col.Default,
		ForeignKey:      col.ForeignKey,
	}

	// Insert at the end of the table's column range, keeping the flat array
	// grouped by table.
	insertAt := int(tbl.ColumnStart) + int(tbl.ColumnCount)
	c.columns = append(c.columns, ColumnSchema{})
	copy(c.columns[insertAt+1:], c.columns[insertAt:])
	c.columns[insertAt] = newCol

	c.recomputeColumnBoundsLocked()
	c.BumpEpochLocked()
	return nil
}

// recomputeColumnBoundsLocked rebuilds every table's ColumnStart/ColumnCount and
// LeafStart/LeafCount from the flat arrays. The flat arrays are grouped by
// table, so a single pass suffices. Callers hold c.mu.
func (c *Catalog) recomputeColumnBoundsLocked() {
	for i := range c.tables {
		c.tables[i].ColumnStart = 0
		c.tables[i].ColumnCount = 0
		c.tables[i].LeafStart = 0
		c.tables[i].LeafCount = 0
	}
	for j := range c.columns {
		tbl := c.tableByIDLocked(c.columns[j].TableID)
		if tbl == nil {
			continue
		}
		if tbl.ColumnCount == 0 {
			tbl.ColumnStart = uint16(j)
		}
		tbl.ColumnCount++
	}
	for j := range c.leaves {
		tbl := c.tableByIDLocked(c.leaves[j].TableID)
		if tbl == nil {
			continue
		}
		if tbl.LeafCount == 0 {
			tbl.LeafStart = uint16(j)
		}
		tbl.LeafCount++
	}
}

// tableByIDLocked returns the table with the given ID, or nil. Callers hold c.mu.
func (c *Catalog) tableByIDLocked(tableID uint32) *TableSchema {
	for i := range c.tables {
		if c.tables[i].TableID == tableID {
			return &c.tables[i]
		}
	}
	return nil
}
