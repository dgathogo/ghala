package exec

import (
	"context"
	"fmt"
	"slices"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

// ---------------------------------------------------------------------------
// TableScan Operator
// ---------------------------------------------------------------------------

type compiledTableScan struct {
	table         *catalog.TableDef
	recSchema     *record.Schema
	projInts      []int
	recProjInts   []int
	rowKeyPos     int
	outSchema     []eval.ColumnType
	prqlCols      []ir.Column
	hasRange      bool
	pkRange       compiledColRange
	reverse       bool
	limitHint     int64
	batchSizeHint int
	explainStr    string
}

func compileTableScanNode(n *plan.PhysicalTableScan) (*compiledTableScan, error) {
	if n.Table == nil || n.Table.RecordSchema() == nil {
		return nil, fmt.Errorf("%w: TableScan missing table or record schema", ErrInvalidArgument)
	}
	recSchema := n.Table.RecordSchema()
	projInts, recProjInts, rowKeyPos, err := splitProjectedCols(n.ProjectedCols, recSchema.NumColumns())
	if err != nil {
		return nil, err
	}
	c := &compiledTableScan{
		table:         n.Table,
		recSchema:     recSchema,
		projInts:      projInts,
		recProjInts:   recProjInts,
		rowKeyPos:     rowKeyPos,
		outSchema:     tableScanColumnTypes(n.Table, n.Columns, n.ProjectedCols),
		prqlCols:      clonePRQLCols(n.Columns),
		reverse:       n.Reverse,
		limitHint:     n.LimitHint,
		batchSizeHint: n.BatchSizeHint,
		explainStr:    n.Explain(),
	}
	if n.RowKeyRange != nil {
		cr, err := compileColumnRange(*n.RowKeyRange)
		if err != nil {
			return nil, err
		}
		c.hasRange = true
		c.pkRange = cr
	}
	return c, nil
}

func (c *compiledTableScan) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledTableScan) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledTableScan) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &tableScanOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
		valBuf: make([]record.Value, len(c.projInts)),
	}, nil
}

type resolvedIntBounds struct {
	empty    bool
	hasLower bool
	lower    int64
	hasUpper bool
	upper    int64
	isExact  bool
}

func resolveEndpointValue(cb compiledBound, ectx *eval.EvalContext) (record.Value, error) {
	if cb.eval != nil {
		return cb.eval.EvalRow(ectx)
	}
	return cb.ep.Value, nil
}

func resolvePKBounds(cr compiledColRange, ectx *eval.EvalContext) (resolvedIntBounds, error) {
	var res resolvedIntBounds
	if cr.colRange.IsExact && cr.lower.ep.IsSet && cr.upper.ep.IsSet &&
		cr.lower.ep.Expr == cr.upper.ep.Expr && cr.lower.ep.Expr != nil {
		v, err := resolveEndpointValue(cr.lower, ectx)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		nb, err := valcmp.NarrowNumericBound(valcmp.OpEq, v)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		if nb.Kind == valcmp.BoundEmpty {
			return resolvedIntBounds{empty: true}, nil
		}
		return resolvedIntBounds{
			hasLower: true,
			lower:    *nb.Lower,
			hasUpper: true,
			upper:    *nb.Upper,
			isExact:  true,
		}, nil
	}

	if cr.lower.ep.IsSet {
		v, err := resolveEndpointValue(cr.lower, ectx)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		op := valcmp.OpGt
		if cr.lower.ep.Inclusive {
			op = valcmp.OpGte
		}
		nb, err := valcmp.NarrowNumericBound(op, v)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			return resolvedIntBounds{empty: true}, nil
		case valcmp.BoundExact, valcmp.BoundRange:
			if nb.Lower != nil {
				res.hasLower = true
				res.lower = *nb.Lower
			}
		}
	}

	if cr.upper.ep.IsSet {
		v, err := resolveEndpointValue(cr.upper, ectx)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		op := valcmp.OpLt
		if cr.upper.ep.Inclusive {
			op = valcmp.OpLte
		}
		nb, err := valcmp.NarrowNumericBound(op, v)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			return resolvedIntBounds{empty: true}, nil
		case valcmp.BoundExact, valcmp.BoundRange:
			if nb.Upper != nil {
				res.hasUpper = true
				res.upper = *nb.Upper
			}
		}
	}

	if res.hasLower && res.hasUpper {
		if res.lower > res.upper {
			return resolvedIntBounds{empty: true}, nil
		}
		res.isExact = res.lower == res.upper
	}
	return res, nil
}

type tableScanOp struct {
	opBase
	tmpl        *compiledTableScan
	reader      countingPageReader
	table       btree.Table
	bounds      resolvedIntBounds
	cur         *btree.TableCursor
	outChunk    *eval.Chunk
	valBuf      []record.Value
	rowScratch  []byte
	remaining   int64
	curBatchCap int
	started     bool
	eof         bool
}

func (o *tableScanOp) initRunState(params eval.Params) error {
	if o.env.pageReader == nil {
		return fmt.Errorf("%w: TableScan requires PageReader", ErrInvalidArgument)
	}
	o.startRun()
	o.copyParamsInPlace(params)
	o.reader = countingPageReader{inner: o.env.pageReader}
	o.table = btree.Table{
		Root:          o.tmpl.table.RootPageID,
		MaxValueBytes: o.env.maxValueBytes,
	}
	return nil
}

func (o *tableScanOp) prepareProbe() error {
	o.started = false
	o.eof = false
	o.remaining = o.tmpl.limitHint
	o.curBatchCap = eval.DefaultBatchSize
	if o.tmpl.batchSizeHint > 0 && o.tmpl.batchSizeHint < eval.DefaultBatchSize {
		o.curBatchCap = o.tmpl.batchSizeHint
	}

	if o.tmpl.hasRange {
		var ectx eval.EvalContext
		bounds, err := resolvePKBounds(o.tmpl.pkRange, o.initEvalContext(&ectx, nil))
		if err != nil {
			return err
		}
		o.bounds = bounds
		if bounds.empty {
			o.eof = true
			return nil
		}
	} else {
		o.bounds = resolvedIntBounds{}
	}

	if o.outChunk == nil {
		initCap := 64
		switch {
		case o.bounds.isExact:
			initCap = 1
		case o.tmpl.limitHint > 0:
			initCap = max(int(min(o.tmpl.limitHint, int64(eval.DefaultBatchSize))), 1)
		case o.tmpl.batchSizeHint > 0:
			initCap = max(min(o.tmpl.batchSizeHint, eval.DefaultBatchSize), 1)
		}
		ch, err := eval.NewChunk(o.outSchema, initCap, o.mem)
		if err != nil {
			return err
		}
		o.outChunk = ch
		o.stats.AllocBytes += ch.EstimatedBytes()
	}
	return nil
}

func (o *tableScanOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.Close(); err != nil {
		return err
	}
	if err := o.initRunState(o.params); err != nil {
		return err
	}
	return o.prepareProbe()
}

func (o *tableScanOp) resetProbe(ctx context.Context, params eval.Params) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		_ = o.closeCursor()
		return err
	}
	if err := o.closeCursor(); err != nil {
		return err
	}
	if !o.opened || o.closed {
		if err := o.initRunState(params); err != nil {
			return err
		}
	} else {
		o.copyParamsInPlace(params)
	}
	return o.prepareProbe()
}

func (o *tableScanOp) releaseProbePins() error {
	return o.closeCursor()
}

func (o *tableScanOp) positionCursor(ctx context.Context) (bool, error) {
	cur, err := o.table.OpenCursor(ctx, &o.reader)
	if err != nil {
		return false, err
	}
	o.cur = cur

	if !o.tmpl.reverse {
		if o.bounds.hasLower {
			return cur.Seek(ctx, o.bounds.lower)
		}
		return cur.First(ctx)
	}

	if o.bounds.hasUpper {
		ok, err := cur.Seek(ctx, o.bounds.upper)
		if err != nil {
			return false, err
		}
		if !ok {
			return cur.Last(ctx)
		}
		if cur.Key() > o.bounds.upper {
			return cur.Prev(ctx)
		}
		return true, nil
	}
	return cur.Last(ctx)
}

func (o *tableScanOp) stepCursor(ctx context.Context) (bool, error) {
	if !o.tmpl.reverse {
		return o.cur.Next(ctx)
	}
	return o.cur.Prev(ctx)
}

func (o *tableScanOp) keyInBounds(k int64) bool {
	if !o.tmpl.reverse {
		return !o.bounds.hasUpper || k <= o.bounds.upper
	}
	return !o.bounds.hasLower || k >= o.bounds.lower
}

func (o *tableScanOp) Next(ctx context.Context) (*eval.Chunk, error) {
	var start time.Time
	collectStats := o.env != nil && o.env.collectStats
	if collectStats {
		start = time.Now()
	}
	defer func() {
		o.stats.PagesRead = o.reader.reads
		if collectStats {
			o.stats.Duration += time.Since(start)
		}
	}()

	if err := ctx.Err(); err != nil {
		_ = o.closeCursor()
		return nil, err
	}
	if o.closed || o.eof || o.outChunk == nil {
		return nil, nil
	}
	if o.tmpl.limitHint > 0 && o.remaining <= 0 {
		o.eof = true
		_ = o.closeCursor()
		return nil, nil
	}

	o.outChunk.Reset()
	if !o.started {
		o.started = true
		if o.bounds.isExact {
			o.eof = true
			rowBytes, found, err := o.table.GetInto(ctx, &o.reader, o.bounds.lower, o.rowScratch[:0])
			o.rowScratch = retainRowScratch(o.rowScratch, rowBytes)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, nil
			}
			prevBytes := o.outChunk.EstimatedBytes()
			vb, err := decodeProjectedRowIntoChunk(
				ctx, &o.reader, o.bounds.lower, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
				o.tmpl.rowKeyPos, o.env.maxValueBytes, o.mem, o.valBuf, o.outChunk,
			)
			o.valBuf = vb
			if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
				o.stats.AllocBytes += curBytes - prevBytes
			}
			if err != nil {
				return nil, err
			}
			o.stats.RowsOut++
			o.stats.ChunksOut++
			return o.outChunk, nil
		}

		ok, err := o.positionCursor(ctx)
		if err != nil {
			_ = o.closeCursor()
			return nil, err
		}
		if !ok {
			o.eof = true
			_ = o.closeCursor()
			return nil, nil
		}
	}

	batchCap := o.curBatchCap
	if o.tmpl.limitHint > 0 && o.remaining < int64(batchCap) {
		batchCap = int(o.remaining)
	}

	prevBytes := o.outChunk.EstimatedBytes()
	for o.outChunk.Len < batchCap && o.cur != nil && o.cur.Valid() {
		k := o.cur.Key()
		if !o.keyInBounds(k) {
			o.eof = true
			_ = o.closeCursor()
			break
		}
		rowBytes, err := o.cur.ValueInto(ctx, o.rowScratch[:0])
		o.rowScratch = retainRowScratch(o.rowScratch, rowBytes)
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			_ = o.closeCursor()
			return nil, err
		}
		vb, err := decodeProjectedRowIntoChunk(
			ctx, &o.reader, k, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
			o.tmpl.rowKeyPos, o.env.maxValueBytes, o.mem, o.valBuf, o.outChunk,
		)
		o.valBuf = vb
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			_ = o.closeCursor()
			return nil, err
		}
		if o.tmpl.limitHint > 0 {
			o.remaining--
			if o.remaining <= 0 {
				o.eof = true
				_ = o.closeCursor()
				break
			}
		}

		ok, err := o.stepCursor(ctx)
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			_ = o.closeCursor()
			return nil, err
		}
		if !ok {
			o.eof = true
			_ = o.closeCursor()
			break
		}
	}
	addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)

	if o.outChunk.LogicalLen() == 0 {
		return nil, nil
	}
	if o.tmpl.batchSizeHint > 0 && o.curBatchCap < eval.DefaultBatchSize {
		o.curBatchCap = min(o.curBatchCap*2, eval.DefaultBatchSize)
	}
	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *tableScanOp) closeCursor() error {
	if o.cur == nil {
		return nil
	}
	err := o.cur.Close()
	o.cur = nil
	return err
}

func (o *tableScanOp) Close() error {
	err := o.closeCursor()
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.rowScratch = nil
	o.closed = true
	return err
}

func (o *tableScanOp) Children() []Operator { return nil }
func (o *tableScanOp) Explain() ExplainNode {
	return o.buildExplain("TableScan", o.tmpl.explainStr, nil)
}

func (o *tableScanOp) Rebind(params eval.Params) error {
	err := o.Close()
	o.params = slices.Clone(params)
	return err
}
