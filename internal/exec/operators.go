package exec

import (
	"context"
	"errors"
	"io"
	"slices"
	"sort"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// TableScanOperator sequentially scans rows from a table. Physical tables are
// scanned through their heap chain in the buffer pool; virtual tables iterate
// their in-memory rows. Project, when set, is a projection pushdown: the scan
// decodes only the selected columns and leaves the rest nil.
type TableScanOperator struct {
	TableName string
	Project   []bool
	RawFilter *encoding.RawFilterSpec
	// Sessions, when set, is the query's read-session set: the scan reads through
	// its table's shared read session instead of taking its own per-scan lock, so
	// a self-join's scan and index probe hold one lock between them.
	Sessions *table.SessionSet
	table    table.View
	iter     table.RowIterator
	tuple    Tuple
	batch    Batch
}

// NewTableScanOperator creates a TableScanOperator for the specified table.
func NewTableScanOperator(name string, tbl table.View) *TableScanOperator {
	return &TableScanOperator{
		TableName: name,
		table:     tbl,
	}
}

func (op *TableScanOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	if op.iter != nil {
		_ = op.iter.Close()
		op.iter = nil
	}
	if op.table == nil {
		return nil
	}
	src := op.src()
	var iter table.RowIterator
	var err error
	if op.RawFilter != nil {
		if rfv, ok := src.(table.RawFilterableView); ok {
			iter, err = rfv.ScanProjectedFiltered(op.Project, op.RawFilter)
		} else {
			iter, err = src.ScanProjected(op.Project)
		}
	} else {
		iter, err = src.ScanProjected(op.Project)
	}
	if err != nil {
		return err
	}
	op.iter = iter
	return nil
}

// src returns the view the scan reads: the session-bound view when the query
// carries a read-session set, else the view itself.
func (op *TableScanOperator) src() table.View {
	if op.Sessions != nil {
		return op.Sessions.Bind(op.table)
	}
	return op.table
}

func (op *TableScanOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.iter == nil {
		return nil, io.EOF
	}
	row, err := op.iter.Next()
	if err != nil {
		return nil, err
	}
	// The cursor's row buffer is borrowed; wrap it in the operator's reusable
	// tuple rather than allocating a fresh Tuple per row.
	op.tuple.RowID = row.RowID
	op.tuple.Values = row.Values
	return &op.tuple, nil
}

// BatchesPage reports whether the scan batches a whole page at once. It is false
// when the underlying iterator yields one row per call (a merged workspace view
// or a composite-column table), so a batch consumer can skip the batch path when
// it would only add overhead.
func (op *TableScanOperator) BatchesPage() bool {
	if bi, ok := op.iter.(table.BatchRowIterator); ok {
		return bi.BatchesPage()
	}
	return false
}

// NextBatch returns the scan's next page of rows as a batch. A physical table
// batches a whole heap page; a virtual table yields its remaining rows in one
// batch. An iterator that cannot batch (a transaction's merged view) yields one
// row per batch, so the scan is always a BatchOperator.
func (op *TableScanOperator) NextBatch(ctx context.Context) (*Batch, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.iter == nil {
		return nil, io.EOF
	}
	if bi, ok := op.iter.(table.BatchRowIterator); ok {
		return bi.NextBatch()
	}
	row, err := op.iter.Next()
	if err != nil {
		return nil, err
	}
	op.tuple.RowID = row.RowID
	op.tuple.Values = row.Values
	op.batch.RowIDs = append(op.batch.RowIDs[:0], row.RowID)
	op.batch.Rows = append(op.batch.Rows[:0], row.Values)
	return &op.batch, nil
}

func (op *TableScanOperator) Close() error {
	if op.iter != nil {
		err := op.iter.Close()
		op.iter = nil
		return err
	}
	return nil
}

func (op *TableScanOperator) Schema() []string {
	if op.table == nil {
		return nil
	}
	return op.table.Schema()
}

// FilterOperator filters child tuples using a resolved boolean expression.
type FilterOperator struct {
	Child      Operator
	Predicate  prql.Expr
	Params     []any
	evalCtx    EvalContext
	compiledIn *compiledInPredicate
}

// NewFilterOperator creates a FilterOperator wrapping child.
func NewFilterOperator(child Operator, pred prql.Expr, params []any) *FilterOperator {
	return &FilterOperator{
		Child:     child,
		Predicate: pred,
		Params:    params,
	}
}

func (op *FilterOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.evalCtx = EvalContext{Params: op.Params}
	op.compiledIn = compileInPredicate(op.Predicate, op.Params)
	return op.Child.Init(ctx)
}

func (op *FilterOperator) Next(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		tuple, err := op.Child.Next(ctx)
		if err != nil {
			return nil, err
		}

		if op.compiledIn != nil {
			if matched, handled := op.compiledIn.match(tuple); handled {
				if matched {
					return tuple, nil
				}
				continue
			}
		}

		op.evalCtx.Tuple = tuple
		res, err := Eval(op.Predicate, &op.evalCtx)
		if err != nil {
			return nil, err
		}

		if b, ok := res.(bool); ok && b {
			return tuple, nil
		}
	}
}

func (op *FilterOperator) Close() error {
	return op.Child.Close()
}

func (op *FilterOperator) Schema() []string {
	return op.Child.Schema()
}

// ProjectOperator projects or derives output columns from child tuples.
// ProjectOperator projects child tuples into a new schema via expressions.
type ProjectOperator struct {
	Child        Operator
	Projections  []prql.Expr
	schema       []string
	Params       []any
	evalCtx      EvalContext
	projPlans    []projColPlan
	outValues    []any
	outTuple     Tuple
	batchChild   BatchOperator
	batchValSlab []any
	outBatch     Batch
}

// NewProjectOperator creates a ProjectOperator wrapping child.
func NewProjectOperator(
	child Operator,
	exprs []prql.Expr,
	schema []string,
	params []any,
) *ProjectOperator {
	return &ProjectOperator{
		Child:       child,
		Projections: exprs,
		schema:      schema,
		Params:      params,
	}
}

func (op *ProjectOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.evalCtx = EvalContext{Params: op.Params}
	op.projPlans = compileProjectionsInto(op.projPlans, op.Projections, op.Params)
	op.batchChild = AsBatch(op.Child)
	return op.Child.Init(ctx)
}

func (op *ProjectOperator) BatchesPage() bool {
	return BatchesPage(op.Child)
}

func (op *ProjectOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	tuple, err := op.Child.Next(ctx)
	if err != nil {
		return nil, err
	}

	if cap(op.outValues) < len(op.Projections) {
		op.outValues = make([]any, len(op.Projections))
	}
	outValues := op.outValues[:len(op.Projections)]
	if err := op.evalRowProjected(tuple.RowID, tuple.Values, outValues, tuple); err != nil {
		return nil, err
	}

	op.outTuple.RowID = tuple.RowID
	op.outTuple.Values = outValues
	return &op.outTuple, nil
}

func (op *ProjectOperator) NextBatch(ctx context.Context) (*Batch, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.batchChild == nil {
		op.batchChild = AsBatch(op.Child)
	}
	inBatch, err := op.batchChild.NextBatch(ctx)
	if err != nil {
		return nil, err
	}
	nrows := len(inBatch.Rows)
	ncols := len(op.Projections)
	if cap(op.outBatch.Rows) < nrows {
		op.outBatch.Rows = make([][]any, nrows)
	}
	op.outBatch.Rows = op.outBatch.Rows[:nrows]
	op.outBatch.RowIDs = inBatch.RowIDs

	need := nrows * ncols
	if cap(op.batchValSlab) < need {
		op.batchValSlab = make([]any, need)
	}
	slab := op.batchValSlab[:need]
	var fallbackTuple Tuple
	for r := range nrows {
		off := r * ncols
		dstRow := slab[off : off+ncols : off+ncols]
		fallbackTuple.Values = nil
		var rid page.RowID
		if r < len(inBatch.RowIDs) {
			rid = inBatch.RowIDs[r]
		}
		if err := op.evalRowProjected(rid, inBatch.Rows[r], dstRow, &fallbackTuple); err != nil {
			return nil, err
		}
		op.outBatch.Rows[r] = dstRow
	}
	return &op.outBatch, nil
}

func (op *ProjectOperator) Close() error {
	op.batchChild = nil
	op.outBatch = Batch{}
	return op.Child.Close()
}

func (op *ProjectOperator) Schema() []string {
	return op.schema
}

// SortOperator sorts child tuples based on one or more ordering criteria.
// When HasTopN is true, Init keeps only the TopN leading rows via a bounded
// max-heap instead of materializing and sorting the entire input.
type SortOperator struct {
	Child    Operator
	Fields   []prql.SortField
	Params   []any
	MaxRows  int
	HasTopN  bool
	TopN     int64
	tuples   []*Tuple
	cursor   int
	outBatch Batch
}

type sortHeapItem struct {
	tuple *Tuple
	keys  []any
	seq   int
}

// compareSortItems orders a before b (< 0) using Fields, breaking exact key
// ties by arrival sequence so bounded Top-N matches sort.SliceStable.
func compareSortItems(a, b sortHeapItem, fields []prql.SortField) int {
	for fIdx, sf := range fields {
		cmp := CompareValues(a.keys[fIdx], b.keys[fIdx])
		if cmp == 0 {
			continue
		}
		if sf.Desc {
			return -cmp
		}
		return cmp
	}
	if a.seq < b.seq {
		return -1
	}
	if a.seq > b.seq {
		return 1
	}
	return 0
}

func siftUpMax(h []sortHeapItem, i int, fields []prql.SortField) {
	for i > 0 {
		p := (i - 1) / 2
		if compareSortItems(h[i], h[p], fields) <= 0 {
			break
		}
		h[i], h[p] = h[p], h[i]
		i = p
	}
}

func siftDownMax(h []sortHeapItem, i int, fields []prql.SortField) {
	n := len(h)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		worst := left
		if right := left + 1; right < n && compareSortItems(h[right], h[left], fields) > 0 {
			worst = right
		}
		if compareSortItems(h[i], h[worst], fields) >= 0 {
			break
		}
		h[i], h[worst] = h[worst], h[i]
		i = worst
	}
}

func (op *SortOperator) initTopN(ctx context.Context) error {
	topN := int(op.TopN)
	if topN <= 0 {
		return nil
	}
	nf := len(op.Fields)
	evalCtx := &EvalContext{Params: op.Params}
	heapItems := make([]sortHeapItem, 0, min(topN, 64))
	candKeys := make([]any, nf)

	seq := 0
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		tuple, err := op.Child.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		evalCtx.Tuple = tuple
		for fIdx, sf := range op.Fields {
			val, err := Eval(sf.Expr, evalCtx)
			if err != nil {
				return err
			}
			candKeys[fIdx] = val
		}
		if len(heapItems) < topN {
			keysCopy := make([]any, nf)
			copy(keysCopy, candKeys)
			heapItems = append(heapItems, sortHeapItem{
				tuple: tuple.Clone(),
				keys:  keysCopy,
				seq:   seq,
			})
			siftUpMax(heapItems, len(heapItems)-1, op.Fields)
		} else {
			cand := sortHeapItem{keys: candKeys, seq: seq}
			if compareSortItems(cand, heapItems[0], op.Fields) < 0 {
				copy(heapItems[0].keys, candKeys)
				heapItems[0].tuple = tuple.Clone()
				heapItems[0].seq = seq
				siftDownMax(heapItems, 0, op.Fields)
			}
		}
		seq++
	}

	sort.Slice(heapItems, func(i, j int) bool {
		return compareSortItems(heapItems[i], heapItems[j], op.Fields) < 0
	})
	op.tuples = make([]*Tuple, len(heapItems))
	for i := range heapItems {
		op.tuples[i] = heapItems[i].tuple
	}
	return nil
}

// NewSortOperator creates a SortOperator wrapping child.
func NewSortOperator(child Operator, fields []prql.SortField) *SortOperator {
	return &SortOperator{
		Child:  child,
		Fields: fields,
	}
}

func (op *SortOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	if err := op.Child.Init(ctx); err != nil {
		return err
	}
	op.tuples = op.tuples[:0]
	op.cursor = 0

	if op.HasTopN {
		return op.initTopN(ctx)
	}

	limit := op.MaxRows
	if limit <= 0 {
		limit = DefaultOperatorRowLimit
	}

	const sortSlabRows = 256
	var (
		tupleSlab []Tuple
		valSlab   []any
		slabPos   int
		slabCols  int
	)
	appendRowToSlab := func(rowID page.RowID, srcVals []any) error {
		if len(op.tuples) >= limit {
			return ErrOperatorMemoryLimit
		}
		ncols := len(srcVals)
		if ncols == 0 {
			op.tuples = append(op.tuples, &Tuple{RowID: rowID, Values: []any{}})
			return nil
		}
		if tupleSlab == nil || slabPos == len(tupleSlab) || slabCols != ncols {
			tupleSlab = make([]Tuple, sortSlabRows)
			valSlab = make([]any, sortSlabRows*ncols)
			slabPos = 0
			slabCols = ncols
		}
		off := slabPos * ncols
		vals := valSlab[off : off+ncols : off+ncols]
		copy(vals, srcVals)
		cloned := &tupleSlab[slabPos]
		cloned.RowID = rowID
		cloned.Values = vals
		slabPos++
		op.tuples = append(op.tuples, cloned)
		return nil
	}
	if BatchesPage(op.Child) {
		bo := op.Child.(BatchOperator)
		for {
			if err := CheckContext(ctx); err != nil {
				return err
			}
			b, err := bo.NextBatch(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			for i, row := range b.Rows {
				var rid page.RowID
				if i < len(b.RowIDs) {
					rid = b.RowIDs[i]
				}
				if aerr := appendRowToSlab(rid, row); aerr != nil {
					return aerr
				}
			}
		}
	} else {
		for {
			if err := CheckContext(ctx); err != nil {
				return err
			}
			tuple, err := op.Child.Next(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if aerr := appendRowToSlab(tuple.RowID, tuple.Values); aerr != nil {
				return aerr
			}
		}
	}

	if len(op.tuples) == 0 {
		return nil
	}

	// Schwartzian transform: evaluate sort expressions once per tuple (O(N) evals
	// instead of O(N log N)), extracting direct column references without
	// invoking Eval. Single- and two-key sorts store keys inline on sortedItem.
	nf := len(op.Fields)
	colIdx := make([]int, nf)
	allDirect := true
	for fIdx, sf := range op.Fields {
		if ref, ok := sf.Expr.(*prql.ColumnRef); ok && len(ref.Path) == 0 && ref.Index >= 0 {
			colIdx[fIdx] = ref.Index
		} else {
			colIdx[fIdx] = -1
			allDirect = false
		}
	}

	if allDirect {
		if done, serr := tryTypedSort(ctx, op.tuples, op.Fields, colIdx); serr != nil {
			return serr
		} else if done {
			return nil
		}
	}

	type sortedItem struct {
		tuple *Tuple
		k0    any
		k1    any
		extra []any
	}

	var extraKeys []any
	if nf > 2 {
		extraKeys = make([]any, len(op.tuples)*(nf-2))
	}
	var evalCtx *EvalContext
	if !allDirect {
		evalCtx = &EvalContext{Params: op.Params}
	}
	items := make([]sortedItem, len(op.tuples))
	for idx, tup := range op.tuples {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		if evalCtx != nil {
			evalCtx.Tuple = tup
		}
		item := sortedItem{tuple: tup}
		for fIdx, sf := range op.Fields {
			var val any
			var err error
			if ci := colIdx[fIdx]; ci >= 0 && ci < len(tup.Values) {
				val = tup.Values[ci]
			} else {
				val, err = Eval(sf.Expr, evalCtx)
				if err != nil {
					return err
				}
			}
			switch fIdx {
			case 0:
				item.k0 = val
			case 1:
				item.k1 = val
			default:
				if fIdx == 2 {
					base := idx * (nf - 2)
					item.extra = extraKeys[base : base+nf-2]
				}
				item.extra[fIdx-2] = val
			}
		}
		items[idx] = item
	}

	switch nf {
	case 0:
	case 1:
		desc0 := op.Fields[0].Desc
		slices.SortStableFunc(items, func(a, b sortedItem) int {
			c := CompareValues(a.k0, b.k0)
			if desc0 {
				return -c
			}
			return c
		})
	case 2:
		desc0, desc1 := op.Fields[0].Desc, op.Fields[1].Desc
		slices.SortStableFunc(items, func(a, b sortedItem) int {
			if c := CompareValues(a.k0, b.k0); c != 0 {
				if desc0 {
					return -c
				}
				return c
			}
			c := CompareValues(a.k1, b.k1)
			if desc1 {
				return -c
			}
			return c
		})
	default:
		slices.SortStableFunc(items, func(a, b sortedItem) int {
			for fIdx, sf := range op.Fields {
				var av, bv any
				switch fIdx {
				case 0:
					av, bv = a.k0, b.k0
				case 1:
					av, bv = a.k1, b.k1
				default:
					av, bv = a.extra[fIdx-2], b.extra[fIdx-2]
				}
				c := CompareValues(av, bv)
				if c == 0 {
					continue
				}
				if sf.Desc {
					return -c
				}
				return c
			}
			return 0
		})
	}

	for idx := range items {
		op.tuples[idx] = items[idx].tuple
	}

	return nil
}

func (op *SortOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.cursor >= len(op.tuples) {
		return nil, io.EOF
	}
	t := op.tuples[op.cursor]
	op.cursor++
	return t, nil
}

func (op *SortOperator) BatchesPage() bool {
	return true
}

func (op *SortOperator) NextBatch(ctx context.Context) (*Batch, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.cursor >= len(op.tuples) {
		return nil, io.EOF
	}
	const sortBatchSize = 64
	end := min(op.cursor+sortBatchSize, len(op.tuples))
	n := end - op.cursor
	if cap(op.outBatch.RowIDs) < n {
		op.outBatch.RowIDs = make([]page.RowID, n)
		op.outBatch.Rows = make([][]any, n)
	}
	op.outBatch.RowIDs = op.outBatch.RowIDs[:n]
	op.outBatch.Rows = op.outBatch.Rows[:n]
	for i := range n {
		t := op.tuples[op.cursor+i]
		op.outBatch.RowIDs[i] = t.RowID
		op.outBatch.Rows[i] = t.Values
	}
	op.cursor = end
	return &op.outBatch, nil
}

func (op *SortOperator) Close() error {
	op.tuples = nil
	op.outBatch = Batch{}
	return op.Child.Close()
}

func (op *SortOperator) Schema() []string {
	return op.Child.Schema()
}

// LimitOperator limits the number of tuples produced and skips an offset.
type LimitOperator struct {
	Child       Operator
	Limit       int64
	Offset      int64
	ParamBounds bool
	count       int64
	skipped     int64
	batchChild  BatchOperator
	outBatch    Batch
}

// NewLimitOperator creates a LimitOperator wrapping child.
func NewLimitOperator(child Operator, limit, offset int64) *LimitOperator {
	return &LimitOperator{
		Child:  child,
		Limit:  limit,
		Offset: offset,
	}
}

func (op *LimitOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.count = 0
	op.skipped = 0
	op.batchChild = AsBatch(op.Child)
	return op.Child.Init(ctx)
}

func (op *LimitOperator) BatchesPage() bool {
	return BatchesPage(op.Child)
}

func (op *LimitOperator) Next(ctx context.Context) (*Tuple, error) {
	for op.skipped < op.Offset {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		_, err := op.Child.Next(ctx)
		if err != nil {
			return nil, err
		}
		op.skipped++
	}

	if err := CheckContext(ctx); err != nil {
		return nil, err
	}

	if op.Limit >= 0 && op.count >= op.Limit {
		return nil, io.EOF
	}

	tuple, err := op.Child.Next(ctx)
	if err != nil {
		return nil, err
	}
	op.count++
	return tuple, nil
}

func (op *LimitOperator) NextBatch(ctx context.Context) (*Batch, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.Limit >= 0 && op.count >= op.Limit {
		return nil, io.EOF
	}
	if op.batchChild == nil {
		op.batchChild = AsBatch(op.Child)
	}
	for {
		b, err := op.batchChild.NextBatch(ctx)
		if err != nil {
			return nil, err
		}
		nrows := len(b.Rows)
		if nrows == 0 {
			continue
		}
		start := 0
		if op.skipped < op.Offset {
			needSkip := op.Offset - op.skipped
			if int64(nrows) <= needSkip {
				op.skipped += int64(nrows)
				continue
			}
			start = int(needSkip)
			op.skipped = op.Offset
		}
		end := nrows
		if op.Limit >= 0 {
			rem := op.Limit - op.count
			if rem <= 0 {
				return nil, io.EOF
			}
			if int64(end-start) > rem {
				end = start + int(rem)
			}
		}
		op.count += int64(end - start)
		if start == 0 && end == nrows {
			return b, nil
		}
		op.outBatch.Rows = b.Rows[start:end]
		if len(b.RowIDs) >= end {
			op.outBatch.RowIDs = b.RowIDs[start:end]
		} else {
			op.outBatch.RowIDs = nil
		}
		return &op.outBatch, nil
	}
}

func (op *LimitOperator) Close() error {
	op.batchChild = nil
	op.outBatch = Batch{}
	return op.Child.Close()
}

func (op *LimitOperator) Schema() []string {
	return op.Child.Schema()
}
