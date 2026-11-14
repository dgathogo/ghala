package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// indexJoinRatio is the crossover for choosing an index nested-loop join over a
// hash join: the inner table must be at least this many times larger than the
// estimated outer row count. An index probe costs a few random page reads while a
// hash build costs a clone and an insert per inner row, so probing is worth it
// only when it is done far fewer times than the build.
const indexJoinRatio = 10

// IndexJoinOperator evaluates an equi-join by probing the inner table's index
// once per outer row, so it never materializes the inner relation: an inner table
// of N rows that a hash join would scan and clone is instead touched only at the
// rows the outer side matches. It supports INNER and LEFT joins; a RIGHT or FULL
// join needs the whole inner set and stays on the hash path.
//
// The inner key column must be the leading column of an index on the inner view.
// The operator re-verifies each candidate's key value, because a composite
// leading-component probe and the workspace overlay can both over-return.
//
// The inner view's projection comes from the Inner scan's Project, so a candidate
// decodes only the columns the join condition and its consumers read; the key
// column is always among them, since the condition reads it.
type IndexJoinOperator struct {
	Outer      Operator
	Inner      *TableScanOperator
	InnerTable string
	Side       string
	schema     []string

	view            table.View
	indexName       string
	colMeta         table.ColumnMeta
	outerKeyIdx     int
	innerKeyIdx     int
	compositePrefix bool
	residual        prql.Expr
	params          []any
	// project is the inner view's column projection, wired from the inner scan;
	// nil means decode every column.
	project []bool

	outerWidth int
	innerWidth int

	currentOuter *Tuple
	candidates   []page.RowID
	cursor       int
	matched      bool

	evalBuf  []any
	combined Tuple
	evalCtx  EvalContext
}

// NewIndexJoinOperator creates an IndexJoinOperator over a single outer/inner key
// pair. The inner view must have an index whose leading column is the inner key
// column.
func NewIndexJoinOperator(
	outer Operator,
	inner *TableScanOperator,
	innerTable string,
	outerKeyIdx, innerKeyIdx int,
	residual prql.Expr,
	side string,
	params []any,
) (*IndexJoinOperator, error) {
	if outer == nil || inner == nil || inner.table == nil {
		return nil, errors.New("index join requires both operators over a table")
	}
	normalizedSide := strings.ToLower(side)
	if normalizedSide == "" {
		normalizedSide = "inner"
	}
	switch normalizedSide {
	case "inner", "left":
	default:
		return nil, fmt.Errorf("index join supports inner and left sides, got %q", side)
	}

	outerSchema := outer.Schema()
	innerSchema := inner.table.Schema()
	if outerKeyIdx < 0 || outerKeyIdx >= len(outerSchema) {
		return nil, fmt.Errorf("index join outer key index %d is out of range", outerKeyIdx)
	}
	if innerKeyIdx < 0 || innerKeyIdx >= len(innerSchema) {
		return nil, fmt.Errorf("index join inner key index %d is out of range", innerKeyIdx)
	}
	meta := inner.table.ColumnMeta()
	if innerKeyIdx >= len(meta) {
		return nil, fmt.Errorf("index join inner key index %d has no column metadata", innerKeyIdx)
	}
	idxMeta, found := FindMatchingIndex(inner.table, innerSchema[innerKeyIdx])
	if !found {
		return nil, fmt.Errorf("index join has no index on inner column %q", innerSchema[innerKeyIdx])
	}

	combined := make([]string, 0, len(outerSchema)+len(innerSchema))
	combined = append(combined, outerSchema...)
	for _, col := range innerSchema {
		if strings.Contains(col, ".") {
			combined = append(combined, col)
		} else {
			combined = append(combined, innerTable+"."+col)
		}
	}

	return &IndexJoinOperator{
		Outer:           outer,
		Inner:           inner,
		InnerTable:      innerTable,
		Side:            normalizedSide,
		schema:          combined,
		view:            inner.table,
		indexName:       idxMeta.Name,
		colMeta:         meta[innerKeyIdx],
		outerKeyIdx:     outerKeyIdx,
		innerKeyIdx:     innerKeyIdx,
		compositePrefix: len(idxMeta.Columns) > 1,
		residual:        residual,
		params:          params,
		project:         inner.Project,
		outerWidth:      len(outerSchema),
		innerWidth:      len(innerSchema),
	}, nil
}

func (op *IndexJoinOperator) Init(ctx context.Context) error {
	if err := op.Outer.Init(ctx); err != nil {
		return err
	}
	op.evalCtx = EvalContext{Params: op.params}
	op.currentOuter = nil
	op.candidates = op.candidates[:0]
	op.cursor = 0
	op.matched = false
	return nil
}

func (op *IndexJoinOperator) Next(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}

		if op.currentOuter == nil {
			outerTup, err := op.Outer.Next(ctx)
			if errors.Is(err, io.EOF) {
				return nil, io.EOF
			}
			if err != nil {
				return nil, err
			}
			op.currentOuter = outerTup.Clone()
			op.matched = false
			op.cursor = 0
			if err := op.probe(ctx); err != nil {
				return nil, err
			}
		}

		for op.cursor < len(op.candidates) {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			rowID := op.candidates[op.cursor]
			op.cursor++

			values, err := op.view.RowAtProjected(rowID, op.project)
			if err != nil {
				continue // stale entry; the tree and heap are kept in sync by DML
			}
			// The index can over-return: a composite leading-component probe
			// widens the range, and a staged overlay row's key may have moved.
			if !valuesEqual(values[op.innerKeyIdx], op.currentOuter.Values[op.outerKeyIdx]) {
				continue
			}

			combined := op.combine(op.currentOuter, &Tuple{RowID: rowID, Values: values})
			if op.residual != nil {
				op.evalCtx.Tuple = combined
				res, err := Eval(op.residual, &op.evalCtx)
				if err != nil {
					return nil, err
				}
				if b, isBool := res.(bool); !isBool || !b {
					continue
				}
			}
			op.matched = true
			return snapshot(combined), nil
		}

		// No (further) inner match for this outer tuple.
		if op.Side == "left" && !op.matched {
			combined := op.combine(op.currentOuter, nil)
			op.currentOuter = nil
			return snapshot(combined), nil
		}
		op.currentOuter = nil
	}
}

// probe resolves the candidate RowIDs for the current outer row's key through the
// inner index. A NULL key or an unencodable value yields no candidates.
func (op *IndexJoinOperator) probe(ctx context.Context) error {
	op.candidates = op.candidates[:0]
	val := op.currentOuter.Values[op.outerKeyIdx]
	if isNullValue(val) {
		return nil
	}
	key, ok := indexKeyForTarget(op.colMeta, val)
	if !ok {
		return nil
	}
	tree := op.view.IndexTree(op.indexName)
	if tree == nil {
		return nil
	}
	low, high, highIncl := op.probeBounds(key)
	rowIDs, err := tree.LookupRange(low, high, true, highIncl)
	if err != nil {
		return err
	}
	rowIDs, err = mergeStagedCandidates(op.view, op.indexName, low, high, true, highIncl, rowIDs)
	if err != nil {
		return err
	}
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.candidates = rowIDs
	return nil
}

// probeBounds returns the encoded-key range an equality probe on the inner key
// selects. The lower bound is always inclusive; the upper bound is inclusive for
// an exact key on a single-column index and exclusive for a leading-component
// prefix on a composite index.
func (op *IndexJoinOperator) probeBounds(key []byte) (low, high []byte, highIncl bool) {
	if op.compositePrefix {
		lo, hi := index.CompositePrefixBounds(key)
		return lo, hi, false
	}
	return key, key, true
}

// combine builds one output row into the reusable buffer: the outer values
// followed by the inner values, with NULLs for a missing inner side. The result
// must be snapshotted before it is handed to a caller.
func (op *IndexJoinOperator) combine(outer, inner *Tuple) *Tuple {
	return combineJoinRows(&op.evalBuf, &op.combined, outer, inner, op.outerWidth, op.innerWidth)
}

func (op *IndexJoinOperator) Close() error {
	op.currentOuter = nil
	op.candidates = nil
	op.evalBuf = nil
	op.combined = Tuple{}
	return op.Outer.Close()
}

func (op *IndexJoinOperator) Schema() []string {
	return op.schema
}

// indexJoinCandidate reports whether an index nested-loop join applies and is
// expected to beat a hash join: a single cross-side equality, an inner plain scan
// whose key column is the leading column of an index, an inner or left side, and
// an outer row estimate small enough that one index probe per outer row costs
// less than building a hash table over the inner relation. It returns the inner
// scan and the key's index within it.
func indexJoinCandidate(
	outer, inner Operator,
	keys []joinKey,
	side string,
) (innerScan *TableScanOperator, keyIdx int, ok bool) {
	if len(keys) != 1 {
		return nil, 0, false
	}
	switch strings.ToLower(side) {
	case "", "inner", "left":
	default:
		return nil, 0, false
	}
	scan, isScan := inner.(*TableScanOperator)
	if !isScan || scan.table == nil {
		return nil, 0, false
	}
	keyIdx = keys[0].innerIdx
	schema := scan.table.Schema()
	if keyIdx < 0 || keyIdx >= len(schema) {
		return nil, 0, false
	}
	if _, found := FindMatchingIndex(scan.table, schema[keyIdx]); !found {
		return nil, 0, false
	}
	outerRows, bounded := estimateRows(outer)
	if !bounded || outerRows*indexJoinRatio > scan.table.RowCount() {
		return nil, 0, false
	}
	return scan, keyIdx, true
}
