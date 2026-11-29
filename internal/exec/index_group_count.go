package exec

import (
	"context"
	"io"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

type indexCountGroup struct {
	keyVal any
	count  int64
}

// IndexGroupCountOperator computes `group {col} (aggregate {n = count})` by
// run-length counting adjacent equal keys directly in the column's single-
// column B+Tree without touching heap pages. When a workspace overlay or an
// unloaded index is encountered at Init, it falls back cleanly to
// HashAggregateOperator over a single-column TableScan.
type IndexGroupCountOperator struct {
	TableName   string
	IndexName   string
	KeyName     string
	CountNames  []string
	Keys        []prql.Assignment
	Assignments []prql.Assignment
	Params      []any
	Sessions    *table.SessionSet

	table     table.View
	keyMeta   index.KeyMeta
	keyColIdx int
	groups    []indexCountGroup
	cursor    int
	fallback  *HashAggregateOperator
	probes    int64
}

// matchIndexGroupCount builds an IndexGroupCountOperator when a grouped
// aggregate groups on a single non-null, key-covered-safe indexed column and
// computes pure row counts (`count` or `count this`).
func matchIndexGroupCount(
	currentOp Operator,
	keys []prql.Assignment,
	assigns []prql.Assignment,
	params []any,
) (*IndexGroupCountOperator, bool) {
	ts, ok := currentOp.(*TableScanOperator)
	if !ok || ts.table == nil || len(keys) != 1 || len(assigns) == 0 {
		return nil, false
	}
	ref, ok := keys[0].Value.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 {
		return nil, false
	}
	countNames := make([]string, len(assigns))
	for i, a := range assigns {
		if !isPureRowCountExpr(a.Value) {
			return nil, false
		}
		countNames[i] = a.Name
	}
	schema := ts.table.Schema()
	metas := ts.table.ColumnMeta()
	if ref.Index < 0 || ref.Index >= len(schema) || ref.Index >= len(metas) {
		return nil, false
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
	return &IndexGroupCountOperator{
		TableName:   ts.TableName,
		IndexName:   idxMeta.Name,
		KeyName:     keys[0].Name,
		CountNames:  countNames,
		Keys:        keys,
		Assignments: assigns,
		Params:      params,
		table:       ts.table,
		keyMeta:     metas[ref.Index].KeyMeta(),
		keyColIdx:   ref.Index,
	}, true
}

func (op *IndexGroupCountOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.cursor = 0
	clear(op.groups)
	op.groups = op.groups[:0]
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
	tree := view.IndexTree(op.IndexName)
	if isOverlay || tree == nil {
		scan := NewTableScanOperator(op.TableName, op.table)
		scan.Sessions = op.Sessions
		project := make([]bool, len(op.table.Schema()))
		if op.keyColIdx >= 0 && op.keyColIdx < len(project) {
			project[op.keyColIdx] = true
		}
		scan.Project = project
		ha, err := NewHashAggregateOperator(scan, op.Keys, op.Assignments, op.Params)
		if err != nil {
			return err
		}
		op.fallback = ha
		return op.fallback.Init(ctx)
	}

	op.probes++
	return tree.CountByKey(func(key []byte, count int64) error {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		v, err := index.DecodeIndexKey(op.keyMeta, key)
		if err != nil {
			return err
		}
		op.groups = append(op.groups, indexCountGroup{keyVal: v, count: count})
		return nil
	})
}

func (op *IndexGroupCountOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.fallback != nil {
		return op.fallback.Next(ctx)
	}
	if op.cursor >= len(op.groups) {
		return nil, io.EOF
	}
	g := op.groups[op.cursor]
	op.cursor++
	vals := make([]any, 1+len(op.CountNames))
	vals[0] = g.keyVal
	for i := range op.CountNames {
		vals[1+i] = g.count
	}
	return &Tuple{Values: vals}, nil
}

func (op *IndexGroupCountOperator) Close() error {
	clear(op.groups)
	op.groups = op.groups[:0]
	op.cursor = 0
	if op.fallback != nil {
		err := op.fallback.Close()
		op.fallback = nil
		return err
	}
	return nil
}

func (op *IndexGroupCountOperator) Schema() []string {
	schema := make([]string, 0, 1+len(op.CountNames))
	schema = append(schema, op.KeyName)
	return append(schema, op.CountNames...)
}

// Counters reports the index scan probe performed by IndexGroupCountOperator.
func (op *IndexGroupCountOperator) Counters() OpCounters {
	return OpCounters{IndexProbes: op.probes}
}
