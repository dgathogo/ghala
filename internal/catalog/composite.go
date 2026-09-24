package catalog

import (
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/page"
)

// FirstUserTypeID is the initial TypeID assigned to user-defined types.
const FirstUserTypeID TypeID = 100

// FieldID identifies a field within a composite type. IDs are 1-based,
// assigned in declaration order at create time, and stable for the type's
// lifetime. Field paths — never names — are the durable identity of leaves.
type FieldID uint16

// CompositeField is one typed field of a composite type.
type CompositeField struct {
	ID      FieldID
	Name    string // case-folded canonical name
	TypeID  TypeID
	NotNull bool
}

// CompositeTypeSchema defines a user-defined composite struct schema.
//
// Name is the case-folded canonical form. Depth is the nesting depth: 1 for a
// flat composite, 1 + max(field depths) when fields reference other composites
// (bounded by MaxCompositeDepth at creation time).
type CompositeTypeSchema struct {
	TypeID TypeID
	Name   string
	Fields []CompositeField
	Depth  int
}

// CompositeFieldMapping tracks the mapping of a parent composite struct to its flattened leaf columns.
type CompositeFieldMapping struct {
	ParentName     string
	ParentIndex    int // 0-based index of composite column in parent schema
	StartLeafIndex int // 0-based index of first leaf field in flattened record
	LeafCount      int // number of scalar leaf fields in the composite struct
}

// AddCompositeType registers a user-defined composite type schema after
// creation-time validation: non-empty, at most MaxTypeFieldsPerType
// fields, unique case-folded field names, field references to known
// non-reserved types, and total nesting depth within MaxCompositeDepth.
func (c *Catalog) AddCompositeType(name string, fields []ColumnDef) (*CompositeTypeSchema, error) {
	if len(fields) == 0 {
		return nil, ErrEmptyCompositeType
	}
	if len(fields) > MaxTypeFieldsPerType {
		return nil, ErrTooManyTypeFields
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.lookupTypeIDLocked(name); exists {
		return nil, ErrTypeAlreadyExists
	}

	depth, err := c.validateCompositeTypeLocked(fields)
	if err != nil {
		return nil, err
	}

	typeID, err := c.allocateTypeIDLocked()
	if err != nil {
		return nil, err
	}

	comp := &CompositeTypeSchema{
		TypeID: typeID,
		Name:   foldTypeName(name),
		Fields: toCompositeFields(fields),
		Depth:  depth,
	}
	c.registerTypeLocked(&typeEntry{kind: TypeKindComposite, composite: comp})
	return comp, nil
}

// toCompositeFields converts creation-time field definitions into stored
// CompositeField records, assigning stable 1-based FieldIDs in declaration
// order and mapping IsNullable to NotNull.
func toCompositeFields(fields []ColumnDef) []CompositeField {
	out := make([]CompositeField, len(fields))
	for i, f := range fields {
		out[i] = CompositeField{
			ID:      FieldID(i + 1),
			Name:    foldTypeName(f.Name),
			TypeID:  f.TypeID,
			NotNull: !f.IsNullable,
		}
	}
	return out
}

// CompositeTypes returns a copy of all registered composite type schemas in
// registration order.
func (c *Catalog) CompositeTypes() []*CompositeTypeSchema {
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make([]*CompositeTypeSchema, 0, len(c.typeOrder))
	for _, id := range c.typeOrder {
		if entry := c.typesByID[id]; entry != nil && entry.kind == TypeKindComposite {
			out = append(out, entry.composite)
		}
	}
	return out
}

// GetCompositeTypeByName retrieves a composite type schema by (case-folded) name.
func (c *Catalog) GetCompositeTypeByName(name string) (*CompositeTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	id, ok := c.typesByName[foldTypeName(name)]
	if !ok {
		return nil, false
	}
	entry := c.typesByID[id]
	if entry == nil || entry.kind != TypeKindComposite {
		return nil, false
	}
	return entry.composite, true
}

// GetCompositeTypeByID retrieves a composite type schema by its unified TypeID.
func (c *Catalog) GetCompositeTypeByID(typeID TypeID) (*CompositeTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.typesByID[typeID]
	if !ok || entry.kind != TypeKindComposite {
		return nil, false
	}
	return entry.composite, true
}

// FlattenColumns recursively flattens composite struct columns into scalar leaf columns.
// Returns the flattened leaf columns and the composite mappings for NullBitmap tracking.
func (c *Catalog) FlattenColumns(cols []ColumnDef) ([]ColumnDef, []CompositeFieldMapping, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var flattened []ColumnDef
	var mappings []CompositeFieldMapping
	visited := make(map[TypeID]bool)
	parentIdx := 0

	for _, col := range cols {
		if ct, ok := c.getCompositeTypeLocked(col.TypeID); ok {
			startLeaf := len(flattened)
			if err := c.flattenRecursive(col.Name, ct, &flattened, visited); err != nil {
				return nil, nil, err
			}
			leafCount := len(flattened) - startLeaf
			mappings = append(mappings, CompositeFieldMapping{
				ParentName:     col.Name,
				ParentIndex:    parentIdx,
				StartLeafIndex: startLeaf,
				LeafCount:      leafCount,
			})
			parentIdx++
		} else {
			flattened = append(flattened, col)
		}
	}

	return flattened, mappings, nil
}

// getCompositeTypeLocked resolves a TypeID to a composite schema, if composite.
func (c *Catalog) getCompositeTypeLocked(typeID TypeID) (*CompositeTypeSchema, bool) {
	entry, ok := c.typesByID[typeID]
	if !ok || entry.kind != TypeKindComposite {
		return nil, false
	}
	return entry.composite, true
}

func (c *Catalog) flattenRecursive(
	prefix string,
	ct *CompositeTypeSchema,
	dst *[]ColumnDef,
	visited map[TypeID]bool,
) error {
	if visited[ct.TypeID] {
		return ErrRecursiveCompositeType
	}
	visited[ct.TypeID] = true
	defer func() { visited[ct.TypeID] = false }()

	for _, f := range ct.Fields {
		fieldName := prefix + "." + f.Name
		if nested, ok := c.getCompositeTypeLocked(f.TypeID); ok {
			if err := c.flattenRecursive(fieldName, nested, dst, visited); err != nil {
				return err
			}
		} else {
			*dst = append(*dst, ColumnDef{
				Name:       fieldName,
				TypeID:     f.TypeID,
				IsNullable: !f.NotNull,
			})
		}
	}

	return nil
}

// SetCompositeNull marks all leaf fields of a composite struct as NULL in the NullBitmap,
// and sets the dedicated parent-null flag.
func SetCompositeNull(nb *page.NullBitmap, mapping CompositeFieldMapping) {
	for i := mapping.StartLeafIndex; i < mapping.StartLeafIndex+mapping.LeafCount; i++ {
		nb.SetNull(i)
	}
	nb.SetParentNull(mapping.ParentIndex)
}

// IsCompositeNull reports whether a composite struct parent is marked NULL.
func IsCompositeNull(nb *page.NullBitmap, mapping CompositeFieldMapping) bool {
	return nb.IsParentNull(mapping.ParentIndex)
}

// encodeCompositeFieldDefs encodes field definitions into a string format for
// sys_types storage: id:name:typeid:notnull entries joined by ';'.
func encodeCompositeFieldDefs(fields []CompositeField) string {
	var sb strings.Builder
	for i, f := range fields {
		if i > 0 {
			sb.WriteByte(';')
		}
		nullByte := byte('0')
		if !f.NotNull {
			nullByte = '1'
		}
		sb.WriteString(strconv.FormatUint(uint64(f.ID), 10))
		sb.WriteByte(':')
		sb.WriteString(f.Name)
		sb.WriteByte(':')
		sb.WriteString(strconv.FormatUint(uint64(f.TypeID), 10))
		sb.WriteByte(':')
		sb.WriteByte(nullByte)
	}
	return sb.String()
}

// decodeCompositeFieldDefs decodes field definitions from the string format stored in sys_types.
func decodeCompositeFieldDefs(raw string) []CompositeField {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ";")
	fields := make([]CompositeField, 0, len(parts))
	for _, p := range parts {
		sub := strings.Split(p, ":")
		if len(sub) < 4 {
			continue
		}
		idVal, err := strconv.ParseUint(sub[0], 10, 16)
		if err != nil {
			continue
		}
		typeIDVal, err := strconv.ParseUint(sub[2], 10, 16)
		if err != nil {
			continue
		}
		fields = append(fields, CompositeField{
			ID:      FieldID(idVal),
			Name:    sub[1],
			TypeID:  TypeID(typeIDVal),
			NotNull: sub[3] == "0",
		})
	}
	return fields
}
