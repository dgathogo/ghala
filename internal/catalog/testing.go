package catalog

import "github.com/dgathogo/zenithdb/internal/encoding"

// ResetUserEntitiesForTest resets the in-memory catalog state back to the initial
// 5 bootstrap system tables plus reserved base types, clearing any user tables,
// columns, indexes, and registry entries created during tests and benchmarks.
func (c *Catalog) ResetUserEntitiesForTest() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.tables) > 5 {
		c.tables = c.tables[:5]
	}
	if len(c.columns) > 22 {
		c.columns = c.columns[:22]
	}
	c.indexes = c.indexes[:0]
	c.leaves = c.leaves[:0]
	c.typesByID = make(map[encoding.TypeID]*typeEntry, 16)
	c.typesByName = make(map[string]encoding.TypeID, 16)
	c.typeOrder = c.typeOrder[:0]
	c.tombstonedTypeIDs = nil
	c.nextTableID = SysEnumsTableID + 1
	c.nextTypeID = int(encoding.FirstUserTypeID)
	c.registerBaseTypes()
}
