package catalog

import "strings"

// ForeignKeyRef describes a foreign key that references a table: the child
// table and column, the referenced column, and the delete action.
type ForeignKeyRef struct {
	ChildTable  string
	ChildColumn string
	RefColumn   string
	OnDelete    DeleteAction
}

// TableHasForeignKeys reports whether tableName declares any foreign-key
// column without allocating.
func (c *Catalog) TableHasForeignKeys(tableName string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	arenaLen := int64(len(c.arena))
	for i := range c.tables {
		tbl := &c.tables[i]
		end := int64(tbl.NameOffset) + int64(tbl.NameLen)
		if end > arenaLen {
			continue
		}
		if !stringMatches(c.arena[tbl.NameOffset:end], tableName) {
			continue
		}
		colEnd := int(tbl.ColumnStart) + int(tbl.ColumnCount)
		if colEnd > len(c.columns) {
			return false
		}
		for j := int(tbl.ColumnStart); j < colEnd; j++ {
			if c.columns[j].ForeignKey != nil {
				return true
			}
		}
		return false
	}
	return false
}

// HasIncomingForeignKeys reports whether any table declares a foreign key
// referencing tableName, without allocating.
func (c *Catalog) HasIncomingForeignKeys(tableName string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for i := range c.columns {
		fk := c.columns[i].ForeignKey
		if fk != nil && strings.EqualFold(fk.RefTable, tableName) {
			return true
		}
	}
	return false
}

// ForeignKeysReferencing returns every foreign key whose referenced table is
// tableName (case-insensitively).
func (c *Catalog) ForeignKeysReferencing(tableName string) []ForeignKeyRef {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var out []ForeignKeyRef
	for i := range c.columns {
		col := &c.columns[i]
		if col.ForeignKey == nil || !strings.EqualFold(col.ForeignKey.RefTable, tableName) {
			continue
		}
		childTable := c.tableNameLocked(col.TableID)
		if childTable == "" {
			continue
		}
		out = append(out, ForeignKeyRef{
			ChildTable:  childTable,
			ChildColumn: c.columnNameLocked(col),
			RefColumn:   col.ForeignKey.RefColumn,
			OnDelete:    col.ForeignKey.OnDelete,
		})
	}
	return out
}

// tableNameLocked returns a table's name; the caller holds c.mu.
func (c *Catalog) tableNameLocked(tableID uint32) string {
	for i := range c.tables {
		if c.tables[i].TableID == tableID {
			return c.arenaName(c.tables[i].NameOffset, c.tables[i].NameLen)
		}
	}
	return ""
}

// columnNameLocked returns a column's name; the caller holds c.mu.
func (c *Catalog) columnNameLocked(col *ColumnSchema) string {
	return c.arenaName(col.NameOffset, col.NameLen)
}

// arenaName copies a name out of the arena, or returns "" when the bounds are
// invalid.
func (c *Catalog) arenaName(offset uint32, length uint16) string {
	start := int64(offset)
	end := start + int64(length)
	if length == 0 || start >= int64(len(c.arena)) || end > int64(len(c.arena)) {
		return ""
	}
	return string(c.arena[start:end])
}
