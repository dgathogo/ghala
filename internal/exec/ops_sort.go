package exec

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

// ---------------------------------------------------------------------------
// Shared SortKey helper for Sort and TopN
// ---------------------------------------------------------------------------

type compiledSortKey struct {
	eval         *eval.ExprEvaluator
	desc         bool
	enumID       int
	directColIdx int
}

func compileSortKeys(fields []ir.SortField, inNode compiledNode) ([]compiledSortKey, error) {
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: sort requires at least one key", ErrInvalidArgument)
	}
	inTypes := inNode.schema()
	inPRQL := inNode.prqlSchema()
	keys := make([]compiledSortKey, len(fields))
	for i, sf := range fields {
		if sf.Expr == nil {
			return nil, fmt.Errorf("%w: sort key %d has nil expression", ErrInvalidArgument, i)
		}
		ev, err := eval.NewExprEvaluator(sf.Expr, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		keys[i] = compiledSortKey{
			eval:         ev,
			desc:         sf.Desc,
			enumID:       ev.OutputType().EnumID,
			directColIdx: eval.DirectColIndex(ev),
		}
	}
	return keys, nil
}

func evalSortKeyVectors(
	ctx context.Context,
	keys []compiledSortKey,
	chunk *eval.Chunk,
	mem *eval.MemoryAccount,
	evalCtx *eval.EvalContext,
) ([]*eval.Vector, int64, error) {
	vecs := make([]*eval.Vector, len(keys))
	var alloc int64
	for i, k := range keys {
		v, err := k.eval.EvalBatch(ctx, chunk, mem, evalCtx)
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

func evalComputedSortKeyVectors(
	ctx context.Context,
	keys []compiledSortKey,
	chunk *eval.Chunk,
	mem *eval.MemoryAccount,
	evalCtx *eval.EvalContext,
) ([]*eval.Vector, int64, error) {
	hasComputed := false
	for _, k := range keys {
		if k.directColIdx < 0 {
			hasComputed = true
			break
		}
	}
	if !hasComputed {
		return nil, 0, nil
	}
	vecs := make([]*eval.Vector, len(keys))
	var alloc int64
	for i, k := range keys {
		if k.directColIdx >= 0 {
			continue
		}
		v, err := k.eval.EvalBatch(ctx, chunk, mem, evalCtx)
		if err != nil {
			for j := range i {
				if vecs[j] != nil {
					vecs[j].Close()
				}
			}
			return nil, 0, err
		}
		alloc += v.EstimatedBytes()
		vecs[i] = v
	}
	return vecs, alloc, nil
}

func closeSortKeyVectors(vecs []*eval.Vector) {
	for _, v := range vecs {
		if v != nil {
			v.Close()
		}
	}
}

// ---------------------------------------------------------------------------
// Sort Operator (WorkMem-bounded)
// ---------------------------------------------------------------------------

type compiledSort struct {
	input      compiledNode
	keys       []compiledSortKey
	inPRQLCols []ir.Column
	explainStr string
}

func compileSortNode(n *plan.PhysicalSort) (*compiledSort, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: Sort missing input", ErrInvalidArgument)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	keys, err := compileSortKeys(n.OrderBy, inNode)
	if err != nil {
		return nil, err
	}
	return &compiledSort{
		input:      inNode,
		keys:       keys,
		inPRQLCols: inNode.prqlSchema(),
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledSort) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledSort) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledSort) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &sortOp{
		opBase: newOpBase(env, c.input.schema(), params),
		tmpl:   c,
		child:  child,
	}, nil
}

type sortRowRef struct {
	batchIdx int32
	rowIdx   int32
	seq      int64
}

type sortOp struct {
	opBase
	tmpl         *compiledSort
	child        Operator
	dataChunks   []*eval.Chunk
	keyVecs      [][]*eval.Vector
	refs         []sortRowRef
	refsReserved int64
	colTypes     []eval.ColumnType
	colAllNull   []bool
	outChunk     *eval.Chunk
	emitPos      int
	materialized bool
	childClosed  bool
}

func (o *sortOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.emitPos = 0
	o.materialized = false
	o.childClosed = false
	return o.child.Open(ctx)
}

func (o *sortOp) releaseKeys() {
	for _, kv := range o.keyVecs {
		closeSortKeyVectors(kv)
	}
	o.keyVecs = nil
}

func (o *sortOp) releaseStorage() {
	o.releaseKeys()
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	for _, c := range o.dataChunks {
		c.Close()
	}
	o.dataChunks = nil
	if o.refsReserved > 0 && o.mem != nil {
		o.mem.Release(o.refsReserved)
		o.refsReserved = 0
	}
	o.refs = nil
	o.colTypes = nil
	o.colAllNull = nil
}

func chunkColHasNonNull(ch *eval.Chunk, col int) bool {
	vec := ch.Cols[col]
	n := ch.LogicalLen()
	for i := range n {
		if !vec.IsNull(ch.RowIndex(i)) {
			return true
		}
	}
	return false
}

func reconcileChunkTypes(
	inChunk *eval.Chunk,
	colTypes *[]eval.ColumnType,
	colAllNull *[]bool,
	onMigrate func(col int, from, to eval.ColumnType) error,
) error {
	if *colTypes == nil {
		types := make([]eval.ColumnType, len(inChunk.Cols))
		allNull := make([]bool, len(inChunk.Cols))
		for i, col := range inChunk.Cols {
			types[i] = col.ColumnType()
			allNull[i] = !chunkColHasNonNull(inChunk, i)
		}
		*colTypes = types
		*colAllNull = allNull
		return nil
	}
	if len(inChunk.Cols) != len(*colTypes) {
		return fmt.Errorf("%w: got %d columns, want %d", record.ErrSchemaMismatch, len(inChunk.Cols), len(*colTypes))
	}
	for i, col := range inChunk.Cols {
		cur := (*colTypes)[i]
		inc := col.ColumnType()
		hasNonNull := chunkColHasNonNull(inChunk, i)
		if cur.Equal(inc) {
			if hasNonNull {
				(*colAllNull)[i] = false
			}
			continue
		}
		if (*colAllNull)[i] {
			if !hasNonNull {
				continue
			}
			if onMigrate != nil {
				if err := onMigrate(i, cur, inc); err != nil {
					return err
				}
			}
			(*colTypes)[i] = inc
			(*colAllNull)[i] = false
			continue
		}
		if !hasNonNull {
			continue
		}
		if cur.Type == record.TypeInt && inc.Type == record.TypeFloat {
			if onMigrate != nil {
				if err := onMigrate(i, cur, inc); err != nil {
					return err
				}
			}
			(*colTypes)[i] = inc
			continue
		}
		if cur.Type == record.TypeFloat && inc.Type == record.TypeInt {
			continue
		}
		return fmt.Errorf("%w: column %d type mismatch (%v vs %v)", record.ErrTypeMismatch, i, cur.Type, inc.Type)
	}
	return nil
}

func migrateSortChunkColumn(
	chunks []*eval.Chunk,
	col int,
	from, to eval.ColumnType,
	mem *eval.MemoryAccount,
) (int64, error) {
	var allocDelta int64
	for _, ch := range chunks {
		oldVec := ch.Cols[col]
		n := oldVec.Len()
		newVec, err := eval.NewVector(to, max(n, 1), mem)
		if err != nil {
			return allocDelta, err
		}
		if err := populateMigratedSortVec(oldVec, newVec, n, from, to); err != nil {
			newVec.Close()
			return allocDelta, err
		}
		oldBytes := oldVec.EstimatedBytes()
		newBytes := newVec.EstimatedBytes()
		ch.Cols[col] = newVec
		oldVec.Close()
		if newBytes > oldBytes {
			allocDelta += newBytes - oldBytes
		}
	}
	return allocDelta, nil
}

func populateMigratedSortVec(oldVec, newVec *eval.Vector, n int, from, to eval.ColumnType) error {
	if from.Type == record.TypeInt && to.Type == record.TypeFloat {
		ints := oldVec.Ints()
		for r := range n {
			if oldVec.IsNull(r) {
				if err := newVec.AppendNull(); err != nil {
					return err
				}
				continue
			}
			if err := newVec.AppendValue(record.FloatValue(float64(ints[r]))); err != nil {
				return err
			}
		}
		return nil
	}
	for range n {
		if err := newVec.AppendNull(); err != nil {
			return err
		}
	}
	return nil
}

func compactChunkWithWidening(src, dst *eval.Chunk, colTypes []eval.ColumnType) error {
	n := src.LogicalLen()
	for c, dstVec := range dst.Cols {
		srcVec := src.Cols[c]
		target := colTypes[c]
		if srcVec.ColumnType().Equal(target) {
			for i := range n {
				if err := srcVec.CopyRowTo(src.RowIndex(i), dstVec); err != nil {
					return err
				}
			}
			continue
		}
		if err := copyWidenedOrNullColumn(src, srcVec, dstVec, target, n); err != nil {
			return err
		}
	}
	dst.Len = n
	return nil
}

func copyWidenedOrNullColumn(
	src *eval.Chunk,
	srcVec, dstVec *eval.Vector,
	target eval.ColumnType,
	n int,
) error {
	for i := range n {
		phys := src.RowIndex(i)
		if srcVec.IsNull(phys) {
			if err := dstVec.AppendNull(); err != nil {
				return err
			}
			continue
		}
		if target.Type == record.TypeFloat && srcVec.Type() == record.TypeInt {
			v := record.FloatValue(float64(srcVec.Ints()[phys]))
			if err := dstVec.AppendValue(v); err != nil {
				return err
			}
			continue
		}
		return fmt.Errorf("%w: got %v, want %v", record.ErrTypeMismatch, srcVec.Type(), target.Type)
	}
	return nil
}

func (o *sortOp) reserveRefs(newCount int) error {
	needBytes := int64(newCount) * sortRowRefSizeBytes
	if needBytes <= o.refsReserved {
		return nil
	}
	newCap := max(newCount, max(len(o.refs)*2, 64))
	targetBytes := int64(newCap) * sortRowRefSizeBytes
	if err := o.mem.Reallocate(o.refsReserved, targetBytes); err != nil {
		return err
	}
	o.stats.AllocBytes += targetBytes - o.refsReserved
	o.refsReserved = targetBytes
	grown := make([]sortRowRef, len(o.refs), newCap)
	copy(grown, o.refs)
	o.refs = grown
	return nil
}

func (o *sortOp) materializeAndSort(ctx context.Context) error {
	o.materialized = true
	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	var seq int64

	for {
		inChunk, err := o.child.Next(ctx)
		if err != nil {
			o.releaseStorage()
			return err
		}
		if inChunk == nil || inChunk.LogicalLen() == 0 {
			break
		}

		n := inChunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		if err := reconcileChunkTypes(
			inChunk,
			&o.colTypes,
			&o.colAllNull,
			func(col int, from, to eval.ColumnType) error {
				delta, mErr := migrateSortChunkColumn(o.dataChunks, col, from, to, o.mem)
				o.stats.AllocBytes += delta
				return mErr
			},
		); err != nil {
			o.releaseStorage()
			return err
		}

		matChunk, err := eval.NewChunk(o.colTypes, n, o.mem)
		if err != nil {
			o.releaseStorage()
			return err
		}
		if err := compactChunkWithWidening(inChunk, matChunk, o.colTypes); err != nil {
			matChunk.Close()
			o.releaseStorage()
			return err
		}
		o.stats.AllocBytes += matChunk.EstimatedBytes()

		kVecs, kAlloc, err := evalComputedSortKeyVectors(ctx, o.tmpl.keys, inChunk, o.mem, evalCtx)
		if err != nil {
			matChunk.Close()
			o.releaseStorage()
			return err
		}
		o.stats.AllocBytes += kAlloc

		batchIdx := int32(len(o.dataChunks))
		o.dataChunks = append(o.dataChunks, matChunk)
		o.keyVecs = append(o.keyVecs, kVecs)

		if err := o.reserveRefs(len(o.refs) + n); err != nil {
			o.releaseStorage()
			return err
		}
		for i := range n {
			o.refs = append(o.refs, sortRowRef{
				batchIdx: batchIdx,
				rowIdx:   int32(i),
				seq:      seq,
			})
			seq++
		}
	}

	o.childClosed = true
	_ = o.child.Close()

	if len(o.refs) == 0 {
		o.releaseStorage()
		return nil
	}

	var sortErr error
	slices.SortFunc(o.refs, func(a, b sortRowRef) int {
		if sortErr != nil {
			return 0
		}
		for i, k := range o.tmpl.keys {
			var vaVec, vbVec *eval.Vector
			if k.directColIdx >= 0 {
				vaVec = o.dataChunks[a.batchIdx].Cols[k.directColIdx]
				vbVec = o.dataChunks[b.batchIdx].Cols[k.directColIdx]
			} else {
				vaVec = o.keyVecs[a.batchIdx][i]
				vbVec = o.keyVecs[b.batchIdx][i]
			}
			c, err := eval.CompareVectorRows(vaVec, int(a.rowIdx), vbVec, int(b.rowIdx), valcmp.OrderOptions{
				Desc:        k.desc,
				NullsFirst:  false,
				LeftEnumID:  k.enumID,
				RightEnumID: k.enumID,
			})
			if err != nil {
				sortErr = err
				return 0
			}
			if c != 0 {
				return c
			}
		}
		return cmp.Compare(a.seq, b.seq)
	})
	if sortErr != nil {
		o.releaseStorage()
		return sortErr
	}

	// Keys are no longer needed once refs are sorted.
	o.releaseKeys()

	outCh, err := eval.NewChunk(o.colTypes, min(len(o.refs), eval.DefaultBatchSize), o.mem)
	if err != nil {
		o.releaseStorage()
		return err
	}
	o.outChunk = outCh
	o.stats.AllocBytes += outCh.EstimatedBytes()
	return nil
}

func (o *sortOp) Next(ctx context.Context) (*eval.Chunk, error) {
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
		if err := o.materializeAndSort(ctx); err != nil {
			return nil, err
		}
	}
	if o.emitPos >= len(o.refs) {
		o.releaseStorage()
		return nil, nil
	}

	o.outChunk.Reset()
	end := min(o.emitPos+eval.DefaultBatchSize, len(o.refs))
	for o.emitPos < end {
		ref := o.refs[o.emitPos]
		src := o.dataChunks[ref.batchIdx]
		prevBytes := o.outChunk.EstimatedBytes()
		for c := range o.outChunk.Cols {
			if err := src.Cols[c].CopyRowTo(int(ref.rowIdx), o.outChunk.Cols[c]); err != nil {
				o.releaseStorage()
				return nil, err
			}
		}
		o.outChunk.Len++
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		o.emitPos++
	}

	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *sortOp) Close() error {
	o.releaseStorage()
	o.closed = true
	if o.childClosed {
		return nil
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *sortOp) Children() []Operator { return []Operator{o.child} }
func (o *sortOp) Explain() ExplainNode {
	return o.buildExplain("Sort", o.tmpl.explainStr, []Operator{o.child})
}

func (o *sortOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.materialized = false
	o.emitPos = 0
	o.childClosed = false
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// TopN Operator (WorkMem-bounded O(N log K) max-heap)
// ---------------------------------------------------------------------------

type compiledTopN struct {
	input      compiledNode
	keys       []compiledSortKey
	offset     int64
	limit      int64
	kCap       int64
	inPRQLCols []ir.Column
	explainStr string
}

func compileTopNNode(n *plan.PhysicalTopN) (*compiledTopN, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: TopN missing input", ErrInvalidArgument)
	}
	if n.Offset < 0 || n.Limit < 0 || n.Offset > math.MaxInt64-n.Limit {
		return nil, fmt.Errorf("%w: invalid TopN offset=%d limit=%d", ErrInvalidArgument, n.Offset, n.Limit)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	keys, err := compileSortKeys(n.OrderBy, inNode)
	if err != nil {
		return nil, err
	}
	return &compiledTopN{
		input:      inNode,
		keys:       keys,
		offset:     n.Offset,
		limit:      n.Limit,
		kCap:       n.Offset + n.Limit,
		inPRQLCols: inNode.prqlSchema(),
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledTopN) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledTopN) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledTopN) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &topNOp{
		opBase: newOpBase(env, c.input.schema(), params),
		tmpl:   c,
		child:  child,
	}, nil
}

type topNEntry struct {
	keys     []record.Value
	vals     []record.Value
	seq      int64
	memBytes int64
}

func valueHeapBytes(v record.Value) int64 {
	if v.IsNull() {
		return 0
	}
	switch v.Type() {
	case record.TypeText:
		return int64(len(v.Text()))
	case record.TypeBlob, record.TypeJSON:
		return int64(len(v.Bytes()))
	case record.TypeStruct:
		fields := v.StructFields()
		total := int64(len(fields)) * topNValueSlotBytes
		for _, f := range fields {
			total += valueHeapBytes(f)
		}
		return total
	default:
		return 0
	}
}

func entryMemoryBytes(keys, vals []record.Value) int64 {
	total := int64(topNEntryBaseBytes) + int64(len(keys)+len(vals))*topNValueSlotBytes
	for _, k := range keys {
		total += valueHeapBytes(k)
	}
	for _, v := range vals {
		total += valueHeapBytes(v)
	}
	return total
}

type topNOp struct {
	opBase
	tmpl           *compiledTopN
	child          Operator
	heap           []topNEntry
	memBatch       eval.MemoryBatcher
	evalSlots      []int
	evalKeyCount   int
	evalSlotsReady bool
	colTypes       []eval.ColumnType
	colAllNull     []bool
	outChunk       *eval.Chunk
	emitPos        int
	materialized   bool
	childClosed    bool
}

func (o *topNOp) ensureKeySlots() {
	if o.evalSlotsReady {
		return
	}
	o.evalSlotsReady = true
	o.evalSlots = make([]int, len(o.tmpl.keys))
	cnt := 0
	for i, k := range o.tmpl.keys {
		if k.directColIdx >= 0 {
			o.evalSlots[i] = -1
		} else {
			o.evalSlots[i] = cnt
			cnt++
		}
	}
	o.evalKeyCount = cnt
}

func (o *topNOp) entryKeyVal(e *topNEntry, keyIdx int) record.Value {
	k := o.tmpl.keys[keyIdx]
	if k.directColIdx >= 0 {
		return e.vals[k.directColIdx]
	}
	return e.keys[o.evalSlots[keyIdx]]
}

func (o *topNOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.memBatch.Init(o.mem)
	o.ensureKeySlots()
	o.emitPos = int(o.tmpl.offset)
	o.materialized = false
	o.childClosed = false
	if o.tmpl.limit == 0 || o.tmpl.kCap == 0 {
		o.childClosed = true
		o.materialized = true
		return nil
	}
	return o.child.Open(ctx)
}

func (o *topNOp) releaseHeap() {
	o.memBatch.ReleaseAll()
	o.heap = nil
}

func (o *topNOp) releaseStorage() {
	o.releaseHeap()
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.colTypes = nil
	o.colAllNull = nil
}

// compareEntries orders entries by sort keys ascending (with ties broken by seq ascending).
// In our max-heap, entry a is "worse" (closer to root) than b when compareEntries(a, b) > 0.
func (o *topNOp) compareEntries(a, b *topNEntry) (int, error) {
	for i, k := range o.tmpl.keys {
		c, err := valcmp.CompareOrder(o.entryKeyVal(a, i), o.entryKeyVal(b, i), valcmp.OrderOptions{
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
	return cmp.Compare(a.seq, b.seq), nil
}

func (o *topNOp) siftUp(idx int) error {
	for idx > 0 {
		parent := (idx - 1) / 2
		c, err := o.compareEntries(&o.heap[idx], &o.heap[parent])
		if err != nil {
			return err
		}
		if c <= 0 {
			break
		}
		o.heap[idx], o.heap[parent] = o.heap[parent], o.heap[idx]
		idx = parent
	}
	return nil
}

func (o *topNOp) siftDown(idx int) error {
	n := len(o.heap)
	for {
		left := 2*idx + 1
		if left >= n {
			break
		}
		largest := left
		if right := left + 1; right < n {
			c, err := o.compareEntries(&o.heap[right], &o.heap[left])
			if err != nil {
				return err
			}
			if c > 0 {
				largest = right
			}
		}
		c, err := o.compareEntries(&o.heap[largest], &o.heap[idx])
		if err != nil {
			return err
		}
		if c <= 0 {
			break
		}
		o.heap[idx], o.heap[largest] = o.heap[largest], o.heap[idx]
		idx = largest
	}
	return nil
}

func (o *topNOp) populateRowEntryInto(
	dst *topNEntry,
	inChunk *eval.Chunk,
	physRow int,
	kVecs []*eval.Vector,
	logicalRow int,
	seq int64,
) {
	numCols := len(inChunk.Cols)
	if cap(dst.vals) >= numCols {
		dst.vals = dst.vals[:numCols]
	} else {
		dst.vals = make([]record.Value, numCols)
	}
	for i, col := range inChunk.Cols {
		v := col.GetValue(physRow).Clone()
		if i < len(o.colTypes) && o.colTypes[i].Type == record.TypeFloat && !v.IsNull() && v.Type() == record.TypeInt {
			v = record.FloatValue(float64(v.Int64()))
		}
		dst.vals[i] = v
	}

	if o.evalKeyCount > 0 {
		if cap(dst.keys) >= o.evalKeyCount {
			dst.keys = dst.keys[:o.evalKeyCount]
		} else {
			dst.keys = make([]record.Value, o.evalKeyCount)
		}
		for i, k := range o.tmpl.keys {
			if k.directColIdx < 0 {
				dst.keys[o.evalSlots[i]] = kVecs[i].GetValue(logicalRow).Clone()
			}
		}
	} else {
		dst.keys = dst.keys[:0]
	}

	dst.seq = seq
	dst.memBytes = entryMemoryBytes(dst.keys, dst.vals)
}

func (o *topNOp) considerRow(
	inChunk *eval.Chunk,
	physRow int,
	kVecs []*eval.Vector,
	logicalRow int,
	seq int64,
) error {
	if int64(len(o.heap)) < o.tmpl.kCap {
		var entry topNEntry
		o.populateRowEntryInto(&entry, inChunk, physRow, kVecs, logicalRow, seq)
		if err := o.memBatch.Reserve(entry.memBytes); err != nil {
			return err
		}
		o.stats.AllocBytes += entry.memBytes
		o.heap = append(o.heap, entry)
		return o.siftUp(len(o.heap) - 1)
	}

	c := 0
	for i, k := range o.tmpl.keys {
		var kv *eval.Vector
		var kRow int
		if k.directColIdx >= 0 {
			kv = inChunk.Cols[k.directColIdx]
			kRow = physRow
		} else {
			kv = kVecs[i]
			kRow = logicalRow
		}
		var err error
		c, err = eval.CompareVectorRowToValue(kv, kRow, o.entryKeyVal(&o.heap[0], i), valcmp.OrderOptions{
			Desc:        k.desc,
			NullsFirst:  false,
			LeftEnumID:  k.enumID,
			RightEnumID: k.enumID,
		})
		if err != nil {
			return err
		}
		if c != 0 {
			break
		}
	}
	// Because seq is strictly increasing, ties (c == 0) cannot beat heap[0].seq.
	if c >= 0 {
		return nil
	}

	oldBytes := o.heap[0].memBytes
	o.populateRowEntryInto(&o.heap[0], inChunk, physRow, kVecs, logicalRow, seq)
	newBytes := o.heap[0].memBytes
	if err := o.memBatch.Reallocate(oldBytes, newBytes); err != nil {
		return err
	}
	if newBytes > oldBytes {
		o.stats.AllocBytes += newBytes - oldBytes
	}
	return o.siftDown(0)
}

func (o *topNOp) materializeTopN(ctx context.Context) error {
	o.materialized = true
	o.ensureKeySlots()
	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	var seq int64

	for {
		inChunk, err := o.child.Next(ctx)
		if err != nil {
			o.releaseStorage()
			return err
		}
		if inChunk == nil || inChunk.LogicalLen() == 0 {
			break
		}

		n := inChunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		if err := reconcileChunkTypes(
			inChunk,
			&o.colTypes,
			&o.colAllNull,
			func(col int, from, to eval.ColumnType) error {
				if from.Type == record.TypeInt && to.Type == record.TypeFloat {
					widened := false
					for idx := range o.heap {
						v := o.heap[idx].vals[col]
						if !v.IsNull() && v.Type() == record.TypeInt {
							o.heap[idx].vals[col] = record.FloatValue(float64(v.Int64()))
							widened = true
						}
					}
					if widened && len(o.heap) > 1 {
						for idx := len(o.heap)/2 - 1; idx >= 0; idx-- {
							if err := o.siftDown(idx); err != nil {
								return err
							}
						}
					}
				}
				return nil
			},
		); err != nil {
			o.releaseStorage()
			return err
		}

		kVecs, kAlloc, err := evalComputedSortKeyVectors(ctx, o.tmpl.keys, inChunk, o.mem, evalCtx)
		if err != nil {
			o.releaseStorage()
			return err
		}
		o.stats.AllocBytes += kAlloc

		for i := range n {
			phys := inChunk.RowIndex(i)
			if err := o.considerRow(inChunk, phys, kVecs, i, seq); err != nil {
				closeSortKeyVectors(kVecs)
				o.releaseStorage()
				return err
			}
			seq++
		}
		closeSortKeyVectors(kVecs)
	}
	o.memBatch.FlushUnused()

	o.childClosed = true
	_ = o.child.Close()

	if int64(len(o.heap)) <= o.tmpl.offset {
		o.releaseStorage()
		return nil
	}

	var sortErr error
	slices.SortFunc(o.heap, func(a, b topNEntry) int {
		if sortErr != nil {
			return 0
		}
		c, err := o.compareEntries(&a, &b)
		if err != nil {
			sortErr = err
			return 0
		}
		return c
	})
	if sortErr != nil {
		o.releaseStorage()
		return sortErr
	}

	rem := len(o.heap) - int(o.tmpl.offset)
	outCh, err := eval.NewChunk(o.colTypes, min(rem, eval.DefaultBatchSize), o.mem)
	if err != nil {
		o.releaseStorage()
		return err
	}
	o.outChunk = outCh
	o.stats.AllocBytes += outCh.EstimatedBytes()
	return nil
}

func (o *topNOp) Next(ctx context.Context) (*eval.Chunk, error) {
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
		if err := o.materializeTopN(ctx); err != nil {
			return nil, err
		}
	}
	if o.emitPos >= len(o.heap) {
		o.releaseStorage()
		return nil, nil
	}

	o.outChunk.Reset()
	end := min(o.emitPos+eval.DefaultBatchSize, len(o.heap))
	for o.emitPos < end {
		prevBytes := o.outChunk.EstimatedBytes()
		if err := o.outChunk.AppendRow(o.heap[o.emitPos].vals); err != nil {
			o.releaseStorage()
			return nil, err
		}
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		o.emitPos++
	}

	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *topNOp) Close() error {
	o.releaseStorage()
	o.closed = true
	if o.childClosed {
		return nil
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *topNOp) Children() []Operator { return []Operator{o.child} }
func (o *topNOp) Explain() ExplainNode {
	return o.buildExplain("TopN", o.tmpl.explainStr, []Operator{o.child})
}

func (o *topNOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.materialized = false
	o.emitPos = 0
	o.childClosed = false
	return o.child.Rebind(params)
}
