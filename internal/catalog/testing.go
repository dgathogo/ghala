package catalog

// ResetUserEntitiesForTest resets the in-memory catalog state back to the initial
// 5 bootstrap system tables, clearing any user tables, columns, indexes, composites,
// and enums registered during tests and benchmarks.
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
	c.compositeTypes = c.compositeTypes[:0]
	c.enumTypes = c.enumTypes[:0]
	c.nextTableID = SysEnumsTableID + 1
	c.nextTypeID = FirstUserTypeID
	c.nextEnumID = 1
}
