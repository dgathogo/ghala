package catalog

import "github.com/dgathogo/zenithdb/internal/encoding"

// Snapshot captures a full deep copy of the Catalog's in-memory state for transactional rollback.
func (c *Catalog) Snapshot() *Catalog {
	c.mu.RLock()
	defer c.mu.RUnlock()

	snap := &Catalog{
		arena:             append([]byte(nil), c.arena...),
		tables:            append([]TableSchema(nil), c.tables...),
		columns:           append([]ColumnSchema(nil), c.columns...),
		indexes:           append([]IndexSchema(nil), c.indexes...),
		leaves:            append([]LeafColumnSchema(nil), c.leaves...),
		typesByID:         make(map[encoding.TypeID]*typeEntry, len(c.typesByID)),
		typesByName:       make(map[string]encoding.TypeID, len(c.typesByName)),
		typeOrder:         append([]encoding.TypeID(nil), c.typeOrder...),
		tombstonedTypeIDs: make(map[encoding.TypeID]struct{}, len(c.tombstonedTypeIDs)),
		nextTableID:       c.nextTableID,
		nextIndexID:       c.nextIndexID,
		nextTypeID:        c.nextTypeID,
		epoch:             c.epoch,
		createdAt:         c.createdAt,
	}

	for k, v := range c.tombstonedTypeIDs {
		snap.tombstonedTypeIDs[k] = v
	}
	for k, v := range c.typesByName {
		snap.typesByName[k] = v
	}
	for id, entry := range c.typesByID {
		if entry == nil {
			continue
		}
		newEntry := &typeEntry{kind: entry.kind}
		if entry.enum != nil {
			newEntry.enum = &EnumTypeSchema{
				TypeID:  entry.enum.TypeID,
				Name:    entry.enum.Name,
				Members: append([]EnumMember(nil), entry.enum.Members...),
			}
		}
		if entry.composite != nil {
			newEntry.composite = &CompositeTypeSchema{
				TypeID: entry.composite.TypeID,
				Name:   entry.composite.Name,
				Fields: append([]CompositeField(nil), entry.composite.Fields...),
				Depth:  entry.composite.Depth,
			}
		}
		snap.typesByID[id] = newEntry
	}

	return snap
}

// Restore restores the Catalog's in-memory state from a snapshot.
func (c *Catalog) Restore(snap *Catalog) {
	if snap == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	c.arena = append([]byte(nil), snap.arena...)
	c.tables = append([]TableSchema(nil), snap.tables...)
	c.columns = append([]ColumnSchema(nil), snap.columns...)
	c.indexes = append([]IndexSchema(nil), snap.indexes...)
	c.leaves = append([]LeafColumnSchema(nil), snap.leaves...)
	c.typeOrder = append([]encoding.TypeID(nil), snap.typeOrder...)
	c.nextTableID = snap.nextTableID
	c.nextIndexID = snap.nextIndexID
	c.nextTypeID = snap.nextTypeID
	c.epoch = snap.epoch
	c.createdAt = snap.createdAt

	c.tombstonedTypeIDs = make(map[encoding.TypeID]struct{}, len(snap.tombstonedTypeIDs))
	for k, v := range snap.tombstonedTypeIDs {
		c.tombstonedTypeIDs[k] = v
	}
	c.typesByName = make(map[string]encoding.TypeID, len(snap.typesByName))
	for k, v := range snap.typesByName {
		c.typesByName[k] = v
	}
	c.typesByID = make(map[encoding.TypeID]*typeEntry, len(snap.typesByID))
	for id, entry := range snap.typesByID {
		if entry == nil {
			continue
		}
		newEntry := &typeEntry{kind: entry.kind}
		if entry.enum != nil {
			newEntry.enum = &EnumTypeSchema{
				TypeID:  entry.enum.TypeID,
				Name:    entry.enum.Name,
				Members: append([]EnumMember(nil), entry.enum.Members...),
			}
		}
		if entry.composite != nil {
			newEntry.composite = &CompositeTypeSchema{
				TypeID: entry.composite.TypeID,
				Name:   entry.composite.Name,
				Fields: append([]CompositeField(nil), entry.composite.Fields...),
				Depth:  entry.composite.Depth,
			}
		}
		c.typesByID[id] = newEntry
	}
	c.BumpEpochLocked()
}
