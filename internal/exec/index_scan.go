package exec

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// ResolveIndexedValue resolves the value and column metadata an index on
// colPath sees for the given row. colPath is either a direct column name or a
// dotted leaf path into a composite column ("location.zip"). The returned
// metadata describes the leaf so key encoding is typed correctly; cat (may be
// nil) supplies declared enum values for composite enum leaves.
func ResolveIndexedValue(table *TableData, row []any, colPath string, cat *catalog.Catalog) (any, ColumnMeta, error) {
	if !strings.Contains(colPath, ".") {
		for i, col := range table.Schema {
			if strings.EqualFold(col, colPath) {
				var meta ColumnMeta
				if i < len(table.ColumnMeta) {
					meta = table.ColumnMeta[i]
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
		return nil, ColumnMeta{}, fmt.Errorf("column %q not found in table %q", colPath, table.Schema)
	}

	parts := strings.SplitN(colPath, ".", 2)
	parentName, leafName := parts[0], parts[1]
	for i, col := range table.Schema {
		if !strings.EqualFold(col, parentName) {
			continue
		}
		var meta ColumnMeta
		if i < len(table.ColumnMeta) {
			meta = table.ColumnMeta[i]
		}
		if len(meta.CompositeFields) == 0 {
			return nil, ColumnMeta{}, fmt.Errorf("column %q is not composite", parentName)
		}
		cv, _ := row[i].(*CompositeValue)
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
						leafMeta.EnumValues = et.Values
					}
				}
				return cv.Fields[f.ID], leafMeta, nil
			}
		}
		return nil, ColumnMeta{}, fmt.Errorf("field %q not found in composite %q", leafName, parentName)
	}
	return nil, ColumnMeta{}, fmt.Errorf("column %q not found in table %q", parentName, table.Schema)
}

// IndexScanOperator retrieves tuples by index lookup on an indexed column.
type IndexScanOperator struct {
	TableName string
	IndexName string
	Column    string
	Op        prql.TokenType
	TargetVal any
	table     *TableData
	matching  []*Tuple
	cursor    int

	// Column accessor resolved once per Init. colOrdinal is the schema index
	// holding the value — the column itself, or the parent composite for a
	// dotted leaf path ("location.zip"). isDotted/leafFieldID distinguish the
	// two shapes; colMeta types key encoding. colOrdinal stays -1 when the
	// column cannot be resolved against the schema, and every path then falls
	// back to per-row resolution.
	colOrdinal  int
	isDotted    bool
	leafFieldID catalog.FieldID
	colMeta     ColumnMeta
}

// NewIndexScanOperator creates an IndexScanOperator.
func NewIndexScanOperator(
	tableName, indexName, column string,
	op prql.TokenType,
	targetVal any,
	table *TableData,
) *IndexScanOperator {
	return &IndexScanOperator{
		TableName: tableName,
		IndexName: indexName,
		Column:    column,
		Op:        op,
		TargetVal: targetVal,
		table:     table,
		cursor:    0,
	}
}

func (op *IndexScanOperator) Init(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	op.matching = nil
	op.cursor = 0
	if op.table == nil {
		return nil
	}
	op.resolveColumn()

	// Fast path: equality and range predicates are resolved through the live
	// index tree. Anything the tree cannot serve (other operators, missing
	// tree, unencodable target) falls through to the full scan below.
	handled, err := op.tryTreeLookup(ctx)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}

	evalCtx := &EvalContext{
		Schema: op.table.Schema,
	}

	for i, row := range op.table.Rows {
		if err := checkContext(ctx); err != nil {
			return err
		}
		tup := &Tuple{
			RowID:  page.RowID(uint64(i + 1)),
			Values: row,
		}
		evalCtx.Tuple = tup

		var val any
		if op.colOrdinal >= 0 {
			val = op.cachedValue(row)
		} else {
			v, rerr := ResolveField(tup, op.table.Schema, op.Column)
			if rerr != nil {
				continue
			}
			val = v
		}

		matched, err := evalBinary(op.Op, val, op.TargetVal)
		if err != nil {
			continue
		}

		if b, ok := matched.(bool); ok && b {
			op.matching = append(op.matching, tup)
		}
	}

	return nil
}

// resolveColumn resolves the indexed column once per Init: the schema ordinal
// holding the value, the leaf's field ID for dotted paths, and the metadata
// that types key encoding. Unresolvable columns leave colOrdinal at -1.
func (op *IndexScanOperator) resolveColumn() {
	op.colOrdinal = -1
	op.isDotted = false
	op.leafFieldID = 0
	op.colMeta = ColumnMeta{}
	if !strings.Contains(op.Column, ".") {
		for i, col := range op.table.Schema {
			if strings.EqualFold(col, op.Column) {
				op.colOrdinal = i
				if i < len(op.table.ColumnMeta) {
					op.colMeta = op.table.ColumnMeta[i]
				} else {
					op.colMeta = ColumnMeta{Name: col, IsNullable: true}
				}
				return
			}
		}
		return
	}

	parts := strings.SplitN(op.Column, ".", 2)
	for i, col := range op.table.Schema {
		if !strings.EqualFold(col, parts[0]) {
			continue
		}
		if i >= len(op.table.ColumnMeta) {
			return
		}
		meta := op.table.ColumnMeta[i]
		for _, f := range meta.CompositeFields {
			if strings.EqualFold(f.Name, parts[1]) {
				op.colOrdinal = i
				op.isDotted = true
				op.leafFieldID = f.ID
				op.colMeta = ColumnMeta{Name: op.Column, TypeID: f.TypeID, IsNullable: !f.NotNull}
				return
			}
		}
		return
	}
}

// cachedValue extracts the indexed value from a row through the accessor
// resolved at Init. A parent-NULL composite or a missing leaf yields nil so
// the predicate's three-valued logic excludes the row, matching
// ResolveIndexedValue's contract. The leaf is addressed by its declared field
// ID: composite values materialize their FieldNames map from the same
// declaration, so the ID is the stable address and no per-row name lookup is
// needed.
func (op *IndexScanOperator) cachedValue(row []any) any {
	if op.colOrdinal >= len(row) {
		return nil
	}
	if !op.isDotted {
		return row[op.colOrdinal]
	}
	cv, _ := row[op.colOrdinal].(*CompositeValue)
	if cv == nil || cv.Null {
		return nil
	}
	return cv.Fields[op.leafFieldID]
}

// tryTreeLookup resolves a predicate through the live index tree: equality
// via exact-key lookup, and >, >=, <, <= via range scans over the encoded key
// with the matching bound inclusivity (a nil bound is open). Returns
// handled=false when the tree cannot serve the predicate; the caller then
// falls back to the full scan. Candidates proposed by the tree are
// re-verified with the same predicate evaluation the scan applies, so results
// are identical even when key encoding collapses distinct values (decimals
// differing only in scale, timestamps differing only in offset).
func (op *IndexScanOperator) tryTreeLookup(ctx context.Context) (bool, error) {
	switch op.Op {
	case prql.TokenEq, prql.TokenGt, prql.TokenGte, prql.TokenLt, prql.TokenLte:
	default:
		return false, nil
	}
	if op.colOrdinal < 0 {
		return false, nil
	}
	tree := op.table.IndexTrees[op.IndexName]
	if tree == nil {
		return false, nil
	}
	key, usable := indexKeyForTarget(op.colMeta, op.TargetVal)
	if !usable {
		return false, nil
	}

	var rowIDs []page.RowID
	var err error
	switch op.Op {
	case prql.TokenEq:
		rowIDs, err = tree.LookupAll(key)
	case prql.TokenGt:
		rowIDs, err = tree.LookupRange(key, nil, false, false)
	case prql.TokenGte:
		rowIDs, err = tree.LookupRange(key, nil, true, false)
	case prql.TokenLt:
		rowIDs, err = tree.LookupRange(nil, key, false, false)
	case prql.TokenLte:
		rowIDs, err = tree.LookupRange(nil, key, false, true)
	}
	if err != nil {
		return true, err
	}
	for _, rowID := range rowIDs {
		if err := checkContext(ctx); err != nil {
			return true, err
		}
		if rowID == 0 || rowID > page.RowID(len(op.table.Rows)) {
			continue // stale entry; DML maintenance keeps these in sync
		}
		rowIdx := int(rowID) - 1
		row := op.table.Rows[rowIdx]
		val := op.cachedValue(row)
		matched, merr := evalBinary(op.Op, val, op.TargetVal)
		if merr != nil {
			continue
		}
		if b, ok := matched.(bool); ok && b {
			// The tuple is materialized only for candidates that pass
			// verification; rejected candidates allocate nothing.
			op.matching = append(op.matching, &Tuple{RowID: rowID, Values: row})
		}
	}
	return true, nil
}

// indexKeyForTarget encodes a query target value for tree lookup. A false
// second return means the tree cannot serve this target (NULL, or a value
// whose type has no encoding for this column) and the caller must fall back
// to the full scan.
func indexKeyForTarget(meta ColumnMeta, val any) ([]byte, bool) {
	key, ok, err := index.EncodeIndexKey(meta.KeyMeta(), val)
	if err != nil || !ok {
		return nil, false
	}
	return key, true
}

func (op *IndexScanOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if op.cursor >= len(op.matching) {
		return nil, io.EOF
	}
	t := op.matching[op.cursor]
	op.cursor++
	return t, nil
}

func (op *IndexScanOperator) Close() error {
	op.matching = nil
	return nil
}

func (op *IndexScanOperator) Schema() []string {
	if op.table == nil {
		return nil
	}
	return op.table.Schema
}

// FindMatchingIndex returns an IndexMeta if the column is indexed.
func FindMatchingIndex(table *TableData, column string) (IndexMeta, bool) {
	if table == nil {
		return IndexMeta{}, false
	}
	for _, idx := range table.Indexes {
		if strings.EqualFold(idx.Column, column) {
			return idx, true
		}
	}
	return IndexMeta{}, false
}
