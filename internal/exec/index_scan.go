package exec

import (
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
