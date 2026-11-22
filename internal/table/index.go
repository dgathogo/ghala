package table

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/index"
)

// ResolveIndexedValue resolves the value and column metadata an index on
// colPath sees for the given row. colPath is either a direct column name or a
// dotted leaf path into a composite column ("location.zip"). The returned
// metadata describes the leaf so key encoding is typed correctly; cat (may be
// nil) supplies declared enum values for composite enum leaves.
func (t *Table) ResolveIndexedValue(
	row []any,
	colPath string,
	cat *catalog.Catalog,
) (any, ColumnMeta, error) {
	return resolveIndexedValue(t, row, colPath, cat)
}

// IndexKeyForRow encodes the key an index sees for the given row values. A
// single-column index uses the column's typed encoding directly; a
// multi-column index uses the composite (escaped, terminated) encoding. ok is
// false when any indexed component is NULL. A single-column NULL produces no
// key (nil); a composite NULL produces a key with a NULL-component sentinel, so
// the row is still indexed under its leading columns and a leading-prefix probe
// finds it. Callers that build the index insert the key when it is non-nil;
// callers that probe or enforce uniqueness skip it when ok is false, since a
// NULL key matches nothing.
func IndexKeyForRow(
	v View,
	cat *catalog.Catalog,
	idx IndexMeta,
	row []any,
) ([]byte, bool, error) {
	if len(idx.Columns) == 1 {
		val, meta, err := v.ResolveIndexedValue(row, idx.Columns[0], cat)
		if err != nil {
			return nil, false, err
		}
		return index.EncodeIndexKey(meta.KeyMeta(), val)
	}
	metas := make([]index.KeyMeta, len(idx.Columns))
	vals := make([]any, len(idx.Columns))
	for i, colPath := range idx.Columns {
		val, meta, err := v.ResolveIndexedValue(row, colPath, cat)
		if err != nil {
			return nil, false, err
		}
		metas[i] = meta.KeyMeta()
		vals[i] = val
	}
	return index.EncodeCompositeIndexKey(metas, vals)
}

// resolveIndexedValue is ResolveIndexedValue over a concrete table.
func resolveIndexedValue(
	tbl *Table,
	row []any,
	colPath string,
	cat *catalog.Catalog,
) (any, ColumnMeta, error) {
	if !strings.Contains(colPath, ".") {
		for i, col := range tbl.schema {
			if strings.EqualFold(col, colPath) {
				var meta ColumnMeta
				if i < len(tbl.columnMeta) {
					meta = tbl.columnMeta[i]
				} else {
					meta = ColumnMeta{Name: col, IsNullable: true}
				}
				var val any
				if i < len(row) {
					val = row[i]
				}
				return val, meta, nil
			}
		}
		return nil, ColumnMeta{}, fmt.Errorf("column %q not found in table %q", colPath, tbl.schema)
	}

	parts := strings.SplitN(colPath, ".", 2)
	parentName, leafName := parts[0], parts[1]
	for i, col := range tbl.schema {
		if !strings.EqualFold(col, parentName) {
			continue
		}
		var meta ColumnMeta
		if i < len(tbl.columnMeta) {
			meta = tbl.columnMeta[i]
		}
		if len(meta.CompositeFields) == 0 {
			return nil, ColumnMeta{}, fmt.Errorf("column %q is not composite", parentName)
		}
		cv, _ := row[i].(*composite.Record)
		if cv == nil || cv.Null {
			return nil, meta, nil // parent NULL: leaf is unreachable, excluded
		}
		for _, f := range meta.CompositeFields {
			if strings.EqualFold(f.Name, leafName) {
				leafMeta := ColumnMeta{
					Name:       colPath,
					TypeID:     f.TypeID,
					IsNullable: !f.NotNull,
				}
				if cat != nil {
					if et, ok := cat.GetEnumTypeByID(f.TypeID); ok {
						leafMeta.EnumValues = et.Values()
					}
				}
				return cv.Fields[f.ID], leafMeta, nil
			}
		}
		return nil, ColumnMeta{}, fmt.Errorf(
			"field %q not found in composite %q",
			leafName,
			parentName,
		)
	}
	return nil, ColumnMeta{}, fmt.Errorf("column %q not found in table %q", parentName, tbl.schema)
}
