// Package typemap is the single language↔storage type bridge. It owns both
// directions of the mapping between the front-end's IR types and the storage
// engine's TypeIDs, and the adapter that presents table metadata to the
// front-end as a prql.SchemaProvider. Both statement execution and query
// planning consume this package, so a new storage type is registered in one
// place and the two directions cannot drift apart.
package typemap

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// ErrUnimplemented indicates a construct the backend cannot execute yet. It is
// the boundary gate for abstract types that have no concrete storage encoding.
var ErrUnimplemented = errors.New("zenithdb: not implemented")

// ToStorage maps an abstract IR type to a concrete storage TypeID. For a
// user-defined type (prql.TypeUnknown with a declared name) it resolves the
// name against the catalog. The mapping is total or explicit: every abstract
// type either maps to a storage type or is rejected with a structured error.
func ToStorage(cat *catalog.Catalog, t prql.Type, typeName string) (encoding.TypeID, error) {
	switch t {
	case prql.TypeInt:
		return encoding.TypeInt, nil
	case prql.TypeFloat:
		return encoding.TypeDouble, nil
	case prql.TypeText:
		return encoding.TypeVarchar, nil
	case prql.TypeBlob:
		return encoding.TypeBlob, nil
	case prql.TypeBool:
		return encoding.TypeBoolean, nil
	case prql.TypeUUID:
		return encoding.TypeUUID, nil
	case prql.TypeTimestamp:
		return encoding.TypeTimestampTZ, nil
	case prql.TypeDate:
		return encoding.TypeDate, nil
	case prql.TypeTime:
		return encoding.TypeTime, nil
	case prql.TypeJSON:
		return encoding.TypeJSONB, nil
	case prql.TypeUnknown:
		// A user-defined type: resolve the declared name by identity.
		if cat != nil && typeName != "" {
			norm := strings.ToLower(typeName)
			if ct, ok := cat.GetCompositeTypeByName(norm); ok {
				return ct.TypeID, nil
			}
			if et, ok := cat.GetEnumTypeByName(norm); ok {
				return et.TypeID, nil
			}
		}
		return 0, fmt.Errorf("%w: unknown type %q", catalog.ErrUnknownType, typeName)
	default:
		// array, tuple, range, and null have no concrete storage encoding yet;
		// reject them explicitly rather than coercing silently.
		return 0, fmt.Errorf("%w: type %s", ErrUnimplemented, t)
	}
}

// ToIR maps a storage TypeID to the front-end IR type.
func ToIR(id encoding.TypeID, cat *catalog.Catalog) prql.Type {
	switch id {
	case encoding.TypeInt:
		return prql.TypeInt
	case encoding.TypeDouble:
		return prql.TypeFloat
	case encoding.TypeVarchar:
		return prql.TypeText
	case encoding.TypeBlob:
		return prql.TypeBlob
	case encoding.TypeBoolean:
		return prql.TypeBool
	case encoding.TypeUUID:
		return prql.TypeUUID
	case encoding.TypeJSONB:
		return prql.TypeJSON
	case encoding.TypeTimestampTZ:
		return prql.TypeTimestamp
	case encoding.TypeDate:
		return prql.TypeDate
	case encoding.TypeTime:
		return prql.TypeTime
	}
	if cat != nil {
		if _, ok := cat.GetEnumTypeByID(id); ok {
			return prql.TypeEnum
		}
		if _, ok := cat.GetCompositeTypeByID(id); ok {
			return prql.TypeComposite
		}
	}
	return prql.TypeUnknown
}

// NewSchemaProvider adapts a table.Provider (plus an optional catalog for
// composite and enum types) to prql.SchemaProvider. It is the single place
// where storage column metadata crosses into the language front-end.
func NewSchemaProvider(provider table.Provider, cat *catalog.Catalog) prql.SchemaProvider {
	return &schemaProvider{provider: provider, cat: cat}
}

type schemaProvider struct {
	provider table.Provider
	cat      *catalog.Catalog
}

func (p *schemaProvider) Schema(name string) ([]prql.Column, error) {
	view, err := p.provider.GetTable(name)
	if err != nil {
		return nil, err
	}
	uniqueCols := make(map[string]bool)
	for _, idx := range view.Indexes() {
		// Only a single-column unique index makes its column unique; a
		// composite unique index constrains the tuple, not each column.
		if idx.IsUnique && len(idx.Columns) == 1 {
			uniqueCols[strings.ToLower(idx.Columns[0])] = true
		}
	}

	cols := make([]prql.Column, len(view.Schema()))
	for i, colName := range view.Schema() {
		var typeID encoding.TypeID
		if i < len(view.ColumnMeta()) {
			typeID = view.ColumnMeta()[i].TypeID
		}
		cols[i] = irColumn(colName, typeID, 0, p.cat)
		if i < len(view.ColumnMeta()) {
			cols[i].PrimaryKey = view.ColumnMeta()[i].IsPrimary
		}
		cols[i].Unique = uniqueCols[strings.ToLower(colName)]
	}
	return cols, nil
}

// Enum returns a declared enum type by name, adapting the catalog's positional
// value list into ordered members. The enum's TypeID crosses as an opaque
// identity; the front-end never learns the storage encoding.
func (p *schemaProvider) Enum(name string) (prql.EnumType, bool) {
	if p.cat == nil {
		return prql.EnumType{}, false
	}
	et, ok := p.cat.GetEnumTypeByName(name)
	if !ok {
		return prql.EnumType{}, false
	}
	members := make([]prql.EnumMember, len(et.Members))
	for i, m := range et.Members {
		members[i] = prql.EnumMember{Name: m.Name, Value: int64(m.Value)}
	}
	return prql.EnumType{ID: int(et.TypeID), Members: members}, true
}

// irColumn builds a resolved IR column, expanding composite fields recursively
// via the catalog so dotted paths resolve to the correct durable field IDs.
func irColumn(name string, typeID encoding.TypeID, fieldID int, cat *catalog.Catalog) prql.Column {
	col := prql.Column{Name: name, Type: ToIR(typeID, cat), FieldID: fieldID}
	if cat != nil {
		if ct, ok := cat.GetCompositeTypeByID(typeID); ok {
			for _, f := range ct.Fields {
				col.Fields = append(col.Fields, irColumn(f.Name, f.TypeID, int(f.ID), cat))
			}
		}
	}
	return col
}
