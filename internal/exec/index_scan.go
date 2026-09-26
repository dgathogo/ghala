package exec

import (
	"bytes"
	"context"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
)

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

	// Fast path: equality predicates are resolved through the live index
	// tree. Anything the tree cannot serve (non-equality operators, missing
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

		val, err := ResolveField(tup, op.table.Schema, op.Column)
		if err != nil {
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

// tryTreeLookup resolves an equality predicate through the index tree.
// Returns handled=false when the tree cannot serve the predicate; the caller
// then falls back to the full scan. Candidates proposed by the tree are
// re-verified with the same predicate evaluation the scan applies, so results
// are identical even when key encoding collapses distinct values (decimals
// differing only in scale, timestamps differing only in offset).
func (op *IndexScanOperator) tryTreeLookup(ctx context.Context) (bool, error) {
	if op.Op != prql.TokenEq {
		return false, nil
	}
	tree := op.table.IndexTrees[op.IndexName]
	if tree == nil {
		return false, nil
	}
	meta, ok := op.indexColumnMeta()
	if !ok {
		return false, nil
	}
	key, usable := indexKeyForTarget(meta, op.TargetVal)
	if !usable {
		return false, nil
	}

	for _, rowID := range lookupEqualRows(tree, key) {
		if err := checkContext(ctx); err != nil {
			return true, err
		}
		if rowID == 0 || rowID > page.RowID(len(op.table.Rows)) {
			continue // stale entry; DML maintenance keeps these in sync
		}
		rowIdx := int(rowID) - 1
		tup := &Tuple{
			RowID:  rowID,
			Values: op.table.Rows[rowIdx],
		}
		// ResolveIndexedValue (not ResolveField) verifies: it handles dotted
		// leaf paths into composites, which the plain field resolver cannot.
		val, _, verr := ResolveIndexedValue(op.table, op.table.Rows[rowIdx], op.Column, nil)
		if verr != nil {
			continue
		}
		matched, merr := evalBinary(op.Op, val, op.TargetVal)
		if merr != nil {
			continue
		}
		if b, ok := matched.(bool); ok && b {
			op.matching = append(op.matching, tup)
		}
	}
	return true, nil
}

// indexColumnMeta resolves the column metadata needed to encode the target
// value: direct column or composite leaf. Leaf enum values are unavailable
// here (no catalog reference), so leaf enum targets fall back to the scan.
func (op *IndexScanOperator) indexColumnMeta() (ColumnMeta, bool) {
	if !strings.Contains(op.Column, ".") {
		for i, col := range op.table.Schema {
			if strings.EqualFold(col, op.Column) {
				if i < len(op.table.ColumnMeta) {
					return op.table.ColumnMeta[i], true
				}
				return ColumnMeta{Name: col, IsNullable: true}, true
			}
		}
		return ColumnMeta{}, false
	}

	parts := strings.SplitN(op.Column, ".", 2)
	for i, col := range op.table.Schema {
		if !strings.EqualFold(col, parts[0]) {
			continue
		}
		if i >= len(op.table.ColumnMeta) {
			return ColumnMeta{}, false
		}
		meta := op.table.ColumnMeta[i]
		for _, f := range meta.CompositeFields {
			if strings.EqualFold(f.Name, parts[1]) {
				return ColumnMeta{Name: op.Column, TypeID: f.TypeID, IsNullable: !f.NotNull}, true
			}
		}
	}
	return ColumnMeta{}, false
}

// indexKeyForTarget encodes a query target value for tree lookup. A false
// second return means the tree cannot serve this target (NULL, or a value
// whose type has no encoding for this column) and the caller must fall back
// to the full scan.
func indexKeyForTarget(meta ColumnMeta, val any) ([]byte, bool) {
	key, ok, err := EncodeIndexKey(meta, val)
	if err != nil || !ok {
		return nil, false
	}
	return key, true
}

// lookupEqualRows returns the RowIDs of every entry whose key equals the
// target, via binary search over the sorted leaf entries. A naive LookupLeaf
// would silently drop rows sharing a duplicate key on a non-unique index.
func lookupEqualRows(tree *page.BTreePage, key []byte) []page.RowID {
	n := int(tree.Count())
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		k, _, err := tree.GetLeaf(uint16(mid))
		if err != nil {
			return nil
		}
		if bytes.Compare(k, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	var out []page.RowID
	for i := lo; i < n; i++ {
		k, rid, err := tree.GetLeaf(uint16(i))
		if err != nil || !bytes.Equal(k, key) {
			break
		}
		out = append(out, rid)
	}
	return out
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
