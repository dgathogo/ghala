package exec

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// ---------------------------------------------------------------------------
// Filter Operator (zero-copy selection vector)
// ---------------------------------------------------------------------------

type compiledFilter struct {
	input      compiledNode
	predEval   *eval.ExprEvaluator
	inPRQLCols []ir.Column
	explainStr string
}

func compileFilterNode(n *plan.PhysicalFilter) (*compiledFilter, error) {
	if n.Input == nil || n.Predicate == nil {
		return nil, fmt.Errorf("%w: Filter missing input or predicate", ErrInvalidArgument)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	predEval, err := eval.NewExprEvaluator(n.Predicate, inNode.schema(), inNode.prqlSchema())
	if err != nil {
		return nil, err
	}
	return &compiledFilter{
		input:      inNode,
		predEval:   predEval,
		inPRQLCols: inNode.prqlSchema(),
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledFilter) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledFilter) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledFilter) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &filterOp{
		opBase: newOpBase(env, c.input.schema(), params),
		tmpl:   c,
		child:  child,
	}, nil
}

type filterOp struct {
	opBase
	tmpl   *compiledFilter
	child  Operator
	selBuf []uint32
}

func (o *filterOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.startRun()
	return o.child.Open(ctx)
}

func (o *filterOp) resetProbe(ctx context.Context, params eval.Params) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if !o.opened || o.closed {
		o.startRun()
	}
	o.copyParamsInPlace(params)
	return o.child.(probeResetter).resetProbe(ctx, params)
}

func (o *filterOp) releaseProbePins() error {
	return o.child.(probeResetter).releaseProbePins()
}

func (o *filterOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed {
		return nil, nil
	}
	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	for {
		chunk, err := o.child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if chunk == nil || chunk.LogicalLen() == 0 {
			return nil, nil
		}
		o.stats.RowsIn += int64(chunk.LogicalLen())

		o.selBuf, err = o.tmpl.predEval.EvalFilter(ctx, chunk, o.selBuf[:0], evalCtx)
		if err != nil {
			return nil, err
		}
		if len(o.selBuf) == 0 {
			continue
		}
		if err := chunk.SetSelection(o.selBuf); err != nil {
			return nil, err
		}
		o.stats.RowsOut += int64(len(o.selBuf))
		o.stats.ChunksOut++
		return chunk, nil
	}
}

func (o *filterOp) Close() error {
	o.selBuf = nil
	o.closed = true
	return o.child.Close()
}

func (o *filterOp) Children() []Operator { return []Operator{o.child} }
func (o *filterOp) Explain() ExplainNode {
	return o.buildExplain("Filter", o.tmpl.explainStr, []Operator{o.child})
}

func (o *filterOp) Rebind(params eval.Params) error {
	o.params = slices.Clone(params)
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// Project Operator
// ---------------------------------------------------------------------------

type compiledProject struct {
	input           compiledNode
	exprEvals       []*eval.ExprEvaluator
	passThroughCols []int
	allPassThrough  bool
	outSchema       []eval.ColumnType
	prqlCols        []ir.Column
	inPRQLCols      []ir.Column
	explainStr      string
}

func compileProjectNode(n *plan.PhysicalProject) (*compiledProject, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: Project missing input", ErrInvalidArgument)
	}
	if len(n.Exprs) != len(n.Columns) {
		return nil, fmt.Errorf(
			"%w: Project expr count %d != column count %d",
			ErrInvalidArgument,
			len(n.Exprs),
			len(n.Columns),
		)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	inTypes := inNode.schema()
	inPRQL := inNode.prqlSchema()
	evals := make([]*eval.ExprEvaluator, len(n.Exprs))
	passThroughCols := make([]int, len(n.Exprs))
	allPassThrough := len(n.Exprs) > 0
	for i, expr := range n.Exprs {
		ev, err := eval.NewExprEvaluator(expr, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		evals[i] = ev
		if ref, ok := expr.(*ir.ColumnRef); ok && len(ref.Path) == 0 && ref.Index >= 0 && ref.Index < len(inTypes) {
			passThroughCols[i] = ref.Index
		} else {
			passThroughCols[i] = -1
			allPassThrough = false
		}
	}
	return &compiledProject{
		input:           inNode,
		exprEvals:       evals,
		passThroughCols: passThroughCols,
		allPassThrough:  allPassThrough,
		outSchema:       eval.ColumnTypesFromPRQL(n.Columns, nil),
		prqlCols:        clonePRQLCols(n.Columns),
		inPRQLCols:      inPRQL,
		explainStr:      n.Explain(),
	}, nil
}

func (c *compiledProject) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledProject) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledProject) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	base := newOpBase(env, c.outSchema, params)
	nCols := len(c.exprEvals)
	return &projectOp{
		opBase:   base,
		tmpl:     c,
		child:    child,
		outChunk: eval.NewChunkFromVectors(make([]*eval.Vector, nCols), base.mem),
		owned:    make([]bool, nCols),
	}, nil
}

type projectOp struct {
	opBase
	tmpl     *compiledProject
	child    Operator
	outChunk *eval.Chunk
	owned    []bool
}

func (o *projectOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseOwnedVectors()
	o.startRun()
	return o.child.Open(ctx)
}

func (o *projectOp) ensureOutChunk() {
	nCols := len(o.tmpl.exprEvals)
	if o.outChunk == nil {
		o.outChunk = eval.NewChunkFromVectors(make([]*eval.Vector, nCols), o.mem)
	}
	if len(o.owned) != nCols {
		o.owned = make([]bool, nCols)
	}
}

func (o *projectOp) releaseOwnedVectors() {
	if o.outChunk == nil {
		return
	}
	for i, col := range o.outChunk.Cols {
		if i < len(o.owned) && o.owned[i] && col != nil {
			col.Close()
		}
		o.outChunk.Cols[i] = nil
		if i < len(o.owned) {
			o.owned[i] = false
		}
	}
	o.outChunk.Len = 0
	o.outChunk.Sel = o.outChunk.Sel[:0]
	o.outChunk.HasSel = false
}

func (o *projectOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed {
		return nil, nil
	}
	o.releaseOwnedVectors()

	inChunk, err := o.child.Next(ctx)
	if err != nil {
		return nil, err
	}
	if inChunk == nil || inChunk.LogicalLen() == 0 {
		return nil, nil
	}

	n := inChunk.LogicalLen()
	o.stats.RowsIn += int64(n)
	o.ensureOutChunk()

	if o.tmpl.allPassThrough {
		canBorrowAll := true
		for _, srcIdx := range o.tmpl.passThroughCols {
			if srcIdx < 0 || srcIdx >= len(inChunk.Cols) || inChunk.Cols[srcIdx].Len() != inChunk.Len {
				canBorrowAll = false
				break
			}
		}
		if canBorrowAll {
			for i, srcIdx := range o.tmpl.passThroughCols {
				o.outChunk.Cols[i] = inChunk.Cols[srcIdx]
				o.owned[i] = false
			}
			o.outChunk.Len = inChunk.Len
			if inChunk.HasSel {
				prevSelBytes := o.outChunk.SelReservedBytes()
				prevSelCap := cap(o.outChunk.Sel)
				if err := o.outChunk.SetSelection(inChunk.Sel); err != nil {
					o.releaseOwnedVectors()
					return nil, err
				}
				if o.mem != nil {
					if curSelBytes := o.outChunk.SelReservedBytes(); curSelBytes > prevSelBytes {
						o.stats.AllocBytes += curSelBytes - prevSelBytes
					}
				} else if curSelCap := cap(o.outChunk.Sel); curSelCap > prevSelCap {
					o.stats.AllocBytes += int64(curSelCap-prevSelCap) * 4
				}
			}
			o.stats.RowsOut += int64(n)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}

	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	for i, ev := range o.tmpl.exprEvals {
		srcIdx := -1
		if i < len(o.tmpl.passThroughCols) {
			srcIdx = o.tmpl.passThroughCols[i]
		}
		if !inChunk.HasSel && srcIdx >= 0 && srcIdx < len(inChunk.Cols) && inChunk.Cols[srcIdx].Len() == inChunk.Len {
			o.outChunk.Cols[i] = inChunk.Cols[srcIdx]
			o.owned[i] = false
			continue
		}
		vec, err := ev.EvalBatch(ctx, inChunk, o.mem, evalCtx)
		if err != nil {
			o.releaseOwnedVectors()
			return nil, err
		}
		o.stats.AllocBytes += vec.EstimatedBytes()
		o.outChunk.Cols[i] = vec
		o.owned[i] = true
	}

	o.outChunk.Len = n
	o.stats.RowsOut += int64(n)
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *projectOp) Close() error {
	if o.outChunk != nil {
		for i, col := range o.outChunk.Cols {
			if i < len(o.owned) && o.owned[i] && col != nil {
				col.Close()
			}
		}
		o.outChunk.ReleaseSelection()
		o.outChunk = nil
	}
	o.owned = nil
	o.closed = true
	return o.child.Close()
}

func (o *projectOp) Children() []Operator { return []Operator{o.child} }
func (o *projectOp) Explain() ExplainNode {
	return o.buildExplain("Project", o.tmpl.explainStr, []Operator{o.child})
}

func (o *projectOp) Rebind(params eval.Params) error {
	o.releaseOwnedVectors()
	o.params = slices.Clone(params)
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// Limit Operator
// ---------------------------------------------------------------------------

type compiledLimit struct {
	input      compiledNode
	offset     int64
	limit      int64
	hasLimit   bool
	startEval  *eval.ExprEvaluator
	endEval    *eval.ExprEvaluator
	explainStr string
}

func compileLimitNode(n *plan.PhysicalLimit) (*compiledLimit, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: Limit missing input", ErrInvalidArgument)
	}
	if n.Offset < 0 || (n.HasLimit && n.Limit < 0) {
		return nil, fmt.Errorf("%w: negative limit/offset (%d/%d)", ErrInvalidArgument, n.Offset, n.Limit)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	var startEval, endEval *eval.ExprEvaluator
	if n.StartExpr != nil {
		startEval, err = eval.NewExprEvaluator(n.StartExpr, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	if n.EndExpr != nil {
		endEval, err = eval.NewExprEvaluator(n.EndExpr, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	return &compiledLimit{
		input:      inNode,
		offset:     n.Offset,
		limit:      n.Limit,
		hasLimit:   n.HasLimit,
		startEval:  startEval,
		endEval:    endEval,
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledLimit) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledLimit) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledLimit) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &limitOp{
		opBase:      newOpBase(env, c.input.schema(), params),
		tmpl:        c,
		child:       child,
		childClosed: true,
	}, nil
}

type limitOp struct {
	opBase
	tmpl        *compiledLimit
	child       Operator
	effOffset   int64
	effLimit    int64
	hasLimit    bool
	empty       bool
	skipped     int64
	emitted     int64
	childClosed bool
	selBuf      []uint32
}

func (o *limitOp) resolveBounds() error {
	o.effOffset = o.tmpl.offset
	o.effLimit = o.tmpl.limit
	o.hasLimit = o.tmpl.hasLimit
	o.empty = o.hasLimit && o.effLimit == 0

	evalCtx := o.evalContext(nil)
	if o.tmpl.startEval != nil {
		sv, err := o.tmpl.startEval.EvalRow(evalCtx)
		if err != nil {
			return err
		}
		if sv.IsNull() {
			o.empty = true
			return nil
		}
		if sv.Type() != record.TypeInt {
			return fmt.Errorf("%w: take start must be int, got %s", record.ErrTypeMismatch, sv.Type())
		}
		startVal := sv.Int64()
		if startVal < 0 {
			return fmt.Errorf("%w: negative take start %d", ErrInvalidArgument, startVal)
		}
		if startVal > 1 {
			o.effOffset = startVal - 1
		} else {
			o.effOffset = 0
		}
	}

	if o.tmpl.endEval != nil {
		ev, err := o.tmpl.endEval.EvalRow(evalCtx)
		if err != nil {
			return err
		}
		if ev.IsNull() {
			o.empty = true
			return nil
		}
		if ev.Type() != record.TypeInt {
			return fmt.Errorf("%w: take end must be int, got %s", record.ErrTypeMismatch, ev.Type())
		}
		endVal := ev.Int64()
		if endVal < 0 {
			return fmt.Errorf("%w: negative take end %d", ErrInvalidArgument, endVal)
		}
		if endVal == 0 || o.effOffset == math.MaxInt64 {
			o.empty = true
			return nil
		}
		startOneBased := o.effOffset + 1
		if endVal < startOneBased {
			o.empty = true
			return nil
		}
		diff := endVal - startOneBased
		if diff == math.MaxInt64 {
			o.hasLimit = false
			o.effLimit = 0
		} else {
			o.hasLimit = true
			o.effLimit = diff + 1
		}
	}
	return nil
}

func (o *limitOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if !o.childClosed {
		_ = o.child.Close()
		o.childClosed = true
	}
	o.startRun()
	o.skipped = 0
	o.emitted = 0

	if err := o.resolveBounds(); err != nil {
		return err
	}
	if o.empty {
		o.childClosed = true
		return nil
	}
	o.childClosed = false
	return o.child.Open(ctx)
}

func (o *limitOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.empty || (o.hasLimit && o.emitted >= o.effLimit) {
		if !o.childClosed {
			o.childClosed = true
			_ = o.child.Close()
		}
		return nil, nil
	}

	for {
		chunk, err := o.child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if chunk == nil || chunk.LogicalLen() == 0 {
			return nil, nil
		}

		n := chunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		startIdx := 0
		if o.skipped < o.effOffset {
			needSkip := o.effOffset - o.skipped
			if int64(n) <= needSkip {
				o.skipped += int64(n)
				continue
			}
			startIdx = int(needSkip)
			o.skipped = o.effOffset
		}

		takeCount := n - startIdx
		if o.hasLimit {
			rem := o.effLimit - o.emitted
			if rem <= 0 {
				o.childClosed = true
				_ = o.child.Close()
				return nil, nil
			}
			if int64(takeCount) > rem {
				takeCount = int(rem)
			}
		}

		o.emitted += int64(takeCount)
		o.stats.RowsOut += int64(takeCount)
		o.stats.ChunksOut++

		if startIdx == 0 && takeCount == n && !chunk.HasSel {
			return chunk, nil
		}
		o.selBuf = o.selBuf[:0]
		for i := range takeCount {
			o.selBuf = append(o.selBuf, uint32(chunk.RowIndex(startIdx+i)))
		}
		if err := chunk.SetSelection(o.selBuf); err != nil {
			return nil, err
		}
		return chunk, nil
	}
}

func (o *limitOp) Close() error {
	o.selBuf = nil
	o.closed = true
	if o.childClosed {
		return nil
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *limitOp) Children() []Operator { return []Operator{o.child} }
func (o *limitOp) Explain() ExplainNode {
	return o.buildExplain("Limit", o.tmpl.explainStr, []Operator{o.child})
}

func (o *limitOp) Rebind(params eval.Params) error {
	o.params = slices.Clone(params)
	o.childClosed = false
	return o.child.Rebind(params)
}
