package exec

import (
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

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
	cols := make([]prql.Column, len(view.Schema()))
	for i, colName := range view.Schema() {
		var typeID encoding.TypeID
		if i < len(view.ColumnMeta()) {
			typeID = view.ColumnMeta()[i].TypeID
		}
		cols[i] = irColumn(colName, typeID, 0, p.cat)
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
	col := prql.Column{Name: name, Type: irTypeOf(typeID, cat), FieldID: fieldID}
	if cat != nil {
		if ct, ok := cat.GetCompositeTypeByID(typeID); ok {
			for _, f := range ct.Fields {
				col.Fields = append(col.Fields, irColumn(f.Name, f.TypeID, int(f.ID), cat))
			}
		}
	}
	return col
}

// irTypeOf maps a storage TypeID to the front-end IR type.
func irTypeOf(id encoding.TypeID, cat *catalog.Catalog) prql.Type {
	switch id {
	case encoding.TypeInt:
		return prql.TypeInt
	case encoding.TypeDouble:
		return prql.TypeFloat
	case encoding.TypeVarchar:
		return prql.TypeText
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
