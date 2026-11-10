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
		Check:           col.Check,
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

// RenameTable renames a table and updates every catalog reference to it: the
// RefTable of any column whose foreign key references it. It rejects system
// tables, an unknown table, and a name already in use. A rename to the same
// (case-folded) name is a no-op.
func (c *Catalog) RenameTable(tableID uint32, newName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.IsSystemTable(tableID) {
		return ErrSystemTableLocked
	}
	tbl := c.tableByIDLocked(tableID)
	if tbl == nil {
		return ErrTableNotFound
	}
	oldName := c.arenaName(tbl.NameOffset, tbl.NameLen)
	if strings.EqualFold(oldName, newName) {
		return nil
	}
	for i := range c.tables {
		if c.tables[i].TableID == tableID {
			continue
		}
		if strings.EqualFold(c.arenaName(c.tables[i].NameOffset, c.tables[i].NameLen), newName) {
			return ErrTableAlreadyExists
		}
	}

	nameOffset, err := safeUint32(len(c.arena))
	if err != nil {
		return err
	}
	nameLen, err := safeUint16(len(newName))
	if err != nil {
		return err
	}
	c.arena = append(c.arena, newName...)
	tbl.NameOffset = nameOffset
	tbl.NameLen = nameLen

	// Foreign keys that referenced the old name follow the rename. The FK is
	// cloned so a caller holding the original pointer is not mutated.
	for i := range c.columns {
		fk := c.columns[i].ForeignKey
		if fk == nil || !strings.EqualFold(fk.RefTable, oldName) {
			continue
		}
		clone := *fk
		clone.RefTable = newName
		c.columns[i].ForeignKey = &clone
	}
	c.BumpEpochLocked()
	return nil
}

// RenameColumn renames a column and updates every catalog reference to it: the
// index column lists that name it, the RefColumn of any foreign key that
// references it, and — via rewriteCheck — the stored CHECK predicate text of
// every column in the table. rewriteCheck may be nil, in which case CHECK text
// is left unchanged. It rejects system tables, an unknown column, and a name
// already in use. A rename to the same (case-folded) name is a no-op.
func (c *Catalog) RenameColumn(
	tableID uint32,
	name, newName string,
	rewriteCheck func(text string) (string, error),
) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.IsSystemTable(tableID) {
		return ErrSystemTableLocked
	}
	tbl := c.tableByIDLocked(tableID)
	if tbl == nil {
		return ErrTableNotFound
	}
	colIdx := -1
	for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
		if strings.EqualFold(c.columnNameLocked(&c.columns[i]), name) {
			colIdx = int(i)
			break
		}
	}
	if colIdx < 0 {
		return fmt.Errorf("%w: %q", ErrColumnNotFound, name)
	}
	oldName := c.columnNameLocked(&c.columns[colIdx])
	if strings.EqualFold(oldName, newName) {
		return nil
	}
	for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
		if int(i) == colIdx {
			continue
		}
		if strings.EqualFold(c.columnNameLocked(&c.columns[i]), newName) {
			return fmt.Errorf("%w: %q", ErrDuplicateColumnName, newName)
		}
	}

	// Rewrite CHECK predicates that reference the old name first, so a rewrite
	// failure leaves the catalog untouched.
	checks := make([]string, tbl.ColumnCount)
	if rewriteCheck != nil {
		for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
			if c.columns[i].Check == "" {
				continue
			}
			r, err := rewriteCheck(c.columns[i].Check)
			if err != nil {
				return err
			}
			checks[i-tbl.ColumnStart] = r
		}
	}

	// Stage the new index column lists. Appending to the arena is harmless even
	// if a later step fails: the unreferenced bytes are dropped on reload.
	type idxRewrite struct {
		idx    int
		offset uint32
		length uint16
	}
	var idxRewrites []idxRewrite
	for i := range c.indexes {
		ix := &c.indexes[i]
		if ix.TableID != tableID || ix.ColumnLen == 0 {
			continue
		}
		end := int64(ix.ColumnOffset) + int64(ix.ColumnLen)
		if end > int64(len(c.arena)) {
			continue
		}
		parts := strings.Split(string(c.arena[ix.ColumnOffset:end]), indexColumnSep)
		changed := false
		for j, p := range parts {
			if strings.EqualFold(p, oldName) {
				parts[j] = strings.ToLower(newName)
				changed = true
			}
		}
		if !changed {
			continue
		}
		newCols := strings.Join(parts, indexColumnSep)
		colOffset, err := safeUint32(len(c.arena))
		if err != nil {
			return err
		}
		colLen, err := safeUint16(len(newCols))
		if err != nil {
			return err
		}
		c.arena = append(c.arena, newCols...)
		idxRewrites = append(idxRewrites, idxRewrite{idx: i, offset: colOffset, length: colLen})
	}

	nameOffset, err := safeUint32(len(c.arena))
	if err != nil {
		return err
	}
	nameLen, err := safeUint16(len(newName))
	if err != nil {
		return err
	}
	c.arena = append(c.arena, newName...)

	// Apply the staged changes.
	for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
		if checks[i-tbl.ColumnStart] != "" {
			c.columns[i].Check = checks[i-tbl.ColumnStart]
		}
	}
	for _, r := range idxRewrites {
		c.indexes[r.idx].ColumnOffset = r.offset
		c.indexes[r.idx].ColumnLen = r.length
	}
	c.columns[colIdx].NameOffset = nameOffset
	c.columns[colIdx].NameLen = nameLen

	// Foreign keys that referenced the old column name follow the rename.
	tableName := c.arenaName(tbl.NameOffset, tbl.NameLen)
	for i := range c.columns {
		fk := c.columns[i].ForeignKey
		if fk == nil || !strings.EqualFold(fk.RefTable, tableName) ||
			!strings.EqualFold(fk.RefColumn, oldName) {
			continue
		}
		clone := *fk
		clone.RefColumn = newName
		c.columns[i].ForeignKey = &clone
	}
	c.BumpEpochLocked()
	return nil
}

// DropColumn removes a column from an existing table. It rejects system tables,
// unknown columns, and columns that participate in a key, unique constraint,
// identity, index, or foreign key. The column's physical leaves are removed too.
// The caller must ensure no persisted row still carries the column's bytes; the
// engine restricts this to empty tables until a row rewrite lands.
func (c *Catalog) DropColumn(tableID uint32, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	idx, err := c.validateDropColumnLocked(tableID, name)
	if err != nil {
		return err
	}
	col := c.columns[idx]

	// Remove the logical column from the flat array and its physical leaves.
	c.columns = append(c.columns[:idx], c.columns[idx+1:]...)
	kept := c.leaves[:0]
	for _, l := range c.leaves {
		if l.TableID == tableID && l.ParentColumnID == col.ColumnID {
			continue
		}
		kept = append(kept, l)
	}
	c.leaves = kept
	c.recomputeColumnBoundsLocked()
	c.BumpEpochLocked()
	return nil
}

// ValidateDropColumn reports whether the named column can be dropped and
// returns its absolute index in the catalog's flat column array, without
// mutating anything. The engine uses it to locate the column in the live
// table's schema before rewriting rows.
func (c *Catalog) ValidateDropColumn(tableID uint32, name string) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.validateDropColumnLocked(tableID, name)
}

// validateDropColumnLocked performs DropColumn's checks and returns the column's
// absolute index. Callers hold c.mu (read or write).
func (c *Catalog) validateDropColumnLocked(tableID uint32, name string) (int, error) {
	if c.IsSystemTable(tableID) {
		return -1, ErrSystemTableLocked
	}
	tbl := c.tableByIDLocked(tableID)
	if tbl == nil {
		return -1, ErrTableNotFound
	}

	idx := -1
	for i := tbl.ColumnStart; i < tbl.ColumnStart+tbl.ColumnCount; i++ {
		if strings.EqualFold(c.columnNameLocked(&c.columns[i]), name) {
			idx = int(i)
			break
		}
	}
	if idx < 0 {
		return -1, fmt.Errorf("%w: %q", ErrColumnNotFound, name)
	}
	col := c.columns[idx]
	if col.IsPrimary || col.IsUnique || col.IsAutoIncrement {
		return -1, fmt.Errorf("%w: %q is a key, unique, or identity column", ErrInvalidColumnDrop, name)
	}
	if _, isComposite := c.getCompositeTypeLocked(col.TypeID); isComposite {
		return -1, fmt.Errorf("%w: %q is a composite column", ErrInvalidColumnDrop, name)
	}
	if col.ForeignKey != nil {
		return -1, fmt.Errorf("%w: %q has a foreign key", ErrInvalidColumnDrop, name)
	}
	tableName := c.tableNameLocked(tableID)
	for i := range c.columns {
		fk := c.columns[i].ForeignKey
		if fk == nil || !strings.EqualFold(fk.RefTable, tableName) {
			continue
		}
		if strings.EqualFold(fk.RefColumn, name) {
			return -1, fmt.Errorf("%w: %q is referenced by a foreign key", ErrInvalidColumnDrop, name)
		}
	}
	for i := range c.indexes {
		ix := &c.indexes[i]
		if ix.TableID != tableID {
			continue
		}
		end := int64(ix.ColumnOffset) + int64(ix.ColumnLen)
		if ix.ColumnLen == 0 || end > int64(len(c.arena)) {
			continue
		}
		for ic := range strings.SplitSeq(string(c.arena[ix.ColumnOffset:end]), indexColumnSep) {
			if strings.EqualFold(ic, name) {
				return -1, fmt.Errorf(
					"%w: %q is part of index %q",
					ErrInvalidColumnDrop, name, c.arenaName(ix.NameOffset, ix.NameLen),
				)
			}
		}
	}
	return idx, nil
}

// RestoreColumn re-inserts a previously dropped column at its original index in
// the catalog's flat column array. It is the undo half of a failed DROP COLUMN:
// AddColumn appends and renumbers, which would change the surviving columns'
// order. Only scalar columns can be restored, matching DropColumn's rejection of
// composite columns.
func (c *Catalog) RestoreColumn(tableID uint32, idx int, col ColumnSchema) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.IsSystemTable(tableID) {
		return ErrSystemTableLocked
	}
	if c.tableByIDLocked(tableID) == nil {
		return ErrTableNotFound
	}
	if idx < 0 || idx > len(c.columns) {
		return fmt.Errorf("%w: column index %d out of range", ErrInvalidColumnDrop, idx)
	}
	c.columns = append(c.columns, ColumnSchema{})
	copy(c.columns[idx+1:], c.columns[idx:])
	c.columns[idx] = col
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
