package catalog

import (
	"fmt"
)

// DropTable removes a user table from the catalog along with its columns, leaves, and indexes.
// System tables cannot be dropped.
func (c *Catalog) DropTable(tableID uint32) error {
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

	// Remove table entry
	c.tables = append(c.tables[:tblIdx], c.tables[tblIdx+1:]...)

	// Filter out columns for this table
	newCols := make([]ColumnSchema, 0, len(c.columns))
	for _, col := range c.columns {
		if col.TableID != tableID {
			newCols = append(newCols, col)
		}
	}
	c.columns = newCols

	// Filter out leaves for this table
	newLeaves := make([]LeafColumnSchema, 0, len(c.leaves))
	for _, leaf := range c.leaves {
		if leaf.TableID != tableID {
			newLeaves = append(newLeaves, leaf)
		}
	}
	c.leaves = newLeaves

	// Filter out indexes for this table
	newIdx := make([]IndexSchema, 0, len(c.indexes))
	for _, idx := range c.indexes {
		if idx.TableID != tableID {
			newIdx = append(newIdx, idx)
		}
	}
	c.indexes = newIdx
	c.BumpEpochLocked()
	return nil
}

// DropType drops a composite type or enum from the catalog by name.
// Restricted: fails with ErrTypeInUse if referenced by any table column or nested composite field.
// Dropped types are permanently tombstoned so their TypeIDs are never reused.
func (c *Catalog) DropType(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	folded := foldTypeName(name)
	typeID, ok := c.typesByName[folded]
	if !ok {
		return ErrTypeNotFound
	}

	// 1. Check table columns for references
	for _, col := range c.columns {
		if col.TypeID == typeID {
			return fmt.Errorf("%w: type %q referenced by column in table %d", ErrTypeInUse, name, col.TableID)
		}
	}

	// 2. Check composite fields for nested references
	for _, id := range c.typeOrder {
		entry, ok := c.typesByID[id]
		if !ok || entry.kind != TypeKindComposite || id == typeID {
			continue
		}
		for _, f := range entry.composite.Fields {
			if f.TypeID == typeID {
				return fmt.Errorf(
					"%w: type %q referenced by field %q of composite %q",
					ErrTypeInUse,
					name,
					f.Name,
					entry.composite.Name,
				)
			}
		}
	}

	// 3. Perform drop: tombstone under lock
	if err := c.tombstoneTypeLocked(typeID); err != nil {
		return err
	}
	c.BumpEpochLocked()
	return nil
}
