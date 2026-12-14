package exec

import (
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
	setOpHashSeed       uint64 = 0x243f6a8885a308d3
	setOpMinBuckets     int    = 16
	setOpEntryBaseBytes int64  = int64(unsafe.Sizeof(setOpEntry{}))
	setOpValueSlotBytes int64  = int64(unsafe.Sizeof(record.Value{}))
)

type compiledSetOp struct {
	kind       string
	byName     bool
	left       compiledNode
	right      compiledNode
	leftMap    []int
	rightMap   []int
	outSchema  []eval.ColumnType
	isDynamic  []bool
	enumIDs    []int
	prqlCols   []ir.Column
	explainStr string
}

func compileSetOpNode(n *plan.PhysicalSetOp) (*compiledSetOp, error) {
	if n.Left == nil || n.Right == nil {
		return nil, fmt.Errorf("%w: PhysicalSetOp missing child", ErrInvalidArgument)
	}
	switch n.Kind {
	case "append", "remove", "intersect":
	default:
		return nil, fmt.Errorf("%w: unsupported setop kind %q", ErrInvalidArgument, n.Kind)
	}
	leftNode, err := compilePhysicalNode(n.Left)
	if err != nil {
		return nil, err
	}
	rightNode, err := compilePhysicalNode(n.Right)
	if err != nil {
		return nil, err
	}

	outSchema := columnTypesFromPRQL(n.Columns)
	isDynamic := make([]bool, len(n.Columns))
	enumIDs := make([]int, len(n.Columns))
	for i, c := range n.Columns {
		enumIDs[i] = c.EnumID
		if c.Type == ir.TypeNull || c.Type == ir.TypeUnknown {
			isDynamic[i] = true
		}
	}

	return &compiledSetOp{
		kind:       n.Kind,
		byName:     n.ByName,
		left:       leftNode,
		right:      rightNode,
		leftMap:    slices.Clone(n.LeftMap),
		rightMap:   slices.Clone(n.RightMap),
		outSchema:  outSchema,
		isDynamic:  isDynamic,
		enumIDs:    enumIDs,
		prqlCols:   clonePRQLCols(n.Columns),
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledSetOp) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledSetOp) prqlSchema() []ir.Column   { return c.prqlCols }

func (c *compiledSetOp) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	leftOp, err := c.left.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	rightOp, err := c.right.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	if c.kind == "append" {
		return &appendOp{
			opBase: newOpBase(env, c.outSchema, params),
			tmpl:   c,
			left:   leftOp,
			right:  rightOp,
		}, nil
	}
	return &multisetSetOp{
		opBase:   newOpBase(env, c.outSchema, params),
		tmpl:     c,
		left:     leftOp,
		right:    rightOp,
		probeBuf: make([]record.Value, len(c.outSchema)),
	}, nil
}

func reconcileSetOpOutChunk(
	inChunk *eval.Chunk,
	colMap []int,
	tmpl *compiledSetOp,
	outTypes []eval.ColumnType,
	colResolved []bool,
	outChunk **eval.Chunk,
	mem *eval.MemoryAccount,
	allocBytes *int64,
) error {
	needRebuild := *outChunk == nil
	for i := range tmpl.outSchema {
		srcIdx := colMap[i]
		if srcIdx < 0 || srcIdx >= len(inChunk.Cols) {
			continue
		}
		srcVec := inChunk.Cols[srcIdx]
		inc := srcVec.ColumnType()
		hasNonNull := chunkColHasNonNull(inChunk, srcIdx)

		if tmpl.isDynamic[i] && hasNonNull {
			allowAdopt := !colResolved[i]
			if allowAdopt {
				outTypes[i] = inc
				colResolved[i] = true
			} else {
				outTypes[i] = unifyDynamicColumnType(outTypes[i], srcVec.GetValue(inChunk.RowIndex(0)), false)
				for r := range inChunk.LogicalLen() {
					phys := inChunk.RowIndex(r)
					if !srcVec.IsNull(phys) {
						outTypes[i] = unifyDynamicColumnType(outTypes[i], srcVec.GetValue(phys), false)
					}
				}
			}
		} else if !tmpl.isDynamic[i] && outTypes[i].Type == record.TypeInt && inc.Type == record.TypeFloat && hasNonNull {
			outTypes[i] = eval.ColumnType{Type: record.TypeFloat, Nullable: true}
		}

		if *outChunk != nil && !(*outChunk).Cols[i].ColumnType().Equal(outTypes[i]) {
			needRebuild = true
		}
	}

	if !needRebuild {
		return nil
	}
	if *outChunk != nil && (*outChunk).Len > 0 {
		// Upgrade existing buffered rows in-place before continuing.
		cur := *outChunk
		for i, target := range outTypes {
			curType := cur.Cols[i].ColumnType()
			if curType.Equal(target) {
				continue
			}
			newVec, err := eval.NewVector(target, max(cur.Len, eval.DefaultBatchSize), mem)
			if err != nil {
				return err
			}
			if err := populateMigratedSortVec(cur.Cols[i], newVec, cur.Len, curType, target); err != nil {
				newVec.Close()
				return err
			}
			oldVec := cur.Cols[i]
			oldBytes := oldVec.EstimatedBytes()
			newBytes := newVec.EstimatedBytes()
			cur.Cols[i] = newVec
			oldVec.Close()
			if newBytes > oldBytes {
				*allocBytes += newBytes - oldBytes
			}
		}
		return nil
	}

	if *outChunk != nil {
		(*outChunk).Close()
		*outChunk = nil
	}
	ch, err := eval.NewChunk(outTypes, eval.DefaultBatchSize, mem)
	if err != nil {
		return err
	}
	*outChunk = ch
	*allocBytes += ch.EstimatedBytes()
	return nil
}

// ---------------------------------------------------------------------------
// Streaming Append Operator (O(batch) memory, positional & by:name)
// ---------------------------------------------------------------------------

type appendPhase uint8

const (
	appendLeft appendPhase = iota
	appendRight
	appendDone
)

type appendOp struct {
	opBase
	tmpl        *compiledSetOp
	left        Operator
	right       Operator
	phase       appendPhase
	leftOpened  bool
	leftClosed  bool
	rightOpened bool
	rightClosed bool
	outTypes    []eval.ColumnType
	colResolved []bool
	outChunk    *eval.Chunk
}

func (o *appendOp) releaseStorage() {
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.outTypes = nil
	o.colResolved = nil
}

func (o *appendOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.phase = appendLeft
	o.leftOpened = true
	o.leftClosed = false
	o.rightOpened = false
	o.rightClosed = false
	o.outTypes = cloneColumnTypes(o.tmpl.outSchema)
	o.colResolved = make([]bool, len(o.tmpl.outSchema))
	for i := range o.colResolved {
		o.colResolved[i] = !o.tmpl.isDynamic[i]
	}
	return o.left.Open(ctx)
}

func (o *appendOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.phase == appendDone {
		return nil, nil
	}

	for {
		var (
			inChunk *eval.Chunk
			colMap  []int
			err     error
		)
		switch o.phase {
		case appendLeft:
			inChunk, err = o.left.Next(ctx)
			if err != nil {
				o.releaseStorage()
				return nil, err
			}
			if inChunk == nil || inChunk.LogicalLen() == 0 {
				o.leftClosed = true
				if err := o.left.Close(); err != nil {
					o.releaseStorage()
					return nil, err
				}
				o.rightOpened = true
				o.phase = appendRight
				if err := o.right.Open(ctx); err != nil {
					o.releaseStorage()
					return nil, err
				}
				continue
			}
			colMap = o.tmpl.leftMap
		case appendRight:
			inChunk, err = o.right.Next(ctx)
			if err != nil {
				o.releaseStorage()
				return nil, err
			}
			if inChunk == nil || inChunk.LogicalLen() == 0 {
				o.rightClosed = true
				o.phase = appendDone
				o.releaseStorage()
				if err := o.right.Close(); err != nil {
					return nil, err
				}
				return nil, nil
			}
			colMap = o.tmpl.rightMap
		default:
			o.releaseStorage()
			return nil, nil
		}

		n := inChunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		if err := reconcileSetOpOutChunk(
			inChunk, colMap, o.tmpl, o.outTypes, o.colResolved, &o.outChunk, o.mem, &o.stats.AllocBytes,
		); err != nil {
			o.releaseStorage()
			return nil, err
		}

		o.outChunk.Reset()
		prevBytes := o.outChunk.EstimatedBytes()
		for r := range n {
			phys := inChunk.RowIndex(r)
			for c := range o.outChunk.Cols {
				dst := o.outChunk.Cols[c]
				srcIdx := colMap[c]
				if srcIdx < 0 {
					if err := dst.AppendNull(); err != nil {
						o.releaseStorage()
						return nil, err
					}
					continue
				}
				if err := copyOrWidenCell(inChunk.Cols[srcIdx], phys, dst); err != nil {
					o.releaseStorage()
					return nil, err
				}
			}
			o.outChunk.Len++
		}
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		o.stats.RowsOut += int64(n)
		o.stats.ChunksOut++
		return o.outChunk, nil
	}
}

func (o *appendOp) Close() error {
	o.releaseStorage()
	o.closed = true
	var firstErr error
	if o.leftOpened && !o.leftClosed {
		o.leftClosed = true
		if err := o.left.Close(); err != nil {
			firstErr = err
		}
	}
	if o.rightOpened && !o.rightClosed {
		o.rightClosed = true
		if err := o.right.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (o *appendOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *appendOp) Children() []Operator      { return []Operator{o.left, o.right} }
func (o *appendOp) Explain() ExplainNode {
	return o.buildExplain("Append", o.tmpl.explainStr, []Operator{o.left, o.right})
}
func (o *appendOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *appendOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.phase = appendLeft
	o.leftOpened = false
	o.leftClosed = false
	o.rightOpened = false
	o.rightClosed = false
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
// WorkMem-Bounded Multiset Remove (EXCEPT ALL) & Intersect (INTERSECT ALL)
// ---------------------------------------------------------------------------

type setOpEntry struct {
	vals     []record.Value
	hash     uint64
	count    int64
	next     int32
	memBytes int64
}

type multisetSetOp struct {
	opBase
	tmpl            *compiledSetOp
	left            Operator
	right           Operator
	entries         []setOpEntry
	buckets         []int32
	bucketMask      uint64
	entriesReserved int64
	bucketsReserved int64
	probeBuf        []record.Value
	outTypes        []eval.ColumnType
	colResolved     []bool
	outChunk        *eval.Chunk

	built       bool
	leftOpened  bool
	leftClosed  bool
	rightOpened bool
	rightClosed bool
	leftEOF     bool
	inChunk     *eval.Chunk
	inPos       int
}

func (o *multisetSetOp) releaseStorage() {
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	if o.mem != nil {
		if o.entriesReserved > 0 {
			o.mem.Release(o.entriesReserved)
		}
		if o.bucketsReserved > 0 {
			o.mem.Release(o.bucketsReserved)
		}
	}
	o.entriesReserved = 0
	o.bucketsReserved = 0
	o.entries = nil
	o.buckets = nil
	o.outTypes = nil
	o.colResolved = nil
	o.inChunk = nil
	o.inPos = 0
}

func (o *multisetSetOp) Open(ctx context.Context) error {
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
	o.leftOpened = false
	o.leftClosed = false
	o.rightOpened = true
	o.rightClosed = false
	o.leftEOF = false
	o.outTypes = cloneColumnTypes(o.tmpl.outSchema)
	o.colResolved = make([]bool, len(o.tmpl.outSchema))
	for i := range o.colResolved {
		o.colResolved[i] = !o.tmpl.isDynamic[i]
	}
	return o.right.Open(ctx)
}

func (o *multisetSetOp) growBuckets() error {
	newCap := setOpMinBuckets
	if len(o.buckets) > 0 {
		if len(o.buckets) > math.MaxInt/2 {
			return fmt.Errorf("%w: setop bucket overflow", ErrMemoryLimitExceeded)
		}
		newCap = len(o.buckets) * 2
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
	for i := range o.entries {
		b := o.entries[i].hash & mask
		o.entries[i].next = buckets[b]
		buckets[b] = int32(i)
	}
	o.buckets = buckets
	o.bucketMask = mask
	return nil
}

func (o *multisetSetOp) hashAndMatchEntry(vals []record.Value) (hash uint64, matchIdx int32, err error) {
	h := setOpHashSeed
	for _, v := range vals {
		hv, err := valcmp.HashValue(h, v)
		if err != nil {
			return 0, -1, err
		}
		h = hv
	}
	if len(o.buckets) > 0 {
		b := h & o.bucketMask
		for idx := o.buckets[b]; idx >= 0; idx = o.entries[idx].next {
			if o.entries[idx].hash != h {
				continue
			}
			matched := true
			for c := range vals {
				cmpRes, err := valcmp.CompareOrder(o.entries[idx].vals[c], vals[c], valcmp.OrderOptions{
					NullsFirst:  true,
					LeftEnumID:  o.tmpl.enumIDs[c],
					RightEnumID: o.tmpl.enumIDs[c],
				})
				if err != nil {
					return 0, -1, err
				}
				if cmpRes != 0 {
					matched = false
					break
				}
			}
			if matched {
				return h, idx, nil
			}
		}
	}
	return h, -1, nil
}

func (o *multisetSetOp) insertRightRow(vals []record.Value) error {
	h, idx, err := o.hashAndMatchEntry(vals)
	if err != nil {
		return err
	}
	if idx >= 0 {
		o.entries[idx].count++
		return nil
	}

	if len(o.buckets) == 0 || (len(o.entries)+1)*2 > len(o.buckets) {
		if err := o.growBuckets(); err != nil {
			return err
		}
	}

	cloned := make([]record.Value, len(vals))
	entryBytes := setOpEntryBaseBytes + int64(len(vals))*setOpValueSlotBytes
	for c, v := range vals {
		cv := v.Clone()
		cloned[c] = cv
		entryBytes += valueHeapBytes(cv)
	}
	if err := o.mem.Reserve(entryBytes); err != nil {
		return err
	}
	o.entriesReserved += entryBytes
	o.stats.AllocBytes += entryBytes

	newIdx := int32(len(o.entries))
	b := h & o.bucketMask
	o.entries = append(o.entries, setOpEntry{
		vals:     cloned,
		hash:     h,
		count:    1,
		next:     o.buckets[b],
		memBytes: entryBytes,
	})
	o.buckets[b] = newIdx
	return nil
}

func (o *multisetSetOp) buildRightMultiset(ctx context.Context) error {
	o.built = true
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch, err := o.right.Next(ctx)
		if err != nil {
			return err
		}
		if ch == nil || ch.LogicalLen() == 0 {
			break
		}
		n := ch.LogicalLen()
		o.stats.RowsIn += int64(n)
		for r := range n {
			phys := ch.RowIndex(r)
			for c := range o.probeBuf {
				o.probeBuf[c] = ch.Cols[o.tmpl.rightMap[c]].GetValue(phys)
			}
			if err := o.insertRightRow(o.probeBuf); err != nil {
				return err
			}
		}
	}

	o.rightClosed = true
	if err := o.right.Close(); err != nil {
		return err
	}

	if o.tmpl.kind == "intersect" && len(o.entries) == 0 {
		o.leftEOF = true
		return nil
	}

	o.leftOpened = true
	return o.left.Open(ctx)
}

func (o *multisetSetOp) Next(ctx context.Context) (*eval.Chunk, error) {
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
		if err := o.buildRightMultiset(ctx); err != nil {
			o.releaseStorage()
			return nil, err
		}
	}
	if o.leftEOF {
		o.releaseStorage()
		return nil, nil
	}

	if o.outChunk != nil {
		o.outChunk.Reset()
	}

	for {
		if o.inChunk == nil || o.inPos >= o.inChunk.LogicalLen() {
			ch, err := o.left.Next(ctx)
			if err != nil {
				o.releaseStorage()
				return nil, err
			}
			if ch == nil || ch.LogicalLen() == 0 {
				o.leftClosed = true
				o.leftEOF = true
				if err := o.left.Close(); err != nil {
					o.releaseStorage()
					return nil, err
				}
				if o.outChunk != nil && o.outChunk.Len > 0 {
					o.stats.RowsOut += int64(o.outChunk.Len)
					o.stats.ChunksOut++
					return o.outChunk, nil
				}
				o.releaseStorage()
				return nil, nil
			}
			n := ch.LogicalLen()
			o.stats.RowsIn += int64(n)
			if err := reconcileSetOpOutChunk(
				ch, o.tmpl.leftMap, o.tmpl, o.outTypes, o.colResolved, &o.outChunk, o.mem, &o.stats.AllocBytes,
			); err != nil {
				o.releaseStorage()
				return nil, err
			}
			o.inChunk = ch
			o.inPos = 0
		}

		n := o.inChunk.LogicalLen()
		prevBytes := o.outChunk.EstimatedBytes()
		for o.inPos < n && o.outChunk.Len < eval.DefaultBatchSize {
			phys := o.inChunk.RowIndex(o.inPos)
			o.inPos++
			for c := range o.probeBuf {
				o.probeBuf[c] = o.inChunk.Cols[o.tmpl.leftMap[c]].GetValue(phys)
			}
			_, idx, err := o.hashAndMatchEntry(o.probeBuf)
			if err != nil {
				o.releaseStorage()
				return nil, err
			}

			emit := false
			if o.tmpl.kind == "remove" {
				if idx >= 0 && o.entries[idx].count > 0 {
					o.entries[idx].count--
				} else {
					emit = true
				}
			} else { // intersect
				if idx >= 0 && o.entries[idx].count > 0 {
					o.entries[idx].count--
					emit = true
				}
			}
			if !emit {
				continue
			}

			for c := range o.outChunk.Cols {
				if err := copyOrWidenCell(o.inChunk.Cols[o.tmpl.leftMap[c]], phys, o.outChunk.Cols[c]); err != nil {
					o.releaseStorage()
					return nil, err
				}
			}
			o.outChunk.Len++
		}
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		if o.outChunk.Len >= eval.DefaultBatchSize {
			o.stats.RowsOut += int64(o.outChunk.Len)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}
}

func (o *multisetSetOp) Close() error {
	o.releaseStorage()
	o.closed = true
	var firstErr error
	if o.leftOpened && !o.leftClosed {
		o.leftClosed = true
		if err := o.left.Close(); err != nil {
			firstErr = err
		}
	}
	if o.rightOpened && !o.rightClosed {
		o.rightClosed = true
		if err := o.right.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (o *multisetSetOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *multisetSetOp) Children() []Operator      { return []Operator{o.left, o.right} }
func (o *multisetSetOp) Explain() ExplainNode {
	name := "Remove"
	if o.tmpl.kind == "intersect" {
		name = "Intersect"
	}
	return o.buildExplain(name, o.tmpl.explainStr, []Operator{o.left, o.right})
}
func (o *multisetSetOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *multisetSetOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.built = false
	o.leftOpened = false
	o.leftClosed = false
	o.rightOpened = false
	o.rightClosed = false
	o.leftEOF = false
	var firstErr error
	if err := o.left.Rebind(params); err != nil {
		firstErr = err
	}
	if err := o.right.Rebind(params); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
