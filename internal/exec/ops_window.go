package exec

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"
	"unsafe"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const (
	winHashSeed        uint64 = 0x7f4a7c159e3779b9
	winMinBuckets      int    = 16
	winRowRefSizeBytes int64  = int64(unsafe.Sizeof(winRowRef{}))
	winPartBaseBytes   int64  = int64(unsafe.Sizeof(winPartition{}))
	winValueSlotBytes  int64  = int64(unsafe.Sizeof(record.Value{}))
)

type winCallKind uint8

const (
	winRowNumber winCallKind = iota
	winRank
	winRankDense
	winFirst
	winLast
	winLag
	winLead
	winAgg
)

type compiledWinCall struct {
	kind           winCallKind
	aggIdx         int // index into compiledWindow.aggSpecs when kind == winAgg
	argEval        *eval.ExprEvaluator
	hasConstOffset bool
	constOffset    int64
	offsetEval     *eval.ExprEvaluator
	defEval        *eval.ExprEvaluator
	enumID         int
	outType        eval.ColumnType
	isDynamic      bool
}

type compiledWinOutput struct {
	inputCol   int
	callIdx    int
	scalarEval *eval.ExprEvaluator
	outType    eval.ColumnType
	isDynamic  bool
}

type compiledWindow struct {
	input        compiledNode
	partKeyEvals []*eval.ExprEvaluator
	partKeyEnums []int
	orderKeys    []compiledSortKey
	frame        *ir.WindowFrame
	calls        []compiledWinCall
	aggSpecs     []compiledAggSpec
	outputs      []compiledWinOutput
	outSchema    []eval.ColumnType
	prqlCols     []ir.Column
	inPRQLCols   []ir.Column
	explainStr   string
}

func compileWindowNode(n *plan.PhysicalWindow) (*compiledWindow, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: PhysicalWindow missing input", ErrInvalidArgument)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	inTypes := inNode.schema()
	inPRQL := inNode.prqlSchema()

	partKeyEvals := make([]*eval.ExprEvaluator, len(n.PartitionKeys))
	partKeyEnums := make([]int, len(n.PartitionKeys))
	for i, k := range n.PartitionKeys {
		ev, err := eval.NewExprEvaluator(k.Value, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		partKeyEvals[i] = ev
		partKeyEnums[i] = ev.OutputType().EnumID
	}

	var orderKeys []compiledSortKey
	if len(n.OrderBy) > 0 {
		orderKeys, err = compileSortKeys(n.OrderBy, inNode)
		if err != nil {
			return nil, err
		}
	}

	var aggCalls []plan.AggregateCall
	aggCallMap := make([]int, len(n.Calls))
	for i, c := range n.Calls {
		aggCallMap[i] = -1
		switch c.Func {
		case "std.row_number", "std.rank", "std.rank_dense",
			"std.first", "std.last", "std.lag", "std.lead":
		default:
			aggCallMap[i] = len(aggCalls)
			aggCalls = append(aggCalls, plan.AggregateCall(c))
		}
	}

	aggSpecs, _, _, err := compileAggSpecs(aggCalls, inTypes, inPRQL)
	if err != nil {
		return nil, err
	}

	calls := make([]compiledWinCall, len(n.Calls))
	for i, c := range n.Calls {
		switch c.Func {
		case "std.row_number":
			calls[i] = compiledWinCall{
				kind:    winRowNumber,
				outType: eval.ColumnType{Type: record.TypeInt, Nullable: false},
			}
		case "std.rank":
			calls[i] = compiledWinCall{
				kind:    winRank,
				outType: eval.ColumnType{Type: record.TypeInt, Nullable: false},
			}
		case "std.rank_dense":
			calls[i] = compiledWinCall{
				kind:    winRankDense,
				outType: eval.ColumnType{Type: record.TypeInt, Nullable: false},
			}
		case "std.first", "std.last":
			if len(c.Args) != 1 || c.Args[0].Value == nil {
				return nil, fmt.Errorf("%w: %s requires 1 argument", ErrInvalidArgument, c.Func)
			}
			ev, err := eval.NewExprEvaluator(c.Args[0].Value, inTypes, inPRQL)
			if err != nil {
				return nil, err
			}
			kind := winFirst
			if c.Func == "std.last" {
				kind = winLast
			}
			outT := ev.OutputType()
			outT.Nullable = true
			isDyn := exprIsDynamic(c.Args[0].Value, inPRQL) || outT.Type == record.TypeNull
			if isDyn {
				outT = eval.ColumnType{Type: record.TypeNull, Nullable: true, EnumID: outT.EnumID}
			}
			calls[i] = compiledWinCall{
				kind:      kind,
				argEval:   ev,
				enumID:    outT.EnumID,
				outType:   outT,
				isDynamic: isDyn,
			}
		case "std.lag", "std.lead":
			if len(c.Args) < 1 || len(c.Args) > 3 || c.Args[0].Value == nil {
				return nil, fmt.Errorf("%w: %s expects 1..3 arguments", ErrInvalidArgument, c.Func)
			}
			argEv, err := eval.NewExprEvaluator(c.Args[0].Value, inTypes, inPRQL)
			if err != nil {
				return nil, err
			}
			kind := winLag
			if c.Func == "std.lead" {
				kind = winLead
			}
			wc := compiledWinCall{
				kind:           kind,
				argEval:        argEv,
				hasConstOffset: true,
				constOffset:    1,
				outType:        argEv.OutputType(),
				isDynamic:      exprIsDynamic(c.Args[0].Value, inPRQL) || argEv.OutputType().Type == record.TypeNull,
			}
			wc.outType.Nullable = true
			wc.enumID = wc.outType.EnumID
			if len(c.Args) >= 2 && c.Args[1].Value != nil {
				if val, ok, err := eval.FoldConstant(c.Args[1].Value); err == nil && ok {
					if val.IsNull() || val.Type() != record.TypeInt || val.Int64() < 0 {
						return nil, fmt.Errorf(
							"%w: %s offset must be a non-negative integer",
							ErrInvalidArgument,
							c.Func,
						)
					}
					wc.constOffset = val.Int64()
				} else {
					offEv, err := eval.NewExprEvaluator(c.Args[1].Value, inTypes, inPRQL)
					if err != nil {
						return nil, err
					}
					wc.hasConstOffset = false
					wc.offsetEval = offEv
				}
			}
			if len(c.Args) == 3 && c.Args[2].Value != nil {
				defEv, err := eval.NewExprEvaluator(c.Args[2].Value, inTypes, inPRQL)
				if err != nil {
					return nil, err
				}
				wc.defEval = defEv
				dt := defEv.OutputType()
				if !exprIsDynamic(c.Args[2].Value, inPRQL) && dt.Type != record.TypeNull {
					if wc.isDynamic {
						wc.outType = dt
						wc.outType.Nullable = true
					} else if (wc.outType.Type == record.TypeInt && dt.Type == record.TypeFloat) ||
						(wc.outType.Type == record.TypeFloat && dt.Type == record.TypeInt) {
						wc.outType = eval.ColumnType{Type: record.TypeFloat, Nullable: true}
					}
				}
			}
			calls[i] = wc
		default:
			aIdx := aggCallMap[i]
			spec := aggSpecs[aIdx]
			isDyn := spec.outType.Type == record.TypeNull
			calls[i] = compiledWinCall{
				kind:      winAgg,
				aggIdx:    aIdx,
				enumID:    spec.enumID,
				outType:   spec.outType,
				isDynamic: isDyn,
			}
		}
	}

	outputs := make([]compiledWinOutput, len(n.Outputs))
	outSchema := make([]eval.ColumnType, len(n.Outputs))
	for i, o := range n.Outputs {
		switch {
		case o.InputCol >= 0:
			ct := inTypes[o.InputCol].Clone()
			isDyn := o.InputCol < len(inPRQL) &&
				(inPRQL[o.InputCol].Type == ir.TypeNull || inPRQL[o.InputCol].Type == ir.TypeUnknown)
			outputs[i] = compiledWinOutput{
				inputCol:  o.InputCol,
				callIdx:   -1,
				outType:   ct,
				isDynamic: isDyn,
			}
			outSchema[i] = ct
		case o.CallIdx >= 0:
			ct := calls[o.CallIdx].outType.Clone()
			outputs[i] = compiledWinOutput{
				inputCol:  -1,
				callIdx:   o.CallIdx,
				outType:   ct,
				isDynamic: calls[o.CallIdx].isDynamic,
			}
			outSchema[i] = ct
		default:
			ev, err := eval.NewExprEvaluator(o.ScalarExpr, inTypes, inPRQL)
			if err != nil {
				return nil, err
			}
			ct := ev.OutputType()
			isDyn := exprIsDynamic(o.ScalarExpr, inPRQL) || ct.Type == record.TypeNull
			if !eval.IsStorableColumnType(ct) {
				ct = eval.ColumnTypeFromPRQL(o.Column, nil)
			}
			outputs[i] = compiledWinOutput{
				inputCol:   -1,
				callIdx:    -1,
				scalarEval: ev,
				outType:    ct,
				isDynamic:  isDyn,
			}
			outSchema[i] = ct
		}
	}

	var frame *ir.WindowFrame
	if n.Frame != nil {
		cp := &ir.WindowFrame{Kind: n.Frame.Kind}
		if n.Frame.Start != nil {
			v := *n.Frame.Start
			cp.Start = &v
		}
		if n.Frame.End != nil {
			v := *n.Frame.End
			cp.End = &v
		}
		frame = cp
	}

	return &compiledWindow{
		input:        inNode,
		partKeyEvals: partKeyEvals,
		partKeyEnums: partKeyEnums,
		orderKeys:    orderKeys,
		frame:        frame,
		calls:        calls,
		aggSpecs:     aggSpecs,
		outputs:      outputs,
		outSchema:    fallbackStorableTypes(outSchema),
		prqlCols:     clonePRQLCols(n.OutputCols),
		inPRQLCols:   inPRQL,
		explainStr:   n.Explain(),
	}, nil
}

func (c *compiledWindow) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledWindow) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledWindow) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &windowOp{
		opBase:     newOpBase(env, c.outSchema, params),
		tmpl:       c,
		child:      child,
		partKeyBuf: make([]record.Value, len(c.partKeyEvals)),
	}, nil
}

type winRowRef struct {
	batchIdx int32
	rowIdx   int32
	seq      int64
}

type winPartition struct {
	keys     []record.Value
	hash     uint64
	next     int32
	rows     []winRowRef
	rowsCap  int
	memBytes int64
}

type windowOp struct {
	opBase
	tmpl            *compiledWindow
	child           Operator
	dataChunks      []*eval.Chunk
	inColTypes      []eval.ColumnType
	inColAllNull    []bool
	orderKeyVecs    [][]*eval.Vector
	callArgVecs     [][]*eval.Vector
	callOffsetVecs  [][]*eval.Vector
	callDefVecs     [][]*eval.Vector
	scalarOutVecs   [][]*eval.Vector
	partKeyBuf      []record.Value
	parts           []winPartition
	partBuckets     []int32
	partBucketMask  uint64
	partsReserved   int64
	bucketsReserved int64
	refsReserved    int64

	callDynTypes []eval.ColumnType
	outDynTypes  []eval.ColumnType
	outChunk     *eval.Chunk

	materialized bool
	childClosed  bool
	partPos      int
	rowPos       int

	// Per-partition incremental state during emission.
	curPartIdx        int
	curRank           int64
	curDenseRank      int64
	partAggDone       bool
	partBroadcast     []record.Value
	broadcastReserved int64
	runningAggs       []aggState
	runningUpTo       int
	nonNullEnd        int
	finiteStart       int
	finiteEnd         int
}

func (o *windowOp) releaseInputVecs() {
	if o.bucketsReserved > 0 && o.mem != nil {
		o.mem.Release(o.bucketsReserved)
	}
	o.bucketsReserved = 0
	o.partBuckets = nil
}

func (o *windowOp) releasePerPartState() {
	for i := range o.runningAggs {
		o.runningAggs[i].release(o.mem)
	}
	o.runningAggs = nil
	if o.broadcastReserved > 0 && o.mem != nil {
		o.mem.Release(o.broadcastReserved)
	}
	o.broadcastReserved = 0
	o.partBroadcast = nil
	o.partAggDone = false
	o.curPartIdx = -1
	o.runningUpTo = -1
}

func (o *windowOp) releaseStorage() {
	o.releasePerPartState()
	o.releaseInputVecs()
	for _, ov := range o.orderKeyVecs {
		closeVectorSlice(ov)
	}
	o.orderKeyVecs = nil
	for _, cv := range o.callArgVecs {
		closeVectorSlice(cv)
	}
	o.callArgVecs = nil
	for _, ov := range o.callOffsetVecs {
		closeVectorSlice(ov)
	}
	o.callOffsetVecs = nil
	for _, dv := range o.callDefVecs {
		closeVectorSlice(dv)
	}
	o.callDefVecs = nil
	for _, sv := range o.scalarOutVecs {
		closeVectorSlice(sv)
	}
	o.scalarOutVecs = nil
	for _, ch := range o.dataChunks {
		ch.Close()
	}
	o.dataChunks = nil
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	if o.mem != nil {
		if o.partsReserved > 0 {
			o.mem.Release(o.partsReserved)
		}
		if o.refsReserved > 0 {
			o.mem.Release(o.refsReserved)
		}
	}
	o.partsReserved = 0
	o.refsReserved = 0
	o.parts = nil
	o.inColTypes = nil
	o.inColAllNull = nil
	o.callDynTypes = nil
	o.outDynTypes = nil
}

func (o *windowOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.materialized = false
	o.childClosed = false
	o.partPos = 0
	o.rowPos = 0
	o.curPartIdx = -1
	return o.child.Open(ctx)
}

func (o *windowOp) growPartBuckets() error {
	newCap := winMinBuckets
	if len(o.partBuckets) > 0 {
		if len(o.partBuckets) > math.MaxInt/2 {
			return fmt.Errorf("%w: window partition bucket overflow", ErrMemoryLimitExceeded)
		}
		newCap = len(o.partBuckets) * 2
	}
	newBytes := int64(newCap) * 4
	if err := o.mem.Reallocate(o.bucketsReserved, newBytes); err != nil {
		return err
	}
	if newBytes > o.bucketsReserved {
		o.stats.AllocBytes += newBytes - o.bucketsReserved
	}
	o.bucketsReserved = newBytes

	buckets := make([]int32, newCap)
	for i := range buckets {
		buckets[i] = -1
	}
	mask := uint64(newCap - 1)
	for i := range o.parts {
		b := o.parts[i].hash & mask
		o.parts[i].next = buckets[b]
		buckets[b] = int32(i)
	}
	o.partBuckets = buckets
	o.partBucketMask = mask
	return nil
}

func (o *windowOp) findOrCreatePartition(keyVecs []*eval.Vector, row int) (int32, error) {
	if len(o.tmpl.partKeyEvals) == 0 {
		if len(o.parts) == 0 {
			if err := o.mem.Reserve(winPartBaseBytes); err != nil {
				return -1, err
			}
			o.partsReserved += winPartBaseBytes
			o.stats.AllocBytes += winPartBaseBytes
			o.parts = append(o.parts, winPartition{memBytes: winPartBaseBytes})
		}
		return 0, nil
	}

	h := winHashSeed
	for k, kv := range keyVecs {
		v := kv.GetValue(row)
		o.partKeyBuf[k] = v
		hv, err := valcmp.HashValue(h, v)
		if err != nil {
			return -1, err
		}
		h = hv
	}

	if len(o.partBuckets) > 0 {
		b := h & o.partBucketMask
		for pIdx := o.partBuckets[b]; pIdx >= 0; pIdx = o.parts[pIdx].next {
			if o.parts[pIdx].hash != h {
				continue
			}
			matched := true
			for k := range o.partKeyBuf {
				c, err := valcmp.CompareOrder(o.parts[pIdx].keys[k], o.partKeyBuf[k], valcmp.OrderOptions{
					NullsFirst:  true,
					LeftEnumID:  o.tmpl.partKeyEnums[k],
					RightEnumID: o.tmpl.partKeyEnums[k],
				})
				if err != nil {
					return -1, err
				}
				if c != 0 {
					matched = false
					break
				}
			}
			if matched {
				return pIdx, nil
			}
		}
	}

	if len(o.partBuckets) == 0 || (len(o.parts)+1)*2 > len(o.partBuckets) {
		if err := o.growPartBuckets(); err != nil {
			return -1, err
		}
	}

	clonedKeys := make([]record.Value, len(o.partKeyBuf))
	entryBytes := winPartBaseBytes + int64(len(clonedKeys))*winValueSlotBytes
	for k, v := range o.partKeyBuf {
		ck := v.Clone()
		clonedKeys[k] = ck
		entryBytes += valueHeapBytes(ck)
	}
	if err := o.mem.Reserve(entryBytes); err != nil {
		return -1, err
	}
	o.partsReserved += entryBytes
	o.stats.AllocBytes += entryBytes

	pIdx := int32(len(o.parts))
	b := h & o.partBucketMask
	o.parts = append(o.parts, winPartition{
		keys:     clonedKeys,
		hash:     h,
		next:     o.partBuckets[b],
		memBytes: entryBytes,
	})
	o.partBuckets[b] = pIdx
	return pIdx, nil
}

func (o *windowOp) appendPartitionRow(pIdx int32, ref winRowRef) error {
	p := &o.parts[pIdx]
	if len(p.rows) >= p.rowsCap {
		newCap := max(p.rowsCap*2, 8)
		delta := int64(newCap-p.rowsCap) * winRowRefSizeBytes
		if err := o.mem.Reserve(delta); err != nil {
			return err
		}
		o.refsReserved += delta
		o.stats.AllocBytes += delta
		grown := make([]winRowRef, len(p.rows), newCap)
		copy(grown, p.rows)
		p.rows = grown
		p.rowsCap = newCap
	}
	p.rows = append(p.rows, ref)
	return nil
}

func (o *windowOp) compareOrderRows(a, b winRowRef) (int, error) {
	ak := o.orderKeyVecs[a.batchIdx]
	bk := o.orderKeyVecs[b.batchIdx]
	for i, k := range o.tmpl.orderKeys {
		va := ak[i].GetValue(int(a.rowIdx))
		vb := bk[i].GetValue(int(b.rowIdx))
		c, err := valcmp.CompareOrder(va, vb, valcmp.OrderOptions{
			Desc:        k.desc,
			NullsFirst:  false,
			LeftEnumID:  k.enumID,
			RightEnumID: k.enumID,
		})
		if err != nil {
			return 0, err
		}
		if c != 0 {
			return c, nil
		}
	}
	return 0, nil
}

func (o *windowOp) materializeAndPartition(ctx context.Context) error {
	o.materialized = true
	o.callDynTypes = make([]eval.ColumnType, len(o.tmpl.calls))
	for i, c := range o.tmpl.calls {
		o.callDynTypes[i] = c.outType
	}
	inEvalCtx := o.evalContext(o.tmpl.inPRQLCols)
	var seq int64

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		inChunk, err := o.child.Next(ctx)
		if err != nil {
			return err
		}
		if inChunk == nil || inChunk.LogicalLen() == 0 {
			break
		}
		n := inChunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		if err := reconcileChunkTypes(
			inChunk,
			&o.inColTypes,
			&o.inColAllNull,
			func(col int, from, to eval.ColumnType) error {
				delta, mErr := migrateSortChunkColumn(o.dataChunks, col, from, to, o.mem)
				o.stats.AllocBytes += delta
				return mErr
			},
		); err != nil {
			return err
		}

		matChunk, err := eval.NewChunk(o.inColTypes, n, o.mem)
		if err != nil {
			return err
		}
		if err := compactChunkWithWidening(inChunk, matChunk, o.inColTypes); err != nil {
			matChunk.Close()
			return err
		}
		o.stats.AllocBytes += matChunk.EstimatedBytes()

		var pVecs []*eval.Vector
		if len(o.tmpl.partKeyEvals) > 0 {
			var pAlloc int64
			pVecs, pAlloc, err = evalKeyVectors(ctx, o.tmpl.partKeyEvals, matChunk, o.mem, inEvalCtx)
			if err != nil {
				matChunk.Close()
				return err
			}
			o.stats.AllocBytes += pAlloc
		}

		var oVecs []*eval.Vector
		if len(o.tmpl.orderKeys) > 0 {
			var oAlloc int64
			oVecs, oAlloc, err = evalSortKeyVectors(ctx, o.tmpl.orderKeys, matChunk, o.mem, inEvalCtx)
			if err != nil {
				closeVectorSlice(pVecs)
				matChunk.Close()
				return err
			}
			o.stats.AllocBytes += oAlloc
		}

		cArgVecs := make([]*eval.Vector, len(o.tmpl.calls))
		cOffVecs := make([]*eval.Vector, len(o.tmpl.calls))
		cDefVecs := make([]*eval.Vector, len(o.tmpl.calls))
		cleanupCallVecs := func() {
			closeVectorSlice(cArgVecs)
			closeVectorSlice(cOffVecs)
			closeVectorSlice(cDefVecs)
			closeVectorSlice(oVecs)
			closeVectorSlice(pVecs)
			matChunk.Close()
		}

		for ci, call := range o.tmpl.calls {
			var argEv *eval.ExprEvaluator
			if call.kind == winAgg {
				argEv = o.tmpl.aggSpecs[call.aggIdx].argEval
			} else {
				argEv = call.argEval
			}
			if argEv != nil {
				av, err := argEv.EvalBatch(ctx, matChunk, o.mem, inEvalCtx)
				if err != nil {
					cleanupCallVecs()
					return err
				}
				o.stats.AllocBytes += av.EstimatedBytes()
				cArgVecs[ci] = av
				if call.isDynamic {
					o.callDynTypes[ci] = unifyDynamicColumnType(o.callDynTypes[ci], record.NullValue(), false)
					for r := range n {
						if !av.IsNull(r) {
							o.callDynTypes[ci] = unifyDynamicColumnType(
								o.callDynTypes[ci],
								av.GetValue(r),
								o.callDynTypes[ci].Type == record.TypeNull,
							)
						}
					}
				}
			}
			if call.offsetEval != nil {
				ov, err := call.offsetEval.EvalBatch(ctx, matChunk, o.mem, inEvalCtx)
				if err != nil {
					cleanupCallVecs()
					return err
				}
				o.stats.AllocBytes += ov.EstimatedBytes()
				cOffVecs[ci] = ov
			}
			if call.defEval != nil {
				dv, err := call.defEval.EvalBatch(ctx, matChunk, o.mem, inEvalCtx)
				if err != nil {
					cleanupCallVecs()
					return err
				}
				o.stats.AllocBytes += dv.EstimatedBytes()
				cDefVecs[ci] = dv
				if call.isDynamic {
					for r := range n {
						if !dv.IsNull(r) {
							o.callDynTypes[ci] = unifyDynamicColumnType(
								o.callDynTypes[ci],
								dv.GetValue(r),
								o.callDynTypes[ci].Type == record.TypeNull,
							)
						}
					}
				}
			}
		}

		sVecs := make([]*eval.Vector, len(o.tmpl.outputs))
		for oi, out := range o.tmpl.outputs {
			if out.scalarEval == nil {
				continue
			}
			sv, err := out.scalarEval.EvalBatch(ctx, matChunk, o.mem, inEvalCtx)
			if err != nil {
				closeVectorSlice(sVecs)
				cleanupCallVecs()
				return err
			}
			o.stats.AllocBytes += sv.EstimatedBytes()
			sVecs[oi] = sv
		}

		batchIdx := int32(len(o.dataChunks))
		o.dataChunks = append(o.dataChunks, matChunk)
		o.orderKeyVecs = append(o.orderKeyVecs, oVecs)
		o.callArgVecs = append(o.callArgVecs, cArgVecs)
		o.callOffsetVecs = append(o.callOffsetVecs, cOffVecs)
		o.callDefVecs = append(o.callDefVecs, cDefVecs)
		o.scalarOutVecs = append(o.scalarOutVecs, sVecs)

		for r := range n {
			pIdx, err := o.findOrCreatePartition(pVecs, r)
			if err != nil {
				closeVectorSlice(pVecs)
				return err
			}
			if err := o.appendPartitionRow(pIdx, winRowRef{
				batchIdx: batchIdx,
				rowIdx:   int32(r),
				seq:      seq,
			}); err != nil {
				closeVectorSlice(pVecs)
				return err
			}
			seq++
		}
		closeVectorSlice(pVecs)
	}

	o.childClosed = true
	if err := o.child.Close(); err != nil {
		return err
	}

	// Partition key vectors and bucket table are no longer needed.
	o.releaseInputVecs()

	if len(o.parts) == 0 {
		o.releaseStorage()
		return nil
	}

	// Sort each partition stably by OrderBy.
	if len(o.tmpl.orderKeys) > 0 {
		var sortErr error
		for pi := range o.parts {
			rows := o.parts[pi].rows
			if len(rows) <= 1 {
				continue
			}
			slices.SortFunc(rows, func(a, b winRowRef) int {
				if sortErr != nil {
					return 0
				}
				c, err := o.compareOrderRows(a, b)
				if err != nil {
					sortErr = err
					return 0
				}
				if c != 0 {
					return c
				}
				return cmp.Compare(a.seq, b.seq)
			})
			if sortErr != nil {
				return sortErr
			}
		}
	}

	// Finalize concrete output ColumnTypes and allocate output Chunk.
	o.outDynTypes = make([]eval.ColumnType, len(o.tmpl.outputs))
	for i, out := range o.tmpl.outputs {
		switch {
		case out.inputCol >= 0:
			o.outDynTypes[i] = o.inColTypes[out.inputCol]
		case out.callIdx >= 0:
			o.outDynTypes[i] = o.callDynTypes[out.callIdx]
		default:
			o.outDynTypes[i] = out.outType
			if out.isDynamic {
				ct := eval.ColumnType{Type: record.TypeNull, Nullable: true, EnumID: out.outType.EnumID}
				for bIdx := range o.scalarOutVecs {
					sv := o.scalarOutVecs[bIdx][i]
					if sv == nil {
						continue
					}
					for r := range sv.Len() {
						if !sv.IsNull(r) {
							ct = unifyDynamicColumnType(ct, sv.GetValue(r), ct.Type == record.TypeNull)
						}
					}
				}
				o.outDynTypes[i] = ct
			}
		}
	}
	o.outDynTypes = fallbackStorableTypes(o.outDynTypes)

	totalRows := 0
	for pi := range o.parts {
		totalRows += len(o.parts[pi].rows)
	}
	outCh, err := eval.NewChunk(o.outDynTypes, min(totalRows, eval.DefaultBatchSize), o.mem)
	if err != nil {
		return err
	}
	o.outChunk = outCh
	o.stats.AllocBytes += outCh.EstimatedBytes()
	return nil
}

func (o *windowOp) Next(ctx context.Context) (*eval.Chunk, error) {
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
		if err := o.materializeAndPartition(ctx); err != nil {
			o.releaseStorage()
			if !o.childClosed {
				o.childClosed = true
				_ = o.child.Close()
			}
			return nil, err
		}
	}
	if o.partPos >= len(o.parts) {
		o.releaseStorage()
		return nil, nil
	}

	o.outChunk.Reset()
	for o.outChunk.Len < eval.DefaultBatchSize && o.partPos < len(o.parts) {
		p := &o.parts[o.partPos]
		if o.rowPos >= len(p.rows) {
			o.partPos++
			o.rowPos = 0
			continue
		}
		if o.curPartIdx != o.partPos {
			if err := o.preparePartition(o.partPos); err != nil {
				o.releaseStorage()
				return nil, err
			}
		}

		r := o.rowPos
		if r > 0 && len(o.tmpl.orderKeys) > 0 {
			c, err := o.compareOrderRows(p.rows[r-1], p.rows[r])
			if err != nil {
				o.releaseStorage()
				return nil, err
			}
			if c != 0 {
				o.curRank = int64(r + 1)
				o.curDenseRank++
			}
		}

		ref := p.rows[r]
		prevBytes := o.outChunk.EstimatedBytes()
		for oi, out := range o.tmpl.outputs {
			dst := o.outChunk.Cols[oi]
			switch {
			case out.inputCol >= 0:
				src := o.dataChunks[ref.batchIdx].Cols[out.inputCol]
				if err := copyOrWidenCell(src, int(ref.rowIdx), dst); err != nil {
					o.releaseStorage()
					return nil, err
				}
			case out.callIdx >= 0:
				val, err := o.evalWinCallAtRow(p, r, out.callIdx)
				if err != nil {
					o.releaseStorage()
					return nil, err
				}
				if err := appendAggCell(dst, val); err != nil {
					o.releaseStorage()
					return nil, err
				}
			default:
				src := o.scalarOutVecs[ref.batchIdx][oi]
				if err := copyOrWidenCell(src, int(ref.rowIdx), dst); err != nil {
					o.releaseStorage()
					return nil, err
				}
			}
		}
		o.outChunk.Len++
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		o.rowPos++
	}

	if o.outChunk.Len == 0 {
		o.releaseStorage()
		return nil, nil
	}
	o.stats.RowsOut += int64(o.outChunk.Len)
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *windowOp) Close() error {
	o.releaseStorage()
	o.closed = true
	if o.childClosed {
		return nil
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *windowOp) Children() []Operator { return []Operator{o.child} }
func (o *windowOp) Explain() ExplainNode {
	return o.buildExplain("Window", o.tmpl.explainStr, []Operator{o.child})
}

func (o *windowOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.materialized = false
	o.childClosed = false
	o.partPos = 0
	o.rowPos = 0
	return o.child.Rebind(params)
}
