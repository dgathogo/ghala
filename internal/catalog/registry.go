package catalog

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// The unified type registry:
// one TypeID space shared by base, enum, and composite types; one case-folded
// type namespace; monotonic watermark allocation with tombstones so TypeIDs
// are never reused.
//
// Concurrency: all methods on *Catalog take c.mu; registry helpers suffixed
// `Locked` MUST be called with c.mu already held.

// baseTypeNames maps reserved base TypeIDs to their canonical (folded) names.
// Parser-level aliases (int, bigint, text, ...) resolve to these IDs and are
// not part of the type namespace itself.
var baseTypeNames = map[encoding.TypeID]string{
	encoding.TypeInt:         "int64",
	encoding.TypeBoolean:     "bool",
	encoding.TypeDouble:      "float64",
	encoding.TypeUUID:        "uuid",
	encoding.TypeTimestampTZ: "timestamptz",
	encoding.TypeDate:        "date",
	encoding.TypeTime:        "time",
	encoding.TypeDecimal:     "decimal",
	encoding.TypeVarchar:     "varchar",
	encoding.TypeBlob:        "blob",
	encoding.TypeJSONB:       "jsonb",
}

// TypeDescriptor is a read-only view of one registry entry.
type TypeDescriptor struct {
	TypeID    encoding.TypeID
	Kind      TypeKind
	Enum      *EnumTypeSchema      // non-nil iff Kind == TypeKindEnum
	Composite *CompositeTypeSchema // non-nil iff Kind == TypeKindComposite
}

// typeEntry is the internal registry record. Exactly one payload is non-nil,
// matching kind.
type typeEntry struct {
	kind      TypeKind
	enum      *EnumTypeSchema
	composite *CompositeTypeSchema
}

// foldTypeName normalizes a type or field identifier to its canonical
// case-folded form (identifiers fold to lowercase).
func foldTypeName(name string) string {
	return strings.ToLower(name)
}

// Immutable registry entries shared by every catalog instance: base and
// reserved kinds carry no payload, so registering them must not allocate.
var (
	baseTypeEntry     = &typeEntry{kind: TypeKindBase}
	reservedTypeEntry = &typeEntry{kind: TypeKindReserved}
)

// registerBaseTypes seeds the reserved base types into an unlocked catalog.
func (c *Catalog) registerBaseTypes() {
	for id, name := range baseTypeNames {
		c.typesByID[id] = baseTypeEntry
		c.typesByName[name] = id
	}
	// Physical encoding tags are reserved forever: never allocated as user
	// type IDs, never valid as field references.
	c.typesByID[encoding.TypeEnum] = reservedTypeEntry
	c.typesByID[encoding.TypeComposite] = reservedTypeEntry
}

// allocateTypeIDLocked returns the next user TypeID from the monotonic
// watermark. IDs are never reused, so exhaustion is permanent.
func (c *Catalog) allocateTypeIDLocked() (encoding.TypeID, error) {
	if c.nextTypeID > int(MaxTypeID) {
		return 0, ErrTypeSpaceExhausted
	}
	id := encoding.TypeID(c.nextTypeID)
	c.nextTypeID++
	return id, nil
}

func (c *Catalog) lookupTypeIDLocked(name string) (encoding.TypeID, bool) {
	id, ok := c.typesByName[foldTypeName(name)]
	return id, ok
}

func (c *Catalog) registerTypeLocked(entry *typeEntry) {
	var id encoding.TypeID
	var name string
	switch entry.kind {
	case TypeKindEnum:
		id, name = entry.enum.TypeID, entry.enum.Name
	case TypeKindComposite:
		id, name = entry.composite.TypeID, entry.composite.Name
	default:
		return
	}
	c.typesByID[id] = entry
	c.typesByName[name] = id
	c.typeOrder = append(c.typeOrder, id)
}

// restoreCompositeLocked re-registers a composite under its persisted TypeID,
// bypassing creation-time validation (recovery trusts persisted definitions)
// and advancing the watermark monotonically.
func (c *Catalog) restoreCompositeLocked(comp *CompositeTypeSchema) {
	comp.Name = foldTypeName(comp.Name)
	c.typesByID[comp.TypeID] = &typeEntry{kind: TypeKindComposite, composite: comp}
	c.typesByName[comp.Name] = comp.TypeID
	c.typeOrder = append(c.typeOrder, comp.TypeID)
	if int(comp.TypeID) >= c.nextTypeID {
		c.nextTypeID = int(comp.TypeID) + 1
	}
}

// restoreEnumLocked re-registers an enum under its persisted TypeID.
func (c *Catalog) restoreEnumLocked(et *EnumTypeSchema) {
	et.Name = foldTypeName(et.Name)
	c.typesByID[et.TypeID] = &typeEntry{kind: TypeKindEnum, enum: et}
	c.typesByName[et.Name] = et.TypeID
	c.typeOrder = append(c.typeOrder, et.TypeID)
	if int(et.TypeID) >= c.nextTypeID {
		c.nextTypeID = int(et.TypeID) + 1
	}
}

// computeCompositeDepthsLocked recomputes nesting depths after restore.
// Missing references (corrupt pages) are tolerated for depth accounting, but
// reference cycles are impossible in validated catalogs and are reported as
// corruption instead of recursing forever.
func (c *Catalog) computeCompositeDepthsLocked() error {
	if len(c.typeOrder) == 0 {
		return nil
	}
	visiting := make(map[encoding.TypeID]bool, 8)
	for _, id := range c.typeOrder {
		entry, ok := c.typesByID[id]
		if !ok || entry.kind != TypeKindComposite {
			continue
		}
		if _, err := c.compositeDepthLocked(
			entry.composite,
			make(map[encoding.TypeID]int, 8),
			visiting,
		); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) compositeDepthLocked(
	comp *CompositeTypeSchema,
	memo map[encoding.TypeID]int,
	visiting map[encoding.TypeID]bool,
) (int, error) {
	if d, ok := memo[comp.TypeID]; ok {
		return d, nil
	}
	if visiting[comp.TypeID] {
		return 0, fmt.Errorf("%w: type %d", ErrRecursiveCompositeType, comp.TypeID)
	}
	visiting[comp.TypeID] = true
	defer delete(visiting, comp.TypeID)

	best := 1
	for _, f := range comp.Fields {
		entry, ok := c.typesByID[f.TypeID]
		if !ok || entry.kind != TypeKindComposite {
			continue
		}
		d, err := c.compositeDepthLocked(entry.composite, memo, visiting)
		if err != nil {
			return 0, err
		}
		if d+1 > best {
			best = d + 1
		}
	}
	memo[comp.TypeID] = best
	return best, nil
}

// LookupTypeByName resolves a case-folded type name to its descriptor.
func (c *Catalog) LookupTypeByName(name string) (TypeDescriptor, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	id, ok := c.lookupTypeIDLocked(name)
	if !ok {
		return TypeDescriptor{}, false
	}
	return c.descriptorLocked(id)
}

// LookupTypeByID resolves a TypeID to its descriptor.
func (c *Catalog) LookupTypeByID(typeID encoding.TypeID) (TypeDescriptor, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.descriptorLocked(typeID)
}

func (c *Catalog) descriptorLocked(typeID encoding.TypeID) (TypeDescriptor, bool) {
	entry, ok := c.typesByID[typeID]
	if !ok || entry == nil {
		return TypeDescriptor{}, false
	}
	return TypeDescriptor{
		TypeID:    typeID,
		Kind:      entry.kind,
		Enum:      entry.enum,
		Composite: entry.composite,
	}, true
}

// TypeKindOf reports the kind registered under typeID, if any.
func (c *Catalog) TypeKindOf(typeID encoding.TypeID) (TypeKind, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.typesByID[typeID]
	if !ok || entry == nil {
		return TypeKindInvalid, false
	}
	return entry.kind, true
}

// tombstoneType drops a user type from the in-memory registry while pinning
// its TypeID against reuse. The name becomes free for re-registration
// under a fresh ID. Tombstone persistence is handled by catalog persistence.
func (c *Catalog) tombstoneType(typeID encoding.TypeID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tombstoneTypeLocked(typeID)
}

func (c *Catalog) tombstoneTypeLocked(typeID encoding.TypeID) error {
	entry, ok := c.typesByID[typeID]
	if !ok || (entry.kind != TypeKindEnum && entry.kind != TypeKindComposite) {
		return ErrTypeNotFound
	}
	if c.tombstonedTypeIDs == nil {
		c.tombstonedTypeIDs = make(map[encoding.TypeID]struct{}, 4)
	}

	switch entry.kind {
	case TypeKindEnum:
		delete(c.typesByName, entry.enum.Name)
	case TypeKindComposite:
		delete(c.typesByName, entry.composite.Name)
	}
	delete(c.typesByID, typeID)
	for i, id := range c.typeOrder {
		if id == typeID {
			c.typeOrder = append(c.typeOrder[:i], c.typeOrder[i+1:]...)
			break
		}
	}
	c.tombstonedTypeIDs[typeID] = struct{}{}
	return nil
}

// validateCompositeTypeLocked applies creation-time validation:
// unique case-folded field names, known non-reserved field references, and
// the depth limit. Returns the computed depth.
func (c *Catalog) validateCompositeTypeLocked(fields []ColumnDef) (int, error) {
	depth := 1
	// Duplicate detection via linear scan: field counts are tiny in practice
	// and this keeps the DDL path allocation-free beyond one small slice.
	folded := make([]string, len(fields))
	for i := range fields {
		folded[i] = foldTypeName(fields[i].Name)
		for j := range i {
			if folded[j] == folded[i] {
				return 0, fmt.Errorf("%w: %q", ErrDuplicateFieldName, fields[i].Name)
			}
		}

		entry, ok := c.typesByID[fields[i].TypeID]
		if !ok {
			return 0, fmt.Errorf(
				"%w: field %q references TypeID %d",
				ErrUnknownType,
				fields[i].Name,
				fields[i].TypeID,
			)
		}
		switch entry.kind {
		case TypeKindReserved:
			return 0, fmt.Errorf("%w: field %q references reserved tag %d",
				ErrUnknownType, fields[i].Name, fields[i].TypeID)
		case TypeKindComposite:
			if d := entry.composite.Depth + 1; d > depth {
				depth = d
			}
		}
	}
	if depth > MaxCompositeDepth {
		return depth, ErrCompositeDepthExceeded
	}
	return depth, nil
}
