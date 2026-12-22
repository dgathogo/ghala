package exec

import (
	"context"
	"fmt"
	"slices"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
)

// ---------------------------------------------------------------------------
// IndexNestedLoopJoin Operator (16-frame pin-safe per-row lookup)
// ---------------------------------------------------------------------------

type compiledIndexNestedLoopJoin struct {
	left         compiledNode
	right        compiledNode
	side         string
	lookupEvals  []*eval.ExprEvaluator
	paramOffset  int
	residualEval *eval.ExprEvaluator
	outSchema    []eval.ColumnType
	prqlCols     []ir.Column
	joinedPRQL   []ir.Column
	leftPRQL     []ir.Column
	explainStr   string
}

func compileIndexNestedLoopJoinNode(
	n *plan.PhysicalIndexNestedLoopJoin,
) (*compiledIndexNestedLoopJoin, error) {
	if n.Left == nil || n.Right == nil {
		return nil, fmt.Errorf("%w: IndexNestedLoopJoin missing child", ErrInvalidArgument)
	}
	if n.Side != ir.JoinInner && n.Side != ir.JoinLeft &&
		n.Side != ir.JoinSemi && n.Side != ir.JoinAnti {
		return nil, fmt.Errorf("%w: unsupported IndexNestedLoopJoin side %q", ErrInvalidArgument, n.Side)
	}
	if len(n.LookupKeys) == 0 {
		return nil, fmt.Errorf("%w: IndexNestedLoopJoin requires lookup keys", ErrInvalidArgument)
	}

	leftNode, err := compilePhysicalNode(n.Left)
	if err != nil {
		return nil, err
	}
	rightNode, err := compilePhysicalNode(n.Right)
	if err != nil {
		return nil, err
	}

	leftTypes, rightTypes := leftNode.schema(), rightNode.schema()
	leftPRQL, rightPRQL := leftNode.prqlSchema(), rightNode.prqlSchema()

	lookupEvals := make([]*eval.ExprEvaluator, len(n.LookupKeys))
	for i, lk := range n.LookupKeys {
		ev, err := eval.NewExprEvaluator(lk, leftTypes, leftPRQL)
		if err != nil {
			return nil, err
		}
		lookupEvals[i] = ev
	}

	joinedTypes := joinOutColumnTypes(leftTypes, rightTypes, ir.JoinInner)
	joinedPRQL := joinPRQLSchema(leftPRQL, rightPRQL, ir.JoinInner)

	var resEval *eval.ExprEvaluator
	if n.Residual != nil {
		resEval, err = eval.NewExprEvaluator(n.Residual, joinedTypes, joinedPRQL)
		if err != nil {
			return nil, err
		}
	}

	outCols := n.Columns
	if len(outCols) == 0 {
		outCols = joinPRQLSchema(leftPRQL, rightPRQL, n.Side)
	}
	return &compiledIndexNestedLoopJoin{
		left:         leftNode,
		right:        rightNode,
		side:         n.Side,
		lookupEvals:  lookupEvals,
		paramOffset:  n.ParamOffset,
		residualEval: resEval,
		outSchema:    joinOutColumnTypes(leftTypes, rightTypes, n.Side),
		prqlCols:     clonePRQLCols(outCols),
		joinedPRQL:   joinedPRQL,
		leftPRQL:     leftPRQL,
		explainStr:   n.Explain(),
	}, nil
}

func (c *compiledIndexNestedLoopJoin) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledIndexNestedLoopJoin) prqlSchema() []ir.Column   { return c.prqlCols }

func (c *compiledIndexNestedLoopJoin) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	lOp, err := c.left.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	rOp, err := c.right.instantiate(env, params)
	if err != nil {
		_ = lOp.Close()
		return nil, err
	}
	bufLen := max(len(params), c.paramOffset) + len(c.lookupEvals)
	rightParams := make(eval.Params, bufLen)
	copy(rightParams, params)
	return &indexNestedLoopJoinOp{
		opBase:      newOpBase(env, c.outSchema, params),
		tmpl:        c,
		left:        lOp,
		right:       rOp,
		rightReset:  asProbeResetter(rOp),
		rightClosed: true,
		rightParams: rightParams,
	}, nil
}

type indexNestedLoopJoinOp struct {
	opBase
	tmpl        *compiledIndexNestedLoopJoin
	left        Operator
	right       Operator
	rightReset  probeResetter
	leftClosed  bool
	rightClosed bool
	rightParams eval.Params

	leftChunk    *eval.Chunk
	leftVecs     []*eval.Vector
	leftColTypes []eval.ColumnType
	leftAllNull  []bool
	leftPos      int
	leftEOF      bool

	probeActive   bool
	probeMatched  bool
	rightChunk    *eval.Chunk
	rightColTypes []eval.ColumnType
	rightAllNull  []bool
	rightPos      int

	outChunk *eval.Chunk
	rv       joinRowView
}

func (o *indexNestedLoopJoinOp) releaseStorage() {
	closeVectorSlice(o.leftVecs)
	o.leftVecs = nil
	o.leftChunk = nil
	o.rightChunk = nil
	o.leftColTypes = nil
	o.leftAllNull = nil
	o.rightColTypes = nil
	o.rightAllNull = nil
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
}

func (o *indexNestedLoopJoinOp) closeRight() error {
	if o.rightClosed {
		return nil
	}
	if o.rightReset == nil {
		o.stats.PagesRead += o.right.Stats().PagesRead
	}
	o.rightClosed = true
	o.rightChunk = nil
	return o.right.Close()
}

func (o *indexNestedLoopJoinOp) finishProbe() error {
	o.probeActive = false
	o.rightChunk = nil
	if o.rightReset != nil {
		return o.rightReset.releaseProbePins()
	}
	return o.closeRight()
}

func (o *indexNestedLoopJoinOp) closeLeft() error {
	if o.leftClosed {
		return nil
	}
	o.leftClosed = true
	o.leftChunk = nil
	return o.left.Close()
}

func (o *indexNestedLoopJoinOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	_ = o.closeRight()
	o.startRun()
	o.leftClosed = false
	o.rightClosed = true
	o.leftEOF = false
	o.leftPos = 0
	o.probeActive = false
	o.probeMatched = false
	o.rightPos = 0
	return o.left.Open(ctx)
}

func (o *indexNestedLoopJoinOp) ensureOutChunk(lCh, rCh *eval.Chunk) error {
	lTypes, err := effectiveLeftRightTypes(lCh, &o.leftColTypes, &o.leftAllNull, o.tmpl.left.schema())
	if err != nil {
		return err
	}
	rTypes, err := effectiveLeftRightTypes(rCh, &o.rightColTypes, &o.rightAllNull, o.tmpl.right.schema())
	if err != nil {
		return err
	}
	delta, err := reconcileJoinOutChunk(&o.outChunk, lTypes, rTypes, o.tmpl.side, o.mem)
	o.stats.AllocBytes += delta
	return err
}

func (o *indexNestedLoopJoinOp) emitINLJRow(lCh *eval.Chunk, lPhys int, rCh *eval.Chunk, rPhys int) error {
	includeRight := o.tmpl.side != ir.JoinSemi && o.tmpl.side != ir.JoinAnti
	lCols := len(o.tmpl.left.schema())
	rCols := len(o.tmpl.right.schema())
	prevBytes := o.outChunk.EstimatedBytes()
	err := appendJoinedRow(o.outChunk, lCh, lPhys, rCh, rPhys, lCols, rCols, includeRight)
	if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
		o.stats.AllocBytes += curBytes - prevBytes
	}
	return err
}

func (o *indexNestedLoopJoinOp) openRightLookup(ctx context.Context) (hasNull bool, err error) {
	for i, kv := range o.leftVecs {
		if kv.IsNull(o.leftPos) {
			return true, nil
		}
		o.rightParams[o.tmpl.paramOffset+i] = kv.GetValue(o.leftPos).Clone()
	}
	if o.rightReset != nil {
		o.rightClosed = false
		if err := o.rightReset.resetProbe(ctx, o.rightParams); err != nil {
			return false, err
		}
	} else {
		if err := o.right.Rebind(o.rightParams); err != nil {
			return false, err
		}
		if err := o.right.Open(ctx); err != nil {
			return false, err
		}
		o.rightClosed = false
	}
	o.probeActive = true
	o.probeMatched = false
	o.rightChunk = nil
	o.rightPos = 0
	return false, nil
}

func (o *indexNestedLoopJoinOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.leftEOF {
		return nil, nil
	}
	if o.outChunk != nil {
		o.outChunk.Reset()
	}

	leftEvalCtx := o.evalContext(o.tmpl.leftPRQL)
	resEvalCtx := o.evalContext(o.tmpl.joinedPRQL)

	for {
		if o.leftChunk == nil || o.leftPos >= o.leftChunk.LogicalLen() {
			closeVectorSlice(o.leftVecs)
			o.leftVecs = nil
			o.leftChunk = nil

			ch, err := o.left.Next(ctx)
			if err != nil {
				_ = o.closeRight()
				o.releaseStorage()
				return nil, err
			}
			if ch == nil || ch.LogicalLen() == 0 {
				o.leftEOF = true
				_ = o.closeLeft()
				_ = o.closeRight()
				break
			}
			o.stats.RowsIn += int64(ch.LogicalLen())
			if err := o.ensureOutChunk(ch, nil); err != nil {
				_ = o.closeRight()
				o.releaseStorage()
				return nil, err
			}
			kv, kAlloc, err := evalKeyVectors(ctx, o.tmpl.lookupEvals, ch, o.mem, leftEvalCtx)
			if err != nil {
				_ = o.closeRight()
				o.releaseStorage()
				return nil, err
			}
			o.stats.AllocBytes += kAlloc
			o.leftChunk = ch
			o.leftVecs = kv
			o.leftPos = 0
			o.probeActive = false
		}

		if err := o.pumpINLJLeftBatch(ctx, resEvalCtx); err != nil {
			_ = o.closeRight()
			o.releaseStorage()
			return nil, err
		}
		if o.outChunk != nil && o.outChunk.Len >= eval.DefaultBatchSize {
			o.stats.RowsOut += int64(o.outChunk.Len)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}

	if o.outChunk != nil && o.outChunk.Len > 0 {
		o.stats.RowsOut += int64(o.outChunk.Len)
		o.stats.ChunksOut++
		return o.outChunk, nil
	}
	o.releaseStorage()
	return nil, nil
}

func (o *indexNestedLoopJoinOp) pumpINLJLeftBatch(ctx context.Context, resEvalCtx *eval.EvalContext) error {
	lCols := len(o.tmpl.left.schema())
	rCols := len(o.tmpl.right.schema())

	for o.leftPos < o.leftChunk.LogicalLen() {
		lPhys := o.leftChunk.RowIndex(o.leftPos)
		if !o.probeActive {
			hasNull, err := o.openRightLookup(ctx)
			if err != nil {
				return err
			}
			if hasNull {
				if o.tmpl.side == ir.JoinLeft || o.tmpl.side == ir.JoinAnti {
					if err := o.emitINLJRow(o.leftChunk, lPhys, nil, 0); err != nil {
						return err
					}
				}
				o.leftPos++
				if o.outChunk.Len >= eval.DefaultBatchSize {
					return nil
				}
				continue
			}
		}

		for o.probeActive {
			if o.rightChunk == nil || o.rightPos >= o.rightChunk.LogicalLen() {
				rCh, err := o.right.Next(ctx)
				if err != nil {
					return err
				}
				if rCh == nil || rCh.LogicalLen() == 0 {
					if err := o.finishProbe(); err != nil {
						return err
					}
					if !o.probeMatched && (o.tmpl.side == ir.JoinLeft || o.tmpl.side == ir.JoinAnti) {
						if err := o.emitINLJRow(o.leftChunk, lPhys, nil, 0); err != nil {
							return err
						}
					}
					o.leftPos++
					break
				}
				o.stats.RowsIn += int64(rCh.LogicalLen())
				if err := o.ensureOutChunk(o.leftChunk, rCh); err != nil {
					return err
				}
				o.rightChunk = rCh
				o.rightPos = 0
			}

			for o.rightPos < o.rightChunk.LogicalLen() {
				rPhys := o.rightChunk.RowIndex(o.rightPos)
				o.rightPos++
				if o.tmpl.residualEval != nil {
					o.rv = joinRowView{
						leftChunk:  o.leftChunk,
						leftPhys:   lPhys,
						rightChunk: o.rightChunk,
						rightPhys:  rPhys,
						leftCols:   lCols,
						rightCols:  rCols,
					}
					matched, err := evalJoinResidual(o.tmpl.residualEval, &o.rv, resEvalCtx)
					if err != nil {
						return err
					}
					if !matched {
						continue
					}
				}
				o.probeMatched = true
				switch o.tmpl.side {
				case ir.JoinSemi, ir.JoinAnti:
					if o.tmpl.side == ir.JoinSemi {
						if err := o.emitINLJRow(o.leftChunk, lPhys, nil, 0); err != nil {
							return err
						}
					}
					if err := o.finishProbe(); err != nil {
						return err
					}
					o.leftPos++
				default:
					if err := o.emitINLJRow(o.leftChunk, lPhys, o.rightChunk, rPhys); err != nil {
						return err
					}
					if o.outChunk.Len >= eval.DefaultBatchSize {
						return nil
					}
				}
				if !o.probeActive {
					break
				}
			}
		}

		if o.outChunk.Len >= eval.DefaultBatchSize {
			return nil
		}
	}
	return nil
}

func (o *indexNestedLoopJoinOp) Close() error {
	o.releaseStorage()
	o.closed = true
	var firstErr error
	if err := o.closeRight(); err != nil {
		firstErr = err
	}
	if err := o.closeLeft(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (o *indexNestedLoopJoinOp) Children() []Operator { return []Operator{o.left, o.right} }
func (o *indexNestedLoopJoinOp) Explain() ExplainNode {
	return o.buildExplain("IndexNestedLoopJoin", o.tmpl.explainStr, []Operator{o.left, o.right})
}

func (o *indexNestedLoopJoinOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	_ = o.closeRight()
	o.params = slices.Clone(params)
	bufLen := max(len(params), o.tmpl.paramOffset) + len(o.tmpl.lookupEvals)
	o.rightParams = make(eval.Params, bufLen)
	copy(o.rightParams, params)
	o.leftClosed = false
	o.rightClosed = true
	o.leftEOF = false
	o.leftPos = 0
	o.probeActive = false
	o.probeMatched = false
	return o.left.Rebind(params)
}

// ---------------------------------------------------------------------------
// NestedLoopJoin Operator (WorkMem-bounded right materialization, 6 modes)
// ---------------------------------------------------------------------------

type compiledNestedLoopJoin struct {
	left         compiledNode
	right        compiledNode
	side         string
	residualEval *eval.ExprEvaluator
	outSchema    []eval.ColumnType
	prqlCols     []ir.Column
	joinedPRQL   []ir.Column
	explainStr   string
}

func compileNestedLoopJoinNode(n *plan.PhysicalNestedLoopJoin) (*compiledNestedLoopJoin, error) {
	if n.Left == nil || n.Right == nil {
		return nil, fmt.Errorf("%w: NestedLoopJoin missing child", ErrInvalidArgument)
	}
	if err := validateJoinSide(n.Side); err != nil {
		return nil, err
	}
	leftNode, err := compilePhysicalNode(n.Left)
	if err != nil {
		return nil, err
	}
	rightNode, err := compilePhysicalNode(n.Right)
	if err != nil {
		return nil, err
	}

	leftTypes, rightTypes := leftNode.schema(), rightNode.schema()
	leftPRQL, rightPRQL := leftNode.prqlSchema(), rightNode.prqlSchema()
	joinedTypes := joinOutColumnTypes(leftTypes, rightTypes, ir.JoinInner)
	joinedPRQL := joinPRQLSchema(leftPRQL, rightPRQL, ir.JoinInner)

	var resEval *eval.ExprEvaluator
	if n.Residual != nil {
		resEval, err = eval.NewExprEvaluator(n.Residual, joinedTypes, joinedPRQL)
		if err != nil {
			return nil, err
		}
	}

	outCols := n.Columns
	if len(outCols) == 0 {
		outCols = joinPRQLSchema(leftPRQL, rightPRQL, n.Side)
	}
	return &compiledNestedLoopJoin{
		left:         leftNode,
		right:        rightNode,
		side:         n.Side,
		residualEval: resEval,
		outSchema:    joinOutColumnTypes(leftTypes, rightTypes, n.Side),
		prqlCols:     clonePRQLCols(outCols),
		joinedPRQL:   joinedPRQL,
		explainStr:   n.Explain(),
	}, nil
}

func (c *compiledNestedLoopJoin) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledNestedLoopJoin) prqlSchema() []ir.Column   { return c.prqlCols }

func (c *compiledNestedLoopJoin) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	lOp, err := c.left.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	rOp, err := c.right.instantiate(env, params)
	if err != nil {
		_ = lOp.Close()
		return nil, err
	}
	return &nestedLoopJoinOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
		left:   lOp,
		right:  rOp,
	}, nil
}

type nestedLoopJoinOp struct {
	opBase
	tmpl        *compiledNestedLoopJoin
	left        Operator
	right       Operator
	leftClosed  bool
	rightClosed bool

	rightChunks     []*eval.Chunk
	rightColTypes   []eval.ColumnType
	rightAllNull    []bool
	totalRight      int
	matchedRight    []bool
	matchedReserved int64
	materialized    bool

	leftChunk    *eval.Chunk
	leftColTypes []eval.ColumnType
	leftAllNull  []bool
	leftPos      int
	leftEOF      bool

	rBatchIdx    int
	rRowIdx      int
	rGlobalIdx   int
	probeMatched bool
	unmatchedPos int
	unmBatch     int
	unmRow       int
	outChunk     *eval.Chunk
	rv           joinRowView
}

func (o *nestedLoopJoinOp) releaseStorage() {
	o.leftChunk = nil
	for _, ch := range o.rightChunks {
		ch.Close()
	}
	o.rightChunks = nil
	if o.matchedReserved > 0 && o.mem != nil {
		o.mem.Release(o.matchedReserved)
		o.matchedReserved = 0
	}
	o.matchedRight = nil
	o.rightColTypes = nil
	o.rightAllNull = nil
	o.leftColTypes = nil
	o.leftAllNull = nil
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
}

func (o *nestedLoopJoinOp) closeLeft() error {
	if o.leftClosed {
		return nil
	}
	o.leftClosed = true
	return o.left.Close()
}

func (o *nestedLoopJoinOp) closeRight() error {
	if o.rightClosed {
		return nil
	}
	o.rightClosed = true
	return o.right.Close()
}

func (o *nestedLoopJoinOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.leftClosed = false
	o.rightClosed = false
	o.materialized = false
	o.leftEOF = false
	o.leftPos = 0
	o.rBatchIdx = 0
	o.rRowIdx = 0
	o.rGlobalIdx = 0
	o.probeMatched = false
	o.unmatchedPos = 0
	o.unmBatch = 0
	o.unmRow = 0

	if err := o.left.Open(ctx); err != nil {
		return err
	}
	if err := o.right.Open(ctx); err != nil {
		o.leftClosed = true
		_ = o.left.Close()
		return err
	}
	return nil
}

func (o *nestedLoopJoinOp) materializeRight(ctx context.Context) error {
	o.materialized = true
	chunks, _, colTypes, allNull, totalRows, rowsIn, alloc, err := materializeJoinSide(
		ctx, o.right, o.mem, nil, nil,
	)
	o.stats.RowsIn += rowsIn
	o.stats.AllocBytes += alloc
	_ = o.closeRight()
	if err != nil {
		o.releaseStorage()
		return err
	}
	o.rightChunks = chunks
	o.rightColTypes = colTypes
	o.rightAllNull = allNull
	o.totalRight = totalRows

	if totalRows == 0 {
		if o.tmpl.side == ir.JoinInner || o.tmpl.side == ir.JoinRight || o.tmpl.side == ir.JoinSemi {
			o.leftEOF = true
			_ = o.closeLeft()
		}
		return nil
	}

	if o.tmpl.side == ir.JoinRight || o.tmpl.side == ir.JoinFull {
		needBytes := int64(totalRows)
		if err := o.mem.Reserve(needBytes); err != nil {
			o.releaseStorage()
			return err
		}
		o.matchedReserved = needBytes
		o.stats.AllocBytes += needBytes
		o.matchedRight = make([]bool, totalRows)
	}
	return nil
}

func (o *nestedLoopJoinOp) ensureOutChunk(lCh *eval.Chunk) error {
	lTypes, err := effectiveLeftRightTypes(lCh, &o.leftColTypes, &o.leftAllNull, o.tmpl.left.schema())
	if err != nil {
		return err
	}
	rTypes, err := effectiveLeftRightTypes(nil, &o.rightColTypes, &o.rightAllNull, o.tmpl.right.schema())
	if err != nil {
		return err
	}
	delta, err := reconcileJoinOutChunk(&o.outChunk, lTypes, rTypes, o.tmpl.side, o.mem)
	o.stats.AllocBytes += delta
	return err
}

func (o *nestedLoopJoinOp) emitNLJRow(lCh *eval.Chunk, lPhys int, rCh *eval.Chunk, rPhys int) error {
	includeRight := o.tmpl.side != ir.JoinSemi && o.tmpl.side != ir.JoinAnti
	lCols := len(o.tmpl.left.schema())
	rCols := len(o.tmpl.right.schema())
	prevBytes := o.outChunk.EstimatedBytes()
	err := appendJoinedRow(o.outChunk, lCh, lPhys, rCh, rPhys, lCols, rCols, includeRight)
	if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
		o.stats.AllocBytes += curBytes - prevBytes
	}
	return err
}

func (o *nestedLoopJoinOp) Next(ctx context.Context) (*eval.Chunk, error) {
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
	if !o.materialized {
		if err := o.materializeRight(ctx); err != nil {
			return nil, err
		}
	}

	resEvalCtx := o.evalContext(o.tmpl.joinedPRQL)
	for !o.leftEOF {
		if o.outChunk != nil {
			o.outChunk.Reset()
		}
		if err := o.pumpNLJLeft(ctx, resEvalCtx); err != nil {
			o.releaseStorage()
			return nil, err
		}
		if o.outChunk != nil && o.outChunk.Len > 0 {
			o.stats.RowsOut += int64(o.outChunk.Len)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}

	if o.tmpl.side == ir.JoinRight || o.tmpl.side == ir.JoinFull {
		if err := o.ensureOutChunk(nil); err != nil {
			o.releaseStorage()
			return nil, err
		}
		o.outChunk.Reset()
		for o.unmBatch < len(o.rightChunks) && o.outChunk.Len < eval.DefaultBatchSize {
			ch := o.rightChunks[o.unmBatch]
			for o.unmRow < ch.Len && o.outChunk.Len < eval.DefaultBatchSize {
				if !o.matchedRight[o.unmatchedPos] {
					if err := o.emitNLJRow(nil, 0, ch, o.unmRow); err != nil {
						o.releaseStorage()
						return nil, err
					}
				}
				o.unmatchedPos++
				o.unmRow++
			}
			if o.unmRow >= ch.Len {
				o.unmBatch++
				o.unmRow = 0
			}
		}
		if o.outChunk.Len > 0 {
			o.stats.RowsOut += int64(o.outChunk.Len)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}

	o.releaseStorage()
	return nil, nil
}

func (o *nestedLoopJoinOp) pumpNLJLeft(ctx context.Context, resEvalCtx *eval.EvalContext) error {
	lCols := len(o.tmpl.left.schema())
	rCols := len(o.tmpl.right.schema())

	for {
		if o.leftChunk == nil || o.leftPos >= o.leftChunk.LogicalLen() {
			ch, err := o.left.Next(ctx)
			if err != nil {
				return err
			}
			if ch == nil || ch.LogicalLen() == 0 {
				o.leftEOF = true
				_ = o.closeLeft()
				return nil
			}
			o.stats.RowsIn += int64(ch.LogicalLen())
			if err := o.ensureOutChunk(ch); err != nil {
				return err
			}
			o.leftChunk = ch
			o.leftPos = 0
			o.rBatchIdx = 0
			o.rRowIdx = 0
			o.rGlobalIdx = 0
			o.probeMatched = false
		}

		for o.leftPos < o.leftChunk.LogicalLen() {
			lPhys := o.leftChunk.RowIndex(o.leftPos)
			doneEarly := false

			for o.rBatchIdx < len(o.rightChunks) {
				rCh := o.rightChunks[o.rBatchIdx]
				for o.rRowIdx < rCh.Len {
					if ctx != nil && o.rRowIdx&1023 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					rRow := o.rRowIdx
					gIdx := o.rGlobalIdx
					o.rRowIdx++
					o.rGlobalIdx++

					if o.tmpl.residualEval != nil {
						o.rv = joinRowView{
							leftChunk:  o.leftChunk,
							leftPhys:   lPhys,
							rightChunk: rCh,
							rightPhys:  rRow,
							leftCols:   lCols,
							rightCols:  rCols,
						}
						matched, err := evalJoinResidual(o.tmpl.residualEval, &o.rv, resEvalCtx)
						if err != nil {
							return err
						}
						if !matched {
							continue
						}
					}
					o.probeMatched = true
					if o.matchedRight != nil {
						o.matchedRight[gIdx] = true
					}
					switch o.tmpl.side {
					case ir.JoinSemi, ir.JoinAnti:
						if o.tmpl.side == ir.JoinSemi {
							if err := o.emitNLJRow(o.leftChunk, lPhys, nil, 0); err != nil {
								return err
							}
						}
						doneEarly = true
					default:
						if err := o.emitNLJRow(o.leftChunk, lPhys, rCh, rRow); err != nil {
							return err
						}
						if o.outChunk.Len >= eval.DefaultBatchSize {
							return nil
						}
					}
					if doneEarly {
						break
					}
				}
				if doneEarly {
					break
				}
				o.rBatchIdx++
				o.rRowIdx = 0
			}

			if !o.probeMatched {
				switch o.tmpl.side {
				case ir.JoinLeft, ir.JoinFull, ir.JoinAnti:
					if err := o.emitNLJRow(o.leftChunk, lPhys, nil, 0); err != nil {
						return err
					}
				}
			}
			o.leftPos++
			o.rBatchIdx = 0
			o.rRowIdx = 0
			o.rGlobalIdx = 0
			o.probeMatched = false
			if o.outChunk.Len >= eval.DefaultBatchSize {
				return nil
			}
		}
	}
}

func (o *nestedLoopJoinOp) Close() error {
	o.releaseStorage()
	o.closed = true
	var firstErr error
	if err := o.closeLeft(); err != nil {
		firstErr = err
	}
	if err := o.closeRight(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (o *nestedLoopJoinOp) Children() []Operator { return []Operator{o.left, o.right} }
func (o *nestedLoopJoinOp) Explain() ExplainNode {
	return o.buildExplain("NestedLoopJoin", o.tmpl.explainStr, []Operator{o.left, o.right})
}

func (o *nestedLoopJoinOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.leftClosed = false
	o.rightClosed = false
	o.materialized = false
	o.leftEOF = false
	o.leftPos = 0
	o.rBatchIdx = 0
	o.rRowIdx = 0
	o.rGlobalIdx = 0
	o.probeMatched = false
	o.unmatchedPos = 0
	o.unmBatch = 0
	o.unmRow = 0
	var firstErr error
	if err := o.left.Rebind(params); err != nil {
		firstErr = err
	}
	if err := o.right.Rebind(params); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
