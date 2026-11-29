package exec

import (
	"context"
	"errors"
	"io"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// IndexOrderScanOperator scans a table's rows in ascending or descending B+Tree
// key order, optionally bounded by Limit (or bounded with boundary ties when a
// downstream SortOperator must break ties on unindexed trailing columns).
type IndexOrderScanOperator struct {
	TableName           string
	IndexName           string
	Desc                bool
	Limit               int64
	WithTies            bool
	PrefixCols          int
	TotalIndexCols      int
	SortFields          []prql.SortField
	Params              []any
	Project             []bool
	Sessions            *table.SessionSet
	BorrowOverflowJSONB bool
	RawFilter           *encoding.RawFilterSpec
	FilterPred          prql.Expr
	Streaming           bool
	HasParamLimit       bool

	table             table.View
	bound             table.View
	covered           keyCoveredPlan
	entries           []index.KeyEntry
	rowIDs            []page.RowID
	cursor            int
	ordCur            index.OrderedCursor
	streamingActive   bool
	emitted           int64
	compiledIn        *compiledInPredicate
	filterCtx         EvalContext
	decodeBuf         []any
	overflowBuf       []byte
	tuple             Tuple
	fallbackOp        Operator
	probes            int64
	candidatesDecoded int64
}

func (op *IndexOrderScanOperator) session() table.View {
	if op.Sessions != nil {
		return op.Sessions.Bind(op.table)
	}
	return op.table
}

func (op *IndexOrderScanOperator) reset() {
	op.cursor = 0
	op.rowIDs = op.rowIDs[:0]
	op.entries = op.entries[:0]
	op.ordCur = index.OrderedCursor{}
	op.streamingActive = false
	op.emitted = 0
	op.compiledIn = nil
	op.probes = 0
	op.candidatesDecoded = 0
	op.covered.reset()
	if op.fallbackOp != nil {
		_ = op.fallbackOp.Close()
		op.fallbackOp = nil
	}
}

// Init prepares ordered index traversal or falls back cleanly to a heap scan
// (plus SortOperator when the planner omitted Sort) for staged transactions or
// unloaded index trees.
func (op *IndexOrderScanOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.reset()
	if op.table == nil || op.Limit == 0 {
		return nil
	}
	op.bound = op.session()
	_, isOverlay := op.table.(table.IndexOverlay)
	tree := op.table.IndexTree(op.IndexName)
	if isOverlay || tree == nil {
		scan := NewTableScanOperator(op.TableName, op.table)
		scan.Project = op.Project
		scan.RawFilter = op.RawFilter
		scan.Sessions = op.Sessions
		var child Operator = scan
		if op.FilterPred != nil {
			child = NewFilterOperator(child, op.FilterPred, op.Params)
		}
		op.fallbackOp = child
		if !op.WithTies && len(op.SortFields) > 0 {
			so := NewSortOperator(child, op.SortFields)
			so.Params = op.Params
			if op.Limit > 0 {
				so.HasTopN = true
				so.TopN = op.Limit
			}
			op.fallbackOp = so
		}
		return op.fallbackOp.Init(ctx)
	}

	limit := -1
	if op.Limit > 0 {
		limit = int(op.Limit)
	}
	op.probes++

	if op.WithTies {
		ids, err := tree.LookupOrderedWithTiesInto(
			op.rowIDs[:0], op.Desc, limit, op.PrefixCols, op.TotalIndexCols,
		)
		if err != nil {
			return err
		}
		op.rowIDs = ids
		return nil
	}

	if op.Streaming || op.FilterPred != nil || op.RawFilter != nil {
		op.streamingActive = true
		op.ordCur = tree.NewOrderedCursor(op.Desc)
		op.filterCtx.Params = op.Params
		if op.FilterPred != nil {
			op.compiledIn = compileInPredicate(op.FilterPred, op.Params)
		}
		return nil
	}

	if idxMeta, ok := findIndex(op.table, op.IndexName); ok {
		op.covered.resolve(op.table, idxMeta, op.Project)
	}
	if op.covered.active {
		entries, err := tree.LookupOrderedEntriesInto(op.entries[:0], op.Desc, limit)
		if err != nil {
			return err
		}
		op.entries = entries
		return nil
	}

	ids, err := tree.LookupOrderedInto(op.rowIDs[:0], op.Desc, limit)
	if err != nil {
		return err
	}
	op.rowIDs = ids
	return nil
}

// Next emits the next tuple in index order.
func (op *IndexOrderScanOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.fallbackOp != nil {
		return op.fallbackOp.Next(ctx)
	}
	if op.streamingActive {
		return op.nextStreaming(ctx)
	}
	if op.covered.active {
		if op.cursor >= len(op.entries) {
			return nil, io.EOF
		}
		e := op.entries[op.cursor]
		op.cursor++
		vals, err := op.covered.decode(e.Key)
		if err != nil {
			return nil, err
		}
		op.tuple.RowID = e.RowID
		op.tuple.Values = vals
		return &op.tuple, nil
	}
	for op.cursor < len(op.rowIDs) {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		rowID := op.rowIDs[op.cursor]
		op.cursor++
		var row []any
		var overBuf []byte
		var err error
		if op.BorrowOverflowJSONB {
			row, overBuf, err = table.RowAtProjectedIntoBufBorrowedJSONB(
				op.bound, op.decodeBuf, op.overflowBuf, rowID, op.Project,
			)
		} else {
			row, overBuf, err = table.RowAtProjectedIntoBuf(
				op.bound, op.decodeBuf, op.overflowBuf, rowID, op.Project,
			)
		}
		op.overflowBuf = overBuf
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) || errors.Is(err, page.ErrInvalidSlotIndex) {
				continue
			}
			return nil, err
		}
		op.decodeBuf = row
		op.candidatesDecoded++
		op.tuple.RowID = rowID
		op.tuple.Values = row
		return &op.tuple, nil
	}
	return nil, io.EOF
}

func (op *IndexOrderScanOperator) nextStreaming(ctx context.Context) (*Tuple, error) {
	for {
		if op.Limit > 0 && op.emitted >= op.Limit {
			return nil, io.EOF
		}
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		rowID, ok, err := op.ordCur.Next()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, io.EOF
		}
		var (
			row     []any
			matched bool
			overBuf []byte
		)
		if op.RawFilter != nil {
			row, matched, overBuf, err = table.RowAtProjectedFilteredIntoBuf(
				op.bound, op.decodeBuf, op.overflowBuf, rowID, op.Project, op.RawFilter,
			)
		} else {
			if op.BorrowOverflowJSONB {
				row, overBuf, err = table.RowAtProjectedIntoBufBorrowedJSONB(
					op.bound, op.decodeBuf, op.overflowBuf, rowID, op.Project,
				)
			} else {
				row, overBuf, err = table.RowAtProjectedIntoBuf(
					op.bound, op.decodeBuf, op.overflowBuf, rowID, op.Project,
				)
			}
			matched = err == nil
		}
		op.overflowBuf = overBuf
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) || errors.Is(err, page.ErrInvalidSlotIndex) {
				continue
			}
			return nil, err
		}
		if !matched {
			continue
		}
		op.decodeBuf = row
		op.candidatesDecoded++
		if op.FilterPred != nil {
			keep, ferr := op.evalStreamingFilter(rowID, row)
			if ferr != nil {
				return nil, ferr
			}
			if !keep {
				continue
			}
		}
		op.emitted++
		op.tuple.RowID = rowID
		op.tuple.Values = row
		return &op.tuple, nil
	}
}

func (op *IndexOrderScanOperator) evalStreamingFilter(rowID page.RowID, row []any) (bool, error) {
	op.tuple.RowID = rowID
	op.tuple.Values = row
	if op.compiledIn != nil {
		if matched, handled := op.compiledIn.match(&op.tuple); handled {
			return matched, nil
		}
	}
	op.filterCtx.Tuple = &op.tuple
	val, err := Eval(op.FilterPred, &op.filterCtx)
	if err != nil {
		return false, err
	}
	b, ok := val.(bool)
	return ok && b, nil
}

// Close releases scan buffers and any fallback operator.
func (op *IndexOrderScanOperator) Close() error {
	op.reset()
	op.rowIDs = nil
	op.decodeBuf = nil
	op.overflowBuf = retainByteBuf(op.overflowBuf)
	op.covered.release()
	op.bound = nil
	return nil
}

// Schema returns the scanned table's schema.
func (op *IndexOrderScanOperator) Schema() []string {
	if op.table == nil {
		return nil
	}
	return op.table.Schema()
}
