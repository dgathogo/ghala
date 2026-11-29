package exec

import (
	"context"
	"io"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// IndexDistinctOperator computes `group {col} (take 1)` over a single non-null,
// indexed column directly from the index's leaf pages via LookupDistinctKeys
// without scanning or decoding heap rows. When an IndexOverlay or unloaded tree
// is active at Init, it falls back cleanly to GroupTakeOperator over TableScan.
type IndexDistinctOperator struct {
	TableName  string
	IndexName  string
	KeyName    string
	Keys       []prql.Assignment
	Params     []any
	Sessions   *table.SessionSet
	Desc       bool
	ElidedSort bool
	SortFields []prql.SortField

	table     table.View
	keyMeta   index.KeyMeta
	keyColIdx int
	project   []bool
	vals      []any
	rowBuf    []any
	tuple     Tuple
	cursor    int
	fallback  Operator
	probes    int64
}

func matchIndexDistinct(
	currentOp Operator,
	keys []prql.Assignment,
	limit, offset int64,
	params []any,
) (*IndexDistinctOperator, bool) {
	ts, ok := currentOp.(*TableScanOperator)
	if !ok || ts.table == nil || len(keys) != 1 || limit != 1 || offset != 0 {
		return nil, false
	}
	ref, ok := keys[0].Value.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 {
		return nil, false
	}
	schema := ts.table.Schema()
	metas := ts.table.ColumnMeta()
	if ref.Index < 0 || ref.Index >= len(schema) || ref.Index >= len(metas) {
		return nil, false
	}
	// Require single-column projection matching only ref.Index so downstream
	// operators read no other columns that the index entry cannot supply.
	if len(ts.Project) != len(schema) {
		return nil, false
	}
	for i, used := range ts.Project {
		if used != (i == ref.Index) {
			return nil, false
		}
	}
	idxMeta, found := singleColumnIndex(ts.table, schema[ref.Index])
	if !found || ts.table.IndexTree(idxMeta.Name) == nil {
		return nil, false
	}
	if metas[ref.Index].IsNullable ||
		!indexOrderSafeType(metas[ref.Index].TypeID) ||
		!keyCoveredValueSafeType(metas[ref.Index].TypeID) {
		return nil, false
	}
	return &IndexDistinctOperator{
		TableName: ts.TableName,
		IndexName: idxMeta.Name,
		KeyName:   keys[0].Name,
		Keys:      keys,
		Params:    params,
		table:     ts.table,
		keyMeta:   metas[ref.Index].KeyMeta(),
		keyColIdx: ref.Index,
		project:   ts.Project,
	}, true
}

func (op *IndexDistinctOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.cursor = 0
	clear(op.vals)
	op.vals = op.vals[:0]
	op.probes = 0
	if op.fallback != nil {
		_ = op.fallback.Close()
		op.fallback = nil
	}
	if op.table == nil {
		return nil
	}
	view := op.table
	if op.Sessions != nil {
		view = op.Sessions.Bind(op.table)
	}
	_, isOverlay := op.table.(table.IndexOverlay)
	if !isOverlay {
		_, isOverlay = view.(table.IndexOverlay)
	}
	tree := view.IndexTree(op.IndexName)
	if isOverlay || tree == nil {
		scan := NewTableScanOperator(op.TableName, op.table)
		scan.Sessions = op.Sessions
		scan.Project = op.project
		gt := Operator(NewGroupTakeOperator(scan, op.Keys, 1, 0, op.Params))
		if op.ElidedSort && len(op.SortFields) > 0 {
			so := NewSortOperator(gt, op.SortFields)
			so.Params = op.Params
			gt = so
		}
		op.fallback = gt
		return op.fallback.Init(ctx)
	}

	op.probes++
	return tree.LookupDistinctKeys(op.Desc, func(key []byte) error {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		v, err := index.DecodeIndexKey(op.keyMeta, key)
		if err != nil {
			return err
		}
		op.vals = append(op.vals, v)
		return nil
	})
}

func (op *IndexDistinctOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.fallback != nil {
		return op.fallback.Next(ctx)
	}
	if op.cursor >= len(op.vals) {
		return nil, io.EOF
	}
	if len(op.rowBuf) != len(op.table.Schema()) {
		op.rowBuf = make([]any, len(op.table.Schema()))
	}
	op.rowBuf[op.keyColIdx] = op.vals[op.cursor]
	op.cursor++
	op.tuple.RowID = 0
	op.tuple.Values = op.rowBuf
	return &op.tuple, nil
}

func (op *IndexDistinctOperator) Close() error {
	clear(op.vals)
	op.vals = op.vals[:0]
	clear(op.rowBuf)
	op.cursor = 0
	if op.fallback != nil {
		err := op.fallback.Close()
		op.fallback = nil
		return err
	}
	return nil
}

func (op *IndexDistinctOperator) Schema() []string {
	if op.table == nil {
		return nil
	}
	return op.table.Schema()
}

// Counters reports the index probe performed by IndexDistinctOperator.
func (op *IndexDistinctOperator) Counters() OpCounters {
	return OpCounters{IndexProbes: op.probes}
}
