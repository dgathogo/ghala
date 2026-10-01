package exec

import (
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/sema"
)

// NewSchemaProvider adapts a TableProvider (plus an optional catalog for
// composite and enum types) to sema.SchemaProvider. It is the single place
// where storage column metadata crosses into the language front-end.
func NewSchemaProvider(provider TableProvider, cat *catalog.Catalog) sema.SchemaProvider {
	return &schemaProvider{provider: provider, cat: cat}
}

type schemaProvider struct {
	provider TableProvider
	cat      *catalog.Catalog
}

func (p *schemaProvider) Schema(name string) ([]ir.Column, error) {
	tbl, err := p.provider.GetTable(name)
	if err != nil {
		return nil, err
	}
	cols := make([]ir.Column, len(tbl.Schema))
	for i, colName := range tbl.Schema {
		var typeID encoding.TypeID
		if i < len(tbl.ColumnMeta) {
			typeID = tbl.ColumnMeta[i].TypeID
		}
		cols[i] = irColumn(colName, typeID, 0, p.cat)
	}
	return cols, nil
}

// irColumn builds a resolved IR column, expanding composite fields recursively
// via the catalog so dotted paths resolve to the correct durable field IDs.
func irColumn(name string, typeID encoding.TypeID, fieldID int, cat *catalog.Catalog) ir.Column {
	col := ir.Column{Name: name, Type: irTypeOf(typeID, cat), FieldID: fieldID}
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
func irTypeOf(id encoding.TypeID, cat *catalog.Catalog) ir.Type {
	switch id {
	case encoding.TypeInt:
		return ir.TypeInt
	case encoding.TypeDouble:
		return ir.TypeFloat
	case encoding.TypeVarchar:
		return ir.TypeText
	case encoding.TypeBoolean:
		return ir.TypeBool
	case encoding.TypeBlob:
		return ir.TypeBlob
	case encoding.TypeTimestampTZ:
		return ir.TypeTimestamp
	}
	if cat != nil {
		if _, ok := cat.GetEnumTypeByID(id); ok {
			return ir.TypeEnum
		}
		if _, ok := cat.GetCompositeTypeByID(id); ok {
			return ir.TypeComposite
		}
	}
	return ir.TypeUnknown
}
