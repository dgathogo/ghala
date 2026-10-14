package exec

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// ResolveIndexedValue resolves the value and column metadata an index on
// colPath sees for the given row. colPath is either a direct column name or a
// dotted leaf path into a composite column ("location.zip"). The returned
// metadata describes the leaf so key encoding is typed correctly; cat (may be
// nil) supplies declared enum values for composite enum leaves.
func ResolveIndexedValue(
	tbl *table.Table,
	row []any,
	colPath string,
	cat *catalog.Catalog,
) (any, table.ColumnMeta, error) {
	if !strings.Contains(colPath, ".") {
		for i, col := range tbl.Schema {
			if strings.EqualFold(col, colPath) {
				var meta table.ColumnMeta
				if i < len(tbl.ColumnMeta) {
					meta = tbl.ColumnMeta[i]
				} else {
					meta = table.ColumnMeta{Name: col, IsNullable: true}
				}
				var val any
				if i < len(row) {
					val = row[i]
				}
				return val, meta, nil
			}
		}
		return nil, table.ColumnMeta{}, fmt.Errorf("column %q not found in table %q", colPath, tbl.Schema)
	}

	parts := strings.SplitN(colPath, ".", 2)
	parentName, leafName := parts[0], parts[1]
	for i, col := range tbl.Schema {
		if !strings.EqualFold(col, parentName) {
			continue
		}
		var meta table.ColumnMeta
		if i < len(tbl.ColumnMeta) {
			meta = tbl.ColumnMeta[i]
		}
		if len(meta.CompositeFields) == 0 {
			return nil, table.ColumnMeta{}, fmt.Errorf("column %q is not composite", parentName)
		}
		cv, _ := row[i].(*composite.Record)
		if cv == nil || cv.Null {
			return nil, meta, nil // parent NULL: leaf is unreachable, excluded
		}
		for _, f := range meta.CompositeFields {
			if strings.EqualFold(f.Name, leafName) {
				leafMeta := table.ColumnMeta{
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
		return nil, table.ColumnMeta{}, fmt.Errorf("field %q not found in composite %q", leafName, parentName)
	}
	return nil, table.ColumnMeta{}, fmt.Errorf("column %q not found in table %q", parentName, tbl.Schema)
}

// IndexScanOperator retrieves tuples by index lookup on an indexed column.
type IndexScanOperator struct {
	TableName string
	IndexName string
	Ref       *ir.ColumnRef
	Op        token.Type
	TargetVal any
	table     *table.Table
	colMeta   table.ColumnMeta
	matching  []*Tuple
	cursor    int
}

// NewIndexScanOperator creates an IndexScanOperator for a resolved column
// reference.
func NewIndexScanOperator(
	tableName, indexName string,
	ref *ir.ColumnRef,
	op token.Type,
	targetVal any,
	tbl *table.Table,
) *IndexScanOperator {
	return &IndexScanOperator{
		TableName: tableName,
		IndexName: indexName,
		Ref:       ref,
		Op:        op,
		TargetVal: targetVal,
		table:     tbl,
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
	op.resolveMeta()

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

	for i, row := range op.table.Rows {
		if err := checkContext(ctx); err != nil {
			return err
		}
		tup := &Tuple{
			RowID:  page.RowID(uint64(i + 1)),
			Values: row,
		}
		val, rerr := resolveColumnRef(op.Ref, tup)
		if rerr != nil {
			continue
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

// resolveMeta computes the column metadata that types key encoding, walking the
// resolved path into composite fields for dotted references.
func (op *IndexScanOperator) resolveMeta() {
	op.colMeta = table.ColumnMeta{Name: op.Ref.Name, IsNullable: true}
	if op.Ref.Index < 0 || op.Ref.Index >= len(op.table.ColumnMeta) {
		return
	}
	meta := op.table.ColumnMeta[op.Ref.Index]
	for _, fid := range op.Ref.Path {
		found := false
		for _, f := range meta.CompositeFields {
			if int(f.ID) == fid {
				meta = table.ColumnMeta{Name: op.Ref.Name, TypeID: f.TypeID, IsNullable: !f.NotNull}
				found = true
				break
			}
		}
		if !found {
			return
		}
	}
	op.colMeta = meta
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
	case token.TokenEq, token.TokenGt, token.TokenGte, token.TokenLt, token.TokenLte:
	default:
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
	case token.TokenEq:
		rowIDs, err = tree.LookupAll(key)
	case token.TokenGt:
		rowIDs, err = tree.LookupRange(key, nil, false, false)
	case token.TokenGte:
		rowIDs, err = tree.LookupRange(key, nil, true, false)
	case token.TokenLt:
		rowIDs, err = tree.LookupRange(nil, key, false, false)
	case token.TokenLte:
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
		row := op.table.Rows[int(rowID)-1]
		tup := &Tuple{RowID: rowID, Values: row}
		val, verr := resolveColumnRef(op.Ref, tup)
		if verr != nil {
			continue
		}
		matched, merr := evalBinary(op.Op, val, op.TargetVal)
		if merr != nil {
			continue
		}
		if b, ok := matched.(bool); ok && b {
			// The tuple is materialized only for candidates that pass
			// verification; rejected candidates allocate nothing.
			op.matching = append(op.matching, tup)
		}
	}
	return true, nil
}

// indexKeyForTarget encodes a query target value for tree lookup. A false
// second return means the tree cannot serve this target (NULL, or a value
// whose type has no encoding for this column) and the caller must fall back
// to the full scan.
func indexKeyForTarget(meta table.ColumnMeta, val any) ([]byte, bool) {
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

// FindMatchingIndex returns the index metadata if the column is indexed.
func FindMatchingIndex(tbl *table.Table, column string) (table.IndexMeta, bool) {
	if tbl == nil {
		return table.IndexMeta{}, false
	}
	for _, idx := range tbl.Indexes {
		if strings.EqualFold(idx.Column, column) {
			return idx, true
		}
	}
	return table.IndexMeta{}, false
}
