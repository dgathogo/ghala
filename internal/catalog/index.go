package catalog

import (
	"fmt"
	"strings"
)

// indexColumnSep separates the column paths of a multi-column index in the
// arena. NUL cannot appear in an identifier, so the joined form is
// unambiguous; a single-column index stores its one path with no separator.
const indexColumnSep = "\x00"

// AddIndex registers a secondary index on a table and returns its schema.
// columns lists the indexed column or dotted leaf paths in key order; a
// single-column index has one entry. Index IDs are allocated from a monotonic
// watermark and are never reused.
func (c *Catalog) AddIndex(
	name string,
	tableID, rootPageID uint32,
	isUnique, isText bool,
	columns []string,
) (*IndexSchema, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(columns) == 0 {
		return nil, fmt.Errorf("%w: index %q", ErrEmptyIndexColumns, name)
	}
	folded := strings.ToLower(name)
	for i := range c.indexes {
		idx := &c.indexes[i]
		existing := string(c.arena[idx.NameOffset : idx.NameOffset+uint32(idx.NameLen)])
		if strings.EqualFold(existing, folded) {
			return nil, fmt.Errorf("%w: index %q already exists", ErrDuplicateIndexName, folded)
		}
	}

	foldedCols := make([]string, len(columns))
	for i, col := range columns {
		if strings.ContainsRune(col, 0x00) {
			return nil, fmt.Errorf("%w: index column %q", ErrInvalidIndexColumn, col)
		}
		foldedCols[i] = strings.ToLower(col)
	}
	colList := strings.Join(foldedCols, indexColumnSep)

	nameOffset := int64(len(c.arena))
	c.arena = append(c.arena, folded...)
	colOffset := int64(len(c.arena))
	c.arena = append(c.arena, colList...)
	idx := IndexSchema{
		IndexID:      c.nextIndexID,
		TableID:      tableID,
		NameOffset:   uint32(nameOffset),
		NameLen:      uint16(len(folded)),
		ColumnOffset: uint32(colOffset),
		ColumnLen:    uint16(len(colList)),
		RootPageID:   rootPageID,
		IsUnique:     isUnique,
		IsText:       isText,
	}
	c.nextIndexID++
	c.indexes = append(c.indexes, idx)
	c.BumpEpochLocked()
	return &c.indexes[len(c.indexes)-1], nil
}

// DropIndexByName removes an index from the catalog and returns the root page
// it owned, so the caller can defer its reclamation.
func (c *Catalog) DropIndexByName(name string) (uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	folded := strings.ToLower(name)
	for i := range c.indexes {
		idx := &c.indexes[i]
		existing := string(c.arena[idx.NameOffset : idx.NameOffset+uint32(idx.NameLen)])
		if existing == folded {
			root := idx.RootPageID
			c.indexes = append(c.indexes[:i], c.indexes[i+1:]...)
			c.BumpEpochLocked()
			return root, nil
		}
	}
	return 0, fmt.Errorf("%w: index %q", ErrIndexNotFound, folded)
}

// GetIndexByName returns the index schema for a case-folded name.
func (c *Catalog) GetIndexByName(name string) (*IndexSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	folded := strings.ToLower(name)
	for i := range c.indexes {
		idx := &c.indexes[i]
		existing := string(c.arena[idx.NameOffset : idx.NameOffset+uint32(idx.NameLen)])
		if existing == folded {
			return &c.indexes[i], true
		}
	}
	return nil, false
}

// GetIndexesByTableID returns copies of the index schemas registered for a table.
func (c *Catalog) GetIndexesByTableID(tableID uint32) []IndexSchema {
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make([]IndexSchema, 0, 4)
	for i := range c.indexes {
		if c.indexes[i].TableID == tableID {
			out = append(out, c.indexes[i])
		}
	}
	return out
}

// IndexColumns returns the indexed column or dotted leaf paths for a schema
// entry, in key order. A single-column index yields a one-element slice.
func (c *Catalog) IndexColumns(idx *IndexSchema) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	end := int64(idx.ColumnOffset) + int64(idx.ColumnLen)
	if end > int64(len(c.arena)) || idx.ColumnLen == 0 {
		return nil
	}
	return strings.Split(string(c.arena[idx.ColumnOffset:end]), indexColumnSep)
}
