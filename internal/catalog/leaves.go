package catalog

import (
	"fmt"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Physical leaf columns (stable ColumnID model):
//
// A composite table column is stored as its scalar leaves. Leaf identities are
// durable IDs — never derived from the dotted display name. Within one table,
// logical columns and physical leaves share a single ColumnID space (logical
// columns are 1..N in declaration order; leaves continue from N+1), so
// ParentColumnID references are unambiguous.

// LeafColumnSchema describes one physical leaf column of a table.
type LeafColumnSchema struct {
	TableID         uint32
	ColumnID        uint16    // stable; unique within the table across logical + leaf
	ParentColumnID  uint16    // logical column this leaf belongs to
	FieldPath       []FieldID // composite field IDs from root type to this leaf
	LogicalName     string    // dotted display path, e.g. "location.zip"
	TypeID          encoding.TypeID
	Nullable        bool
	PhysicalOrdinal uint16 // 0-based position within the table's flattened layout
}

// GetLeavesByTableID returns the physical leaf columns of a table in
// materialization order (column declaration order, then field order).
func (c *Catalog) GetLeavesByTableID(tableID uint32) ([]LeafColumnSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	found := false
	for i := range c.tables {
		if c.tables[i].TableID == tableID {
			found = true
			break
		}
	}
	if !found {
		return nil, false
	}

	out := make([]LeafColumnSchema, 0, 8)
	for i := range c.leaves {
		if c.leaves[i].TableID == tableID {
			leaf := c.leaves[i]
			// Copy the field path: returned leaves must not alias catalog state.
			leaf.FieldPath = make([]FieldID, len(c.leaves[i].FieldPath))
			copy(leaf.FieldPath, c.leaves[i].FieldPath)
			out = append(out, leaf)
		}
	}
	return out, true
}

// materializeLeavesLocked expands composite columns into physical leaf
// records. firstColumnID is the next free ColumnID after the logical columns;
// the returned leaves consume consecutive IDs. Callers must hold c.mu (or be
// pre-publication).
func (c *Catalog) materializeLeavesLocked(
	tableID uint32,
	logicalCount uint16,
	cols []ColumnDef,
) ([]LeafColumnSchema, error) {
	var leaves []LeafColumnSchema
	nextID := logicalCount
	visiting := make(map[encoding.TypeID]bool, 8)

	for i, col := range cols {
		ct, ok := c.getCompositeTypeLocked(col.TypeID)
		if !ok {
			continue
		}
		parentID := uint16(i + 1)
		prefix := foldTypeName(col.Name)
		err := c.appendLeafFieldsLocked(
			&leaves,
			tableID,
			&nextID,
			parentID,
			prefix,
			ct,
			nil,
			visiting,
			1,
		)
		if err != nil {
			return nil, err
		}
	}
	return leaves, nil
}

// appendLeafFieldsLocked recursively appends leaf records for one composite
// column, depth-first in field declaration order. Creation-time validation
// makes cycles and over-deep chains impossible for validated types, but a
// corrupt or hostile catalog restore can register both — the walk therefore
// tracks the active path and enforces the depth limit.
func (c *Catalog) appendLeafFieldsLocked(
	dst *[]LeafColumnSchema,
	tableID uint32,
	nextID *uint16,
	parentColumnID uint16,
	prefix string,
	ct *CompositeTypeSchema,
	path []FieldID,
	visiting map[encoding.TypeID]bool,
	depth int,
) error {
	if visiting[ct.TypeID] {
		return fmt.Errorf("%w: type %d", ErrRecursiveCompositeType, ct.TypeID)
	}
	if depth > MaxCompositeDepth {
		return fmt.Errorf("%w: type %d", ErrCompositeDepthExceeded, ct.TypeID)
	}
	visiting[ct.TypeID] = true
	defer delete(visiting, ct.TypeID)

	for _, f := range ct.Fields {
		subPath := make([]FieldID, len(path)+1)
		copy(subPath, path)
		subPath[len(path)] = f.ID

		fieldName := prefix + "." + f.Name
		if nested, ok := c.getCompositeTypeLocked(f.TypeID); ok {
			err := c.appendLeafFieldsLocked(
				dst, tableID, nextID, parentColumnID, fieldName, nested, subPath, visiting, depth+1,
			)
			if err != nil {
				return err
			}
			continue
		}

		ordinal := uint16(len(*dst))
		*nextID++
		*dst = append(*dst, LeafColumnSchema{
			TableID:         tableID,
			ColumnID:        *nextID,
			ParentColumnID:  parentColumnID,
			FieldPath:       subPath,
			LogicalName:     fieldName,
			TypeID:          f.TypeID,
			Nullable:        !f.NotNull,
			PhysicalOrdinal: ordinal,
		})
	}
	return nil
}
