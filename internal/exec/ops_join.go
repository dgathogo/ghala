package exec

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"
	"unsafe"

	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const (
	joinHashSeed           uint64 = 0x517cc1b727220a95
	hashJoinMinBuckets     int    = 16
	hashJoinEntrySizeBytes int64  = int64(unsafe.Sizeof(hashJoinEntry{}))
)

// ---------------------------------------------------------------------------
// Shared Join Compilation, RowView, Chunk Materialization & Widening Helpers
// ---------------------------------------------------------------------------

func validateJoinSide(side string) error {
	switch side {
	case prql.JoinInner, prql.JoinLeft, prql.JoinRight, prql.JoinFull, prql.JoinSemi, prql.JoinAnti:
		return nil
	default:
		return fmt.Errorf("%w: unsupported join side %q", ErrInvalidArgument, side)
	}
}

func joinOutColumnTypes(leftTypes, rightTypes []ColumnType, side string) []ColumnType {
	leftNull := side == prql.JoinRight || side == prql.JoinFull
	rightNull := side == prql.JoinLeft || side == prql.JoinFull

	outLen := len(leftTypes)
	if side != prql.JoinSemi && side != prql.JoinAnti {
		outLen += len(rightTypes)
	}
	out := make([]ColumnType, outLen)
	for i, lt := range leftTypes {
		ct := lt.clone()
		if leftNull {
			ct.Nullable = true
		}
		out[i] = ct
	}
	if side != prql.JoinSemi && side != prql.JoinAnti {
		for i, rt := range rightTypes {
			ct := rt.clone()
			if rightNull {
				ct.Nullable = true
			}
			out[len(leftTypes)+i] = ct
		}
	}
	return out
}

func joinPRQLSchema(leftCols, rightCols []prql.Column, side string) []prql.Column {
	out := clonePRQLCols(leftCols)
	if side == prql.JoinSemi || side == prql.JoinAnti {
		return out
	}
	return append(out, clonePRQLCols(rightCols)...)
}

type joinRowView struct {
	leftChunk  *Chunk
	leftPhys   int
	rightChunk *Chunk
	rightPhys  int
	leftCols   int
	rightCols  int
}

func (v *joinRowView) NumCols() int { return v.leftCols + v.rightCols }

func (v *joinRowView) Col(idx int) (record.Value, error) {
	if idx < 0 || idx >= v.leftCols+v.rightCols {
		return record.Value{}, ErrRowOutOfBounds
	}
	if idx < v.leftCols {
		if v.leftChunk == nil {
			return record.NullValue(), nil
		}
		return v.leftChunk.Cols[idx].GetValue(v.leftPhys), nil
	}
	if v.rightChunk == nil {
		return record.NullValue(), nil
	}
	return v.rightChunk.Cols[idx-v.leftCols].GetValue(v.rightPhys), nil
}

func evalJoinResidual(ev *ExprEvaluator, rv *joinRowView, evalCtx *EvalContext) (bool, error) {
	if ev == nil {
		return true, nil
	}
	evalCtx.Row = rv
	val, err := ev.evalRow(evalCtx)
	if err != nil {
		return false, err
	}
	tri, err := valToTriBool(val)
	if err != nil {
		return false, err
	}
	return tri.IsTrue(), nil
}

func copyOrWidenCell(src *Vector, phys int, dst *Vector) error {
	if src.ColumnType().Equal(dst.ColumnType()) {
		return src.CopyRowTo(phys, dst)
	}
	if src.IsNull(phys) {
		return dst.AppendNull()
	}
	if dst.Type() == record.TypeFloat && src.Type() == record.TypeInt {
		return dst.AppendValue(record.FloatValue(float64(src.Ints()[phys])))
	}
	return fmt.Errorf("%w: join column type mismatch (%v vs %v)", record.ErrTypeMismatch, src.Type(), dst.Type())
}

func appendJoinedRow(
	outChunk *Chunk,
	leftChunk *Chunk,
	leftPhys int,
	rightChunk *Chunk,
	rightPhys int,
	leftCols, rightCols int,
	includeRight bool,
) error {
	for c := range leftCols {
		if leftChunk == nil {
			if err := outChunk.Cols[c].AppendNull(); err != nil {
				return err
			}
			continue
		}
		if err := copyOrWidenCell(leftChunk.Cols[c], leftPhys, outChunk.Cols[c]); err != nil {
			return err
		}
	}
	if includeRight {
		for c := range rightCols {
			dst := outChunk.Cols[leftCols+c]
			if rightChunk == nil {
				if err := dst.AppendNull(); err != nil {
					return err
				}
				continue
			}
			if err := copyOrWidenCell(rightChunk.Cols[c], rightPhys, dst); err != nil {
				return err
			}
		}
	}
	outChunk.Len++
	return nil
}

func evalKeyVectors(
	ctx context.Context,
	evals []*ExprEvaluator,
	chunk *Chunk,
	mem *MemoryAccount,
	evalCtx *EvalContext,
) ([]*Vector, int64, error) {
	if len(evals) == 0 {
		return nil, 0, nil
	}
	vecs := make([]*Vector, len(evals))
	var alloc int64
	for i, ev := range evals {
		v, err := ev.EvalBatchWithContext(ctx, chunk, mem, evalCtx)
		if err != nil {
			for j := range i {
				vecs[j].Close()
			}
			return nil, 0, err
		}
		alloc += v.EstimatedBytes()
		vecs[i] = v
	}
	return vecs, alloc, nil
}

func closeVectorSlice(vecs []*Vector) {
	for _, v := range vecs {
		v.Close()
	}
}

func materializeJoinSide(
	ctx context.Context,
	op Operator,
	mem *MemoryAccount,
	keyEvals []*ExprEvaluator,
	evalCtx *EvalContext,
) (
	chunks []*Chunk,
	keyVecs [][]*Vector,
	colTypes []ColumnType,
	colAllNull []bool,
	totalRows int,
	rowsIn int64,
	allocBytes int64,
	err error,
) {
	cleanup := func() {
		for _, kv := range keyVecs {
			closeVectorSlice(kv)
		}
		for _, ch := range chunks {
			ch.Close()
		}
	}

	for {
		inChunk, nextErr := op.Next(ctx)
		if nextErr != nil {
			cleanup()
			return nil, nil, nil, nil, 0, rowsIn, allocBytes, nextErr
		}
		if inChunk == nil || inChunk.LogicalLen() == 0 {
			break
		}
		n := inChunk.LogicalLen()
		rowsIn += int64(n)

		if err := reconcileChunkTypes(
			inChunk,
			&colTypes,
			&colAllNull,
			func(col int, from, to ColumnType) error {
				delta, mErr := migrateSortChunkColumn(chunks, col, from, to, mem)
				allocBytes += delta
				return mErr
			},
		); err != nil {
			cleanup()
			return nil, nil, nil, nil, 0, rowsIn, allocBytes, err
		}

		matChunk, cErr := NewChunkWithMemory(colTypes, n, mem)
		if cErr != nil {
			cleanup()
			return nil, nil, nil, nil, 0, rowsIn, allocBytes, cErr
		}
		if cErr := compactChunkWithWidening(inChunk, matChunk, colTypes); cErr != nil {
			matChunk.Close()
			cleanup()
			return nil, nil, nil, nil, 0, rowsIn, allocBytes, cErr
		}
		allocBytes += matChunk.EstimatedBytes()

		kv, kAlloc, kErr := evalKeyVectors(ctx, keyEvals, inChunk, mem, evalCtx)
		if kErr != nil {
			matChunk.Close()
			cleanup()
			return nil, nil, nil, nil, 0, rowsIn, allocBytes, kErr
		}
		allocBytes += kAlloc

		chunks = append(chunks, matChunk)
		if len(keyEvals) > 0 {
			keyVecs = append(keyVecs, kv)
		}
		totalRows += n
	}
	return chunks, keyVecs, colTypes, colAllNull, totalRows, rowsIn, allocBytes, nil
}

func reconcileJoinOutChunk(
	outChunk **Chunk,
	leftTypes, rightTypes []ColumnType,
	side string,
	mem *MemoryAccount,
) (int64, error) {
	targetTypes := joinOutColumnTypes(leftTypes, rightTypes, side)
	if *outChunk == nil {
		ch, err := NewChunkWithMemory(targetTypes, DefaultBatchSize, mem)
		if err != nil {
			return 0, err
		}
		*outChunk = ch
		return ch.EstimatedBytes(), nil
	}
	cur := *outChunk
	var allocDelta int64
	for c, target := range targetTypes {
		curType := cur.Cols[c].ColumnType()
		if curType.Equal(target) {
			continue
		}
		if cur.Len == 0 {
			newVec, err := NewVectorWithMemory(target, DefaultBatchSize, mem)
			if err != nil {
				return allocDelta, err
			}
			oldBytes := cur.Cols[c].EstimatedBytes()
			newBytes := newVec.EstimatedBytes()
			cur.Cols[c].Close()
			cur.Cols[c] = newVec
			if newBytes > oldBytes {
				allocDelta += newBytes - oldBytes
			}
			continue
		}
		delta, err := migrateSortChunkColumn([]*Chunk{cur}, c, curType, target, mem)
		allocDelta += delta
		if err != nil {
			return allocDelta, err
		}
	}
	return allocDelta, nil
}

func effectiveLeftRightTypes(
	inChunk *Chunk,
	colTypes *[]ColumnType,
	colAllNull *[]bool,
	fallback []ColumnType,
) ([]ColumnType, error) {
	if inChunk != nil {
		if err := reconcileChunkTypes(inChunk, colTypes, colAllNull, nil); err != nil {
			return nil, err
		}
		return *colTypes, nil
	}
	if len(*colTypes) > 0 {
		return *colTypes, nil
	}
	return fallback, nil
}

// ---------------------------------------------------------------------------
// HashJoin Operator (WorkMem-bounded, 6 modes, BuildLeft support)
// ---------------------------------------------------------------------------

type compiledJoinKey struct {
	eval   *ExprEvaluator
	enumID int
}

type compiledHashJoin struct {
	left         compiledNode
	right        compiledNode
	side         string
	buildLeft    bool
	buildKeys    []compiledJoinKey
	probeKeys    []compiledJoinKey
	residualEval *ExprEvaluator
	outSchema    []ColumnType
	prqlCols     []prql.Column
	joinedPRQL   []prql.Column
	leftPRQL     []prql.Column
	rightPRQL    []prql.Column
	explainStr   string
}

func compileHashJoinNode(n *plan.PhysicalHashJoin) (*compiledHashJoin, error) {
	if n.Left == nil || n.Right == nil {
		return nil, fmt.Errorf("%w: HashJoin missing child", ErrInvalidArgument)
	}
	if err := validateJoinSide(n.Side); err != nil {
		return nil, err
	}
	if n.BuildLeft && n.Side != prql.JoinInner {
		return nil, fmt.Errorf("%w: HashJoin BuildLeft is only valid for inner join", ErrInvalidArgument)
	}
	if len(n.EquiKeys) == 0 {
		return nil, fmt.Errorf("%w: HashJoin requires at least one equi-key", ErrInvalidArgument)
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

	buildKeys := make([]compiledJoinKey, len(n.EquiKeys))
	probeKeys := make([]compiledJoinKey, len(n.EquiKeys))
	for i, kp := range n.EquiKeys {
		lEv, err := NewExprEvaluatorWithSchema(kp.LeftExpr, leftTypes, leftPRQL)
		if err != nil {
			return nil, err
		}
		rEv, err := NewExprEvaluatorWithSchema(kp.RightExpr, rightTypes, rightPRQL)
		if err != nil {
			return nil, err
		}
		lEnum := kp.LeftEnumID
		if lEnum == 0 {
			lEnum = lEv.OutputType().EnumID
		}
		rEnum := kp.RightEnumID
		if rEnum == 0 {
			rEnum = rEv.OutputType().EnumID
		}
		lKey := compiledJoinKey{eval: lEv, enumID: lEnum}
		rKey := compiledJoinKey{eval: rEv, enumID: rEnum}
		if n.BuildLeft {
			buildKeys[i] = lKey
			probeKeys[i] = rKey
		} else {
			buildKeys[i] = rKey
			probeKeys[i] = lKey
		}
	}

	joinedTypes := joinOutColumnTypes(leftTypes, rightTypes, prql.JoinInner)
	joinedPRQL := joinPRQLSchema(leftPRQL, rightPRQL, prql.JoinInner)

	var resEval *ExprEvaluator
	if n.Residual != nil {
		resEval, err = NewExprEvaluatorWithSchema(n.Residual, joinedTypes, joinedPRQL)
		if err != nil {
			return nil, err
		}
	}

	outCols := n.Columns
	if len(outCols) == 0 {
		outCols = joinPRQLSchema(leftPRQL, rightPRQL, n.Side)
	}
	return &compiledHashJoin{
		left:         leftNode,
		right:        rightNode,
		side:         n.Side,
		buildLeft:    n.BuildLeft,
		buildKeys:    buildKeys,
		probeKeys:    probeKeys,
		residualEval: resEval,
		outSchema:    joinOutColumnTypes(leftTypes, rightTypes, n.Side),
		prqlCols:     clonePRQLCols(outCols),
		joinedPRQL:   joinedPRQL,
		leftPRQL:     leftPRQL,
		rightPRQL:    rightPRQL,
		explainStr:   n.Explain(),
	}, nil
}

func (c *compiledHashJoin) schema() []ColumnType      { return c.outSchema }
func (c *compiledHashJoin) prqlSchema() []prql.Column { return c.prqlCols }

func (c *compiledHashJoin) instantiate(env *execEnv, params Params) (Operator, error) {
	lOp, err := c.left.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	rOp, err := c.right.instantiate(env, params)
	if err != nil {
		_ = lOp.Close()
		return nil, err
	}
	buildEvals := make([]*ExprEvaluator, len(c.buildKeys))
	probeEvals := make([]*ExprEvaluator, len(c.probeKeys))
	for i := range c.buildKeys {
		buildEvals[i] = c.buildKeys[i].eval
		probeEvals[i] = c.probeKeys[i].eval
	}
	return &hashJoinOp{
		opBase:          newOpBase(env, c.outSchema, params),
		tmpl:            c,
		left:            lOp,
		right:           rOp,
		buildEvals:      buildEvals,
		probeEvals:      probeEvals,
		probeKeyBuf:     make([]record.Value, len(c.probeKeys)),
		probeKeyNullBuf: make([]bool, len(c.probeKeys)),
	}, nil
}

type hashJoinEntry struct {
	batchIdx int32
	rowIdx   int32
	hash     uint64
	next     int32
}

type hashJoinOp struct {
	opBase
	tmpl *compiledHashJoin

	left        Operator
	right       Operator
	leftClosed  bool
	rightClosed bool

	buildEvals []*ExprEvaluator
	probeEvals []*ExprEvaluator

	// Materialized build side & hash table (all reserved in o.mem).
	buildChunks   []*Chunk
	buildKeyVecs  [][]*Vector
	buildColTypes []ColumnType
	buildAllNull  []bool
	entries       []hashJoinEntry
	buckets       []int32
	bucketMask    uint64
	matchedBuild  []bool
	tableReserved int64
	built         bool

	// Streaming probe state.
	probeChunk    *Chunk
	probeKeyVecs  []*Vector
	probeColTypes []ColumnType
	probeAllNull  []bool
	probePos      int
	probeEOF      bool

	curEntry        int32
	curHash         uint64
	curKeyNull      bool
	curMatched      bool
	probeKeyBuf     []record.Value
	probeKeyNullBuf []bool

	unmatchedPos int
	outChunk     *Chunk
	rv           joinRowView
}

func (o *hashJoinOp) buildSideOp() Operator {
	if o.tmpl.buildLeft {
		return o.left
	}
	return o.right
}

func (o *hashJoinOp) probeSideOp() Operator {
	if o.tmpl.buildLeft {
		return o.right
	}
	return o.left
}

func (o *hashJoinOp) closeBuildOp() error {
	if o.tmpl.buildLeft {
		if o.leftClosed {
			return nil
		}
		o.leftClosed = true
		return o.left.Close()
	}
	if o.rightClosed {
		return nil
	}
	o.rightClosed = true
	return o.right.Close()
}

func (o *hashJoinOp) closeProbeOp() error {
	if o.tmpl.buildLeft {
		if o.rightClosed {
			return nil
		}
		o.rightClosed = true
		return o.right.Close()
	}
	if o.leftClosed {
		return nil
	}
	o.leftClosed = true
	return o.left.Close()
}

func (o *hashJoinOp) releaseStorage() {
	closeVectorSlice(o.probeKeyVecs)
	o.probeKeyVecs = nil
	o.probeChunk = nil

	for _, kv := range o.buildKeyVecs {
		closeVectorSlice(kv)
	}
	o.buildKeyVecs = nil
	for _, ch := range o.buildChunks {
		ch.Close()
	}
	o.buildChunks = nil

	if o.tableReserved > 0 && o.mem != nil {
		o.mem.Release(o.tableReserved)
		o.tableReserved = 0
	}
	o.entries = nil
	o.buckets = nil
	o.matchedBuild = nil
	o.buildColTypes = nil
	o.buildAllNull = nil
	o.probeColTypes = nil
	o.probeAllNull = nil

	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
}

func (o *hashJoinOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.built = false
	o.leftClosed = false
	o.rightClosed = false
	o.probeEOF = false
	o.probePos = 0
	o.curEntry = -2
	o.unmatchedPos = 0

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

func nextPow2(n int) int {
	p := hashJoinMinBuckets
	for p < n {
		if p > math.MaxInt/2 {
			return p
		}
		p *= 2
	}
	return p
}

func hashCompositeRowKeys(keyVecs []*Vector, row int) (uint64, bool, error) {
	h := joinHashSeed
	for _, kv := range keyVecs {
		if kv.IsNull(row) {
			return 0, true, nil
		}
		hv, err := valcmp.HashValue(h, kv.GetValue(row))
		if err != nil {
			return 0, false, err
		}
		h = hv
	}
	return h, false, nil
}

func (o *hashJoinOp) buildHashTable(ctx context.Context) error {
	o.built = true
	buildPRQL := o.tmpl.rightPRQL
	if o.tmpl.buildLeft {
		buildPRQL = o.tmpl.leftPRQL
	}
	buildEvalCtx := o.evalContext(buildPRQL)

	chunks, keyVecs, colTypes, allNull, totalRows, rowsIn, alloc, err := materializeJoinSide(
		ctx, o.buildSideOp(), o.mem, o.buildEvals, buildEvalCtx,
	)
	o.stats.RowsIn += rowsIn
	o.stats.AllocBytes += alloc
	_ = o.closeBuildOp()
	if err != nil {
		o.releaseStorage()
		return err
	}
	o.buildChunks = chunks
	o.buildKeyVecs = keyVecs
	o.buildColTypes = colTypes
	o.buildAllNull = allNull

	if totalRows == 0 {
		if o.tmpl.side == prql.JoinInner || o.tmpl.side == prql.JoinSemi ||
			(o.tmpl.side == prql.JoinRight && !o.tmpl.buildLeft) {
			o.probeEOF = true
			_ = o.closeProbeOp()
		}
		return nil
	}

	numBuckets := nextPow2(totalRows * 2)
	needMatched := o.tmpl.side == prql.JoinRight || o.tmpl.side == prql.JoinFull
	tableBytes := int64(totalRows)*hashJoinEntrySizeBytes + int64(numBuckets)*4
	if needMatched {
		tableBytes += int64(totalRows)
	}
	if err := o.mem.Reserve(tableBytes); err != nil {
		o.releaseStorage()
		return err
	}
	o.tableReserved = tableBytes
	o.stats.AllocBytes += tableBytes

	o.entries = make([]hashJoinEntry, 0, totalRows)
	o.buckets = make([]int32, numBuckets)
	for i := range o.buckets {
		o.buckets[i] = -1
	}
	o.bucketMask = uint64(numBuckets - 1)
	if needMatched {
		o.matchedBuild = make([]bool, totalRows)
	}

	for bi, ch := range o.buildChunks {
		bKeys := o.buildKeyVecs[bi]
		for r := range ch.Len {
			h, hasNull, err := hashCompositeRowKeys(bKeys, r)
			if err != nil {
				o.releaseStorage()
				return err
			}
			idx := int32(len(o.entries))
			entry := hashJoinEntry{
				batchIdx: int32(bi),
				rowIdx:   int32(r),
				hash:     h,
				next:     -1,
			}
			if !hasNull {
				b := h & o.bucketMask
				entry.next = o.buckets[b]
				o.buckets[b] = idx
			}
			o.entries = append(o.entries, entry)
		}
	}
	return nil
}

func (o *hashJoinOp) ensureOutChunkForProbe(probeChunk *Chunk) error {
	var lTypes, rTypes []ColumnType
	if o.tmpl.buildLeft {
		var err error
		lTypes, err = effectiveLeftRightTypes(nil, &o.buildColTypes, &o.buildAllNull, o.tmpl.left.schema())
		if err != nil {
			return err
		}
		rTypes, err = effectiveLeftRightTypes(probeChunk, &o.probeColTypes, &o.probeAllNull, o.tmpl.right.schema())
		if err != nil {
			return err
		}
	} else {
		var err error
		lTypes, err = effectiveLeftRightTypes(probeChunk, &o.probeColTypes, &o.probeAllNull, o.tmpl.left.schema())
		if err != nil {
			return err
		}
		rTypes, err = effectiveLeftRightTypes(nil, &o.buildColTypes, &o.buildAllNull, o.tmpl.right.schema())
		if err != nil {
			return err
		}
	}
	delta, err := reconcileJoinOutChunk(&o.outChunk, lTypes, rTypes, o.tmpl.side, o.mem)
	o.stats.AllocBytes += delta
	return err
}

func (o *hashJoinOp) initProbeRow() error {
	h := joinHashSeed
	hasNull := false
	for i, kv := range o.probeKeyVecs {
		if kv.IsNull(o.probePos) {
			o.probeKeyNullBuf[i] = true
			hasNull = true
			continue
		}
		o.probeKeyNullBuf[i] = false
		v := kv.GetValue(o.probePos)
		o.probeKeyBuf[i] = v
		hv, err := valcmp.HashValue(h, v)
		if err != nil {
			return err
		}
		h = hv
	}
	o.curKeyNull = hasNull
	o.curMatched = false
	if hasNull || len(o.buckets) == 0 {
		o.curEntry = -1
		return nil
	}
	o.curHash = h
	o.curEntry = o.buckets[h&o.bucketMask]
	return nil
}

func (o *hashJoinOp) checkBuildEntryMatch(eIdx int32, evalCtx *EvalContext) (bool, error) {
	e := o.entries[eIdx]
	if e.hash != o.curHash {
		return false, nil
	}
	bKeys := o.buildKeyVecs[e.batchIdx]
	for i, bk := range bKeys {
		if bk.IsNull(int(e.rowIdx)) || o.probeKeyNullBuf[i] {
			return false, nil
		}
		eq, err := valcmp.Equal3VLWithOptions(
			o.probeKeyBuf[i],
			bk.GetValue(int(e.rowIdx)),
			valcmp.CompareOptions{
				LeftEnumID:  o.tmpl.probeKeys[i].enumID,
				RightEnumID: o.tmpl.buildKeys[i].enumID,
			},
		)
		if err != nil {
			return false, err
		}
		if eq != valcmp.TriTrue {
			return false, nil
		}
	}
	if o.tmpl.residualEval == nil {
		return true, nil
	}
	o.setJoinRowView(o.probeChunk, o.probeChunk.RowIndex(o.probePos), o.buildChunks[e.batchIdx], int(e.rowIdx))
	return evalJoinResidual(o.tmpl.residualEval, &o.rv, evalCtx)
}

func (o *hashJoinOp) setJoinRowView(probeCh *Chunk, probePhys int, buildCh *Chunk, buildPhys int) {
	if o.tmpl.buildLeft {
		o.rv.leftChunk = buildCh
		o.rv.leftPhys = buildPhys
		o.rv.rightChunk = probeCh
		o.rv.rightPhys = probePhys
	} else {
		o.rv.leftChunk = probeCh
		o.rv.leftPhys = probePhys
		o.rv.rightChunk = buildCh
		o.rv.rightPhys = buildPhys
	}
	o.rv.leftCols = len(o.tmpl.left.schema())
	o.rv.rightCols = len(o.tmpl.right.schema())
}

func (o *hashJoinOp) emitPairRow(probeCh *Chunk, probePhys int, buildCh *Chunk, buildPhys int) error {
	includeRight := o.tmpl.side != prql.JoinSemi && o.tmpl.side != prql.JoinAnti
	lCols := len(o.tmpl.left.schema())
	rCols := len(o.tmpl.right.schema())
	if o.tmpl.buildLeft {
		return appendJoinedRow(o.outChunk, buildCh, buildPhys, probeCh, probePhys, lCols, rCols, includeRight)
	}
	return appendJoinedRow(o.outChunk, probeCh, probePhys, buildCh, buildPhys, lCols, rCols, includeRight)
}

func (o *hashJoinOp) Next(ctx context.Context) (*Chunk, error) {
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
	if !o.built {
		if err := o.buildHashTable(ctx); err != nil {
			return nil, err
		}
	}

	probePRQL := o.tmpl.leftPRQL
	if o.tmpl.buildLeft {
		probePRQL = o.tmpl.rightPRQL
	}
	probeEvalCtx := o.evalContext(probePRQL)
	resEvalCtx := o.evalContext(o.tmpl.joinedPRQL)

	for !o.probeEOF {
		if o.outChunk != nil {
			o.outChunk.Reset()
		}
		if err := o.pumpProbeBatch(ctx, probeEvalCtx, resEvalCtx); err != nil {
			o.releaseStorage()
			return nil, err
		}
		if o.outChunk != nil && o.outChunk.Len > 0 {
			o.stats.RowsOut += int64(o.outChunk.Len)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}

	if o.tmpl.side == prql.JoinRight || o.tmpl.side == prql.JoinFull {
		if err := o.ensureOutChunkForProbe(nil); err != nil {
			o.releaseStorage()
			return nil, err
		}
		o.outChunk.Reset()
		prevBytes := o.outChunk.EstimatedBytes()
		for o.unmatchedPos < len(o.entries) && o.outChunk.Len < DefaultBatchSize {
			if !o.matchedBuild[o.unmatchedPos] {
				e := o.entries[o.unmatchedPos]
				if err := o.emitPairRow(nil, 0, o.buildChunks[e.batchIdx], int(e.rowIdx)); err != nil {
					addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
					o.releaseStorage()
					return nil, err
				}
			}
			o.unmatchedPos++
		}
		addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
		if o.outChunk.Len > 0 {
			o.stats.RowsOut += int64(o.outChunk.Len)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}

	o.releaseStorage()
	return nil, nil
}

func (o *hashJoinOp) pumpProbeBatch(ctx context.Context, probeEvalCtx, resEvalCtx *EvalContext) error {
	for {
		if o.probeChunk == nil || o.probePos >= o.probeChunk.LogicalLen() {
			closeVectorSlice(o.probeKeyVecs)
			o.probeKeyVecs = nil
			o.probeChunk = nil

			ch, err := o.probeSideOp().Next(ctx)
			if err != nil {
				return err
			}
			if ch == nil || ch.LogicalLen() == 0 {
				o.probeEOF = true
				_ = o.closeProbeOp()
				return nil
			}
			o.stats.RowsIn += int64(ch.LogicalLen())
			if err := o.ensureOutChunkForProbe(ch); err != nil {
				return err
			}
			kv, kAlloc, err := evalKeyVectors(ctx, o.probeEvals, ch, o.mem, probeEvalCtx)
			if err != nil {
				return err
			}
			o.stats.AllocBytes += kAlloc
			o.probeChunk = ch
			o.probeKeyVecs = kv
			o.probePos = 0
			o.curEntry = -2
		}

		prevBytes := o.outChunk.EstimatedBytes()
		for o.probePos < o.probeChunk.LogicalLen() {
			if o.curEntry == -2 {
				if err := o.initProbeRow(); err != nil {
					addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
					return err
				}
			}
			probePhys := o.probeChunk.RowIndex(o.probePos)
			for o.curEntry >= 0 {
				eIdx := o.curEntry
				next := o.entries[eIdx].next
				matched, err := o.checkBuildEntryMatch(eIdx, resEvalCtx)
				if err != nil {
					addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
					return err
				}
				if !matched {
					o.curEntry = next
					continue
				}
				o.curMatched = true
				if o.matchedBuild != nil {
					o.matchedBuild[eIdx] = true
				}
				switch o.tmpl.side {
				case prql.JoinSemi, prql.JoinAnti:
					if o.tmpl.side == prql.JoinSemi {
						if err := o.emitPairRow(o.probeChunk, probePhys, nil, 0); err != nil {
							addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
							return err
						}
					}
					o.curEntry = -1
				default:
					e := o.entries[eIdx]
					if err := o.emitPairRow(
						o.probeChunk,
						probePhys,
						o.buildChunks[e.batchIdx],
						int(e.rowIdx),
					); err != nil {
						addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
						return err
					}
					o.curEntry = next
					if o.outChunk.Len >= DefaultBatchSize {
						addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
						return nil
					}
				}
			}

			if !o.curMatched {
				switch o.tmpl.side {
				case prql.JoinLeft, prql.JoinFull, prql.JoinAnti:
					if err := o.emitPairRow(o.probeChunk, probePhys, nil, 0); err != nil {
						addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
						return err
					}
				}
			}
			o.probePos++
			o.curEntry = -2
			if o.outChunk.Len >= DefaultBatchSize {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				return nil
			}
		}
		addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
	}
}

func (o *hashJoinOp) Close() error {
	o.releaseStorage()
	o.closed = true
	var firstErr error
	if err := o.closeBuildOp(); err != nil {
		firstErr = err
	}
	if err := o.closeProbeOp(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (o *hashJoinOp) Schema() []ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *hashJoinOp) Children() []Operator { return []Operator{o.left, o.right} }
func (o *hashJoinOp) Explain() ExplainNode {
	return o.buildExplain("HashJoin", o.tmpl.explainStr, []Operator{o.left, o.right})
}
func (o *hashJoinOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *hashJoinOp) Rebind(params Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.built = false
	o.leftClosed = false
	o.rightClosed = false
	o.probeEOF = false
	o.probePos = 0
	o.curEntry = -2
	o.unmatchedPos = 0
	var firstErr error
	if err := o.left.Rebind(params); err != nil {
		firstErr = err
	}
	if err := o.right.Rebind(params); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// ---------------------------------------------------------------------------
// IndexNestedLoopJoin Operator (16-frame pin-safe per-row lookup)
// ---------------------------------------------------------------------------

type compiledIndexNestedLoopJoin struct {
	left         compiledNode
	right        compiledNode
	side         string
	lookupEvals  []*ExprEvaluator
	paramOffset  int
	residualEval *ExprEvaluator
	outSchema    []ColumnType
	prqlCols     []prql.Column
	joinedPRQL   []prql.Column
	leftPRQL     []prql.Column
	explainStr   string
}

func compileIndexNestedLoopJoinNode(
	n *plan.PhysicalIndexNestedLoopJoin,
) (*compiledIndexNestedLoopJoin, error) {
	if n.Left == nil || n.Right == nil {
		return nil, fmt.Errorf("%w: IndexNestedLoopJoin missing child", ErrInvalidArgument)
	}
	if n.Side != prql.JoinInner && n.Side != prql.JoinLeft &&
		n.Side != prql.JoinSemi && n.Side != prql.JoinAnti {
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

	lookupEvals := make([]*ExprEvaluator, len(n.LookupKeys))
	for i, lk := range n.LookupKeys {
		ev, err := NewExprEvaluatorWithSchema(lk, leftTypes, leftPRQL)
		if err != nil {
			return nil, err
		}
		lookupEvals[i] = ev
	}

	joinedTypes := joinOutColumnTypes(leftTypes, rightTypes, prql.JoinInner)
	joinedPRQL := joinPRQLSchema(leftPRQL, rightPRQL, prql.JoinInner)

	var resEval *ExprEvaluator
	if n.Residual != nil {
		resEval, err = NewExprEvaluatorWithSchema(n.Residual, joinedTypes, joinedPRQL)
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

func (c *compiledIndexNestedLoopJoin) schema() []ColumnType      { return c.outSchema }
func (c *compiledIndexNestedLoopJoin) prqlSchema() []prql.Column { return c.prqlCols }

func (c *compiledIndexNestedLoopJoin) instantiate(env *execEnv, params Params) (Operator, error) {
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
	rightParams := make(Params, bufLen)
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
	rightParams Params

	leftChunk    *Chunk
	leftVecs     []*Vector
	leftColTypes []ColumnType
	leftAllNull  []bool
	leftPos      int
	leftEOF      bool

	probeActive   bool
	probeMatched  bool
	rightChunk    *Chunk
	rightColTypes []ColumnType
	rightAllNull  []bool
	rightPos      int

	outChunk *Chunk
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

func (o *indexNestedLoopJoinOp) ensureOutChunk(lCh, rCh *Chunk) error {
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

func (o *indexNestedLoopJoinOp) emitINLJRow(lCh *Chunk, lPhys int, rCh *Chunk, rPhys int) error {
	includeRight := o.tmpl.side != prql.JoinSemi && o.tmpl.side != prql.JoinAnti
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

func (o *indexNestedLoopJoinOp) Next(ctx context.Context) (*Chunk, error) {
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
		if o.outChunk != nil && o.outChunk.Len >= DefaultBatchSize {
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

func (o *indexNestedLoopJoinOp) pumpINLJLeftBatch(ctx context.Context, resEvalCtx *EvalContext) error {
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
				if o.tmpl.side == prql.JoinLeft || o.tmpl.side == prql.JoinAnti {
					if err := o.emitINLJRow(o.leftChunk, lPhys, nil, 0); err != nil {
						return err
					}
				}
				o.leftPos++
				if o.outChunk.Len >= DefaultBatchSize {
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
					if !o.probeMatched && (o.tmpl.side == prql.JoinLeft || o.tmpl.side == prql.JoinAnti) {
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
				case prql.JoinSemi, prql.JoinAnti:
					if o.tmpl.side == prql.JoinSemi {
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
					if o.outChunk.Len >= DefaultBatchSize {
						return nil
					}
				}
				if !o.probeActive {
					break
				}
			}
		}

		if o.outChunk.Len >= DefaultBatchSize {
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

func (o *indexNestedLoopJoinOp) Schema() []ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *indexNestedLoopJoinOp) Children() []Operator { return []Operator{o.left, o.right} }
func (o *indexNestedLoopJoinOp) Explain() ExplainNode {
	return o.buildExplain("IndexNestedLoopJoin", o.tmpl.explainStr, []Operator{o.left, o.right})
}
func (o *indexNestedLoopJoinOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *indexNestedLoopJoinOp) Rebind(params Params) error {
	o.releaseStorage()
	_ = o.closeRight()
	o.params = slices.Clone(params)
	bufLen := max(len(params), o.tmpl.paramOffset) + len(o.tmpl.lookupEvals)
	o.rightParams = make(Params, bufLen)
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
	residualEval *ExprEvaluator
	outSchema    []ColumnType
	prqlCols     []prql.Column
	joinedPRQL   []prql.Column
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
	joinedTypes := joinOutColumnTypes(leftTypes, rightTypes, prql.JoinInner)
	joinedPRQL := joinPRQLSchema(leftPRQL, rightPRQL, prql.JoinInner)

	var resEval *ExprEvaluator
	if n.Residual != nil {
		resEval, err = NewExprEvaluatorWithSchema(n.Residual, joinedTypes, joinedPRQL)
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

func (c *compiledNestedLoopJoin) schema() []ColumnType      { return c.outSchema }
func (c *compiledNestedLoopJoin) prqlSchema() []prql.Column { return c.prqlCols }

func (c *compiledNestedLoopJoin) instantiate(env *execEnv, params Params) (Operator, error) {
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

	rightChunks     []*Chunk
	rightColTypes   []ColumnType
	rightAllNull    []bool
	totalRight      int
	matchedRight    []bool
	matchedReserved int64
	materialized    bool

	leftChunk    *Chunk
	leftColTypes []ColumnType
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
	outChunk     *Chunk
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
		if o.tmpl.side == prql.JoinInner || o.tmpl.side == prql.JoinRight || o.tmpl.side == prql.JoinSemi {
			o.leftEOF = true
			_ = o.closeLeft()
		}
		return nil
	}

	if o.tmpl.side == prql.JoinRight || o.tmpl.side == prql.JoinFull {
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

func (o *nestedLoopJoinOp) ensureOutChunk(lCh *Chunk) error {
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

func (o *nestedLoopJoinOp) emitNLJRow(lCh *Chunk, lPhys int, rCh *Chunk, rPhys int) error {
	includeRight := o.tmpl.side != prql.JoinSemi && o.tmpl.side != prql.JoinAnti
	lCols := len(o.tmpl.left.schema())
	rCols := len(o.tmpl.right.schema())
	prevBytes := o.outChunk.EstimatedBytes()
	err := appendJoinedRow(o.outChunk, lCh, lPhys, rCh, rPhys, lCols, rCols, includeRight)
	if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
		o.stats.AllocBytes += curBytes - prevBytes
	}
	return err
}

func (o *nestedLoopJoinOp) Next(ctx context.Context) (*Chunk, error) {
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

	if o.tmpl.side == prql.JoinRight || o.tmpl.side == prql.JoinFull {
		if err := o.ensureOutChunk(nil); err != nil {
			o.releaseStorage()
			return nil, err
		}
		o.outChunk.Reset()
		for o.unmBatch < len(o.rightChunks) && o.outChunk.Len < DefaultBatchSize {
			ch := o.rightChunks[o.unmBatch]
			for o.unmRow < ch.Len && o.outChunk.Len < DefaultBatchSize {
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

func (o *nestedLoopJoinOp) pumpNLJLeft(ctx context.Context, resEvalCtx *EvalContext) error {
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
					case prql.JoinSemi, prql.JoinAnti:
						if o.tmpl.side == prql.JoinSemi {
							if err := o.emitNLJRow(o.leftChunk, lPhys, nil, 0); err != nil {
								return err
							}
						}
						doneEarly = true
					default:
						if err := o.emitNLJRow(o.leftChunk, lPhys, rCh, rRow); err != nil {
							return err
						}
						if o.outChunk.Len >= DefaultBatchSize {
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
				case prql.JoinLeft, prql.JoinFull, prql.JoinAnti:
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
			if o.outChunk.Len >= DefaultBatchSize {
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

func (o *nestedLoopJoinOp) Schema() []ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *nestedLoopJoinOp) Children() []Operator { return []Operator{o.left, o.right} }
func (o *nestedLoopJoinOp) Explain() ExplainNode {
	return o.buildExplain("NestedLoopJoin", o.tmpl.explainStr, []Operator{o.left, o.right})
}
func (o *nestedLoopJoinOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *nestedLoopJoinOp) Rebind(params Params) error {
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
