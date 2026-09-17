package catalog

import (
	"errors"
	"strconv"
	"strings"

	"zenithdb/page"
)

var (
	// ErrTypeAlreadyExists indicates a composite type with the same name is already registered.
	ErrTypeAlreadyExists = errors.New("type already exists in catalog")

	// ErrTypeNotFound indicates a composite type was not found in the catalog.
	ErrTypeNotFound = errors.New("type not found in catalog")

	// ErrEmptyCompositeType indicates a composite type definition has no fields.
	ErrEmptyCompositeType = errors.New("composite type must contain at least one field")

	// ErrRecursiveCompositeType indicates a cyclic or recursive composite type definition.
	ErrRecursiveCompositeType = errors.New("recursive or cyclic composite type definition detected")
)

const (
	// FirstUserTypeID is the initial TypeID assigned to user-defined composite types.
	FirstUserTypeID TypeID = 100
)

// CompositeTypeSchema defines a user-defined composite struct schema.
type CompositeTypeSchema struct {
	TypeID TypeID
	Name   string
	Fields []ColumnDef
}

// CompositeFieldMapping tracks the mapping of a parent composite struct to its flattened leaf columns.
type CompositeFieldMapping struct {
	ParentName     string
	ParentIndex    int // 0-based index of composite column in parent schema
	StartLeafIndex int // 0-based index of first leaf field in flattened record
	LeafCount      int // number of scalar leaf fields in the composite struct
}

// AddCompositeType registers a user-defined composite type schema.
func (c *Catalog) AddCompositeType(name string, fields []ColumnDef) (*CompositeTypeSchema, error) {
	if len(fields) == 0 {
		return nil, ErrEmptyCompositeType
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	for _, ct := range c.compositeTypes {
		if ct.Name == name {
			return nil, ErrTypeAlreadyExists
		}
	}

	typeID := c.nextTypeID
	if typeID < FirstUserTypeID {
		typeID = FirstUserTypeID
	}
	c.nextTypeID = typeID + 1

	comp := &CompositeTypeSchema{
		TypeID: typeID,
		Name:   name,
		Fields: append([]ColumnDef(nil), fields...),
	}

	c.compositeTypes = append(c.compositeTypes, comp)
	return comp, nil
}

// CompositeTypes returns a copy of all registered composite type schemas.
func (c *Catalog) CompositeTypes() []*CompositeTypeSchema {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*CompositeTypeSchema, len(c.compositeTypes))
	copy(out, c.compositeTypes)
	return out
}

// GetCompositeTypeByName retrieves a composite type schema by name.
func (c *Catalog) GetCompositeTypeByName(name string) (*CompositeTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, ct := range c.compositeTypes {
		if ct.Name == name {
			return ct, true
		}
	}
	return nil, false
}

// GetCompositeTypeByID retrieves a composite type schema by its unique TypeID.
func (c *Catalog) GetCompositeTypeByID(typeID TypeID) (*CompositeTypeSchema, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, ct := range c.compositeTypes {
		if ct.TypeID == typeID {
			return ct, true
		}
	}
	return nil, false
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

func (c *Catalog) getCompositeTypeLocked(typeID TypeID) (*CompositeTypeSchema, bool) {
	for _, ct := range c.compositeTypes {
		if ct.TypeID == typeID {
			return ct, true
		}
	}
	return nil, false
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
				IsNullable: f.IsNullable,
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

// encodeCompositeFieldDefs encodes field definitions into a string format for sys_types storage.
func encodeCompositeFieldDefs(fields []ColumnDef) string {
	var sb strings.Builder
	for i, f := range fields {
		if i > 0 {
			sb.WriteByte(';')
		}
		nullByte := byte('0')
		if f.IsNullable {
			nullByte = '1'
		}
		sb.WriteString(f.Name)
		sb.WriteByte(':')
		sb.WriteString(strconv.FormatUint(uint64(f.TypeID), 10))
		sb.WriteByte(':')
		sb.WriteByte(nullByte)
	}
	return sb.String()
}

// decodeCompositeFieldDefs decodes field definitions from the string format stored in sys_types.
func decodeCompositeFieldDefs(raw string) []ColumnDef {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ";")
	fields := make([]ColumnDef, 0, len(parts))
	for _, p := range parts {
		sub := strings.Split(p, ":")
		if len(sub) < 3 {
			continue
		}
		name := sub[0]
		typeIDVal, err := strconv.ParseUint(sub[1], 10, 16)
		if err != nil {
			continue
		}
		isNullable := sub[2] == "1"
		fields = append(fields, ColumnDef{
			Name:       name,
			TypeID:     TypeID(typeIDVal),
			IsNullable: isNullable,
		})
	}
	return fields
}
