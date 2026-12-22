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
	aggHashSeed           uint64 = 0x9e3779b97f4a7c15
	aggMinBuckets         int    = 16
	aggGroupBaseBytes     int64  = int64(unsafe.Sizeof(aggGroupEntry{}))
	aggStateSizeBytes     int64  = int64(unsafe.Sizeof(aggState{}))
	aggDistinctEntryBytes int64  = int64(unsafe.Sizeof(aggDistinctEntry{}))
	aggConcatElemOverhead int64  = 24
)

type memTracker interface {
	Reserve(bytes int64) error
	Release(bytes int64)
	Reallocate(oldBytes, newBytes int64) error
}

func memOrNil(m *eval.MemoryAccount) memTracker {
	if m == nil {
		return nil
	}
	return m
}

type aggKind uint8

const (
	aggCountAll aggKind = iota
	aggCountCol
	aggCountDistinct
	aggSumInt
	aggSumFloat
	aggMin
	aggMax
	aggAvg
	aggStddev
	aggAny
	aggAll
	aggConcatArray
)

type compiledAggSpec struct {
	kind    aggKind
	argEval *eval.ExprEvaluator
	outType eval.ColumnType
	enumID  int
	prqlCol ir.Column
	fnName  string
}

// ---------------------------------------------------------------------------
// HashAggregate Operator (>= 1 group keys, WorkMem-bounded)
// ---------------------------------------------------------------------------

type compiledHashAgg struct {
	input      compiledNode
	keyEvals   []*eval.ExprEvaluator
	keyTypes   []eval.ColumnType
	keyEnumIDs []int
	aggs       []compiledAggSpec
	aggTypes   []eval.ColumnType
	intermPRQL []ir.Column
	inPRQLCols []ir.Column
	postEvals  []*eval.ExprEvaluator
	outSchema  []eval.ColumnType
	prqlCols   []ir.Column
	explainStr string
}

func compileHashAggregateNode(n *plan.PhysicalHashAggregate) (*compiledHashAgg, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: HashAggregate missing input", ErrInvalidArgument)
	}
	if len(n.GroupKeys) == 0 {
		return nil, fmt.Errorf("%w: HashAggregate requires at least one group key", ErrInvalidArgument)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	inTypes := inNode.schema()
	inPRQL := inNode.prqlSchema()

	keyEvals := make([]*eval.ExprEvaluator, len(n.GroupKeys))
	keyTypes := make([]eval.ColumnType, len(n.GroupKeys))
	keyEnumIDs := make([]int, len(n.GroupKeys))
	keyPRQL := make([]ir.Column, len(n.GroupKeys))
	for i, k := range n.GroupKeys {
		ev, err := eval.NewExprEvaluator(k.Value, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		keyEvals[i] = ev
		kt := ev.OutputType()
		kt.Nullable = true
		if exprIsDynamic(k.Value, inPRQL) || kt.Type == record.TypeNull {
			kt = eval.ColumnType{Type: record.TypeNull, Nullable: true, EnumID: kt.EnumID}
		}
		keyTypes[i] = kt
		keyEnumIDs[i] = kt.EnumID
		keyPRQL[i] = ir.Column{
			Name:     k.Name,
			Segments: slices.Clone(k.Segments),
			Type:     ir.TypeUnknown,
			EnumID:   kt.EnumID,
		}
	}

	specs, aggTypes, aggPRQL, err := compileAggSpecs(n.Aggs, inTypes, inPRQL)
	if err != nil {
		return nil, err
	}

	intermTypes := make([]eval.ColumnType, 0, len(keyTypes)+len(aggTypes))
	intermTypes = append(intermTypes, keyTypes...)
	intermTypes = append(intermTypes, aggTypes...)
	intermPRQL := make([]ir.Column, 0, len(keyPRQL)+len(aggPRQL))
	intermPRQL = append(intermPRQL, keyPRQL...)
	intermPRQL = append(intermPRQL, aggPRQL...)

	postEvals, outSchema, outPRQL, err := compilePostExprs(n.PostExprs, n.OutputCols, intermTypes, intermPRQL)
	if err != nil {
		return nil, err
	}

	return &compiledHashAgg{
		input:      inNode,
		keyEvals:   keyEvals,
		keyTypes:   keyTypes,
		keyEnumIDs: keyEnumIDs,
		aggs:       specs,
		aggTypes:   aggTypes,
		intermPRQL: intermPRQL,
		inPRQLCols: inPRQL,
		postEvals:  postEvals,
		outSchema:  outSchema,
		prqlCols:   outPRQL,
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledHashAgg) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledHashAgg) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledHashAgg) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &hashAggOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
		child:  child,
	}, nil
}

type aggGroupEntry struct {
	hash uint64
	next int32
}

type aggColKind uint8

const (
	aggColCount aggColKind = iota
	aggColSumInt
	aggColSumFloat
	aggColAvg
	aggColStddev
	aggColBool
	aggColMinMaxInt
	aggColMinMaxFloat
	aggColGeneric
)

type aggColumn struct {
	kind     aggColKind
	isMin    bool
	isAll    bool
	bytesPer int64
	counts   []int64
	iVals    []int64
	fVals    []float64
	fComps   []float64
	m2s      []float64
	hasVal   []bool
	flags    []uint8
	states   []aggState
}

func newAggColumn(spec *compiledAggSpec) aggColumn {
	switch spec.kind {
	case aggCountAll, aggCountCol:
		return aggColumn{kind: aggColCount, bytesPer: 8}
	case aggSumInt:
		return aggColumn{kind: aggColSumInt, bytesPer: 9}
	case aggSumFloat:
		return aggColumn{kind: aggColSumFloat, bytesPer: 17}
	case aggAvg:
		return aggColumn{kind: aggColAvg, bytesPer: 24}
	case aggStddev:
		return aggColumn{kind: aggColStddev, bytesPer: 24}
	case aggAny:
		return aggColumn{kind: aggColBool, isAll: false, bytesPer: 1}
	case aggAll:
		return aggColumn{kind: aggColBool, isAll: true, bytesPer: 1}
	case aggMin, aggMax:
		isMin := spec.kind == aggMin
		switch spec.outType.Type {
		case record.TypeInt:
			return aggColumn{kind: aggColMinMaxInt, isMin: isMin, bytesPer: 9}
		case record.TypeFloat:
			return aggColumn{kind: aggColMinMaxFloat, isMin: isMin, bytesPer: 9}
		default:
			return aggColumn{kind: aggColGeneric, isMin: isMin, bytesPer: aggStateSizeBytes}
		}
	default:
		return aggColumn{kind: aggColGeneric, bytesPer: aggStateSizeBytes}
	}
}

func (c *aggColumn) appendGroup(mem memTracker) error {
	if mem != nil {
		if err := mem.Reserve(c.bytesPer); err != nil {
			return err
		}
	}
	switch c.kind {
	case aggColCount:
		c.counts = append(c.counts, 0)
	case aggColSumInt, aggColMinMaxInt:
		c.iVals = append(c.iVals, 0)
		c.hasVal = append(c.hasVal, false)
	case aggColSumFloat:
		c.fVals = append(c.fVals, 0)
		c.fComps = append(c.fComps, 0)
		c.hasVal = append(c.hasVal, false)
	case aggColAvg:
		c.counts = append(c.counts, 0)
		c.fVals = append(c.fVals, 0)
		c.fComps = append(c.fComps, 0)
	case aggColStddev:
		c.counts = append(c.counts, 0)
		c.fVals = append(c.fVals, 0)
		c.m2s = append(c.m2s, 0)
	case aggColBool:
		c.flags = append(c.flags, 0)
	case aggColMinMaxFloat:
		c.fVals = append(c.fVals, 0)
		c.hasVal = append(c.hasVal, false)
	default:
		c.states = append(c.states, aggState{})
	}
	return nil
}

func vectorNumericFloat(av *eval.Vector, row int, fnName string) (float64, error) {
	switch av.Type() {
	case record.TypeFloat:
		return av.Floats()[row], nil
	case record.TypeInt:
		return float64(av.Ints()[row]), nil
	default:
		return 0, fmt.Errorf("%w: %s requires numeric argument, got %s", record.ErrTypeMismatch, fnName, av.Type())
	}
}

func (c *aggColumn) addRowVec(
	gIdx int32,
	spec *compiledAggSpec,
	av *eval.Vector,
	row int,
	mem memTracker,
) (int64, error) {
	switch c.kind {
	case aggColCount:
		c.counts[gIdx]++
		return 0, nil
	case aggColSumInt:
		if av.Type() != record.TypeInt {
			return 0, fmt.Errorf("%w: sum requires int, got %s", record.ErrTypeMismatch, av.Type())
		}
		next, err := eval.AddInt64(c.iVals[gIdx], av.Ints()[row])
		if err != nil {
			return 0, err
		}
		c.iVals[gIdx] = next
		c.hasVal[gIdx] = true
		return 0, nil
	case aggColSumFloat:
		x, err := vectorNumericFloat(av, row, "sum")
		if err != nil {
			return 0, err
		}
		c.fVals[gIdx], c.fComps[gIdx] = neumaierAdd(c.fVals[gIdx], c.fComps[gIdx], x)
		c.hasVal[gIdx] = true
		return 0, nil
	case aggColAvg:
		x, err := vectorNumericFloat(av, row, "average")
		if err != nil {
			return 0, err
		}
		c.counts[gIdx]++
		c.fVals[gIdx], c.fComps[gIdx] = neumaierAdd(c.fVals[gIdx], c.fComps[gIdx], x)
		return 0, nil
	case aggColStddev:
		x, err := vectorNumericFloat(av, row, "stddev")
		if err != nil {
			return 0, err
		}
		c.counts[gIdx]++
		delta := x - c.fVals[gIdx]
		c.fVals[gIdx] += delta / float64(c.counts[gIdx])
		c.m2s[gIdx] += delta * (x - c.fVals[gIdx])
		return 0, nil
	case aggColBool:
		if av.Type() != record.TypeBool {
			return 0, fmt.Errorf("%w: %s requires bool, got %s", record.ErrTypeMismatch, spec.fnName, av.Type())
		}
		flag := c.flags[gIdx]
		if flag == 0 {
			flag = 1
		}
		b := av.Bools()[row]
		if (c.isAll && !b) || (!c.isAll && b) {
			flag = 2
		}
		c.flags[gIdx] = flag
		return 0, nil
	case aggColMinMaxInt:
		if av.Type() != record.TypeInt {
			return 0, fmt.Errorf("%w: cannot compare %s and int", record.ErrTypeMismatch, av.Type())
		}
		v := av.Ints()[row]
		if !c.hasVal[gIdx] || (c.isMin && v < c.iVals[gIdx]) || (!c.isMin && v > c.iVals[gIdx]) {
			c.iVals[gIdx] = v
			c.hasVal[gIdx] = true
		}
		return 0, nil
	case aggColMinMaxFloat:
		x, err := vectorNumericFloat(av, row, spec.fnName)
		if err != nil {
			return 0, err
		}
		if !c.hasVal[gIdx] {
			c.fVals[gIdx] = x
			c.hasVal[gIdx] = true
			return 0, nil
		}
		cr := valcmp.CompareFloat64(x, c.fVals[gIdx])
		if (c.isMin && cr < 0) || (!c.isMin && cr > 0) {
			c.fVals[gIdx] = x
		}
		return 0, nil
	default:
		st := &c.states[gIdx]
		if spec.kind == aggCountDistinct {
			if st.distinct == nil {
				st.distinct = &aggDistinctSet{enumID: spec.enumID}
			}
			return st.distinct.addFromVector(av, row, mem)
		}
		if (spec.kind == aggMin || spec.kind == aggMax) && st.hasVal {
			cr, err := eval.CompareVectorRowToValue(av, row, st.best, valcmp.OrderOptions{
				LeftEnumID:  spec.enumID,
				RightEnumID: spec.enumID,
			})
			if err != nil {
				return 0, err
			}
			if (c.isMin && cr >= 0) || (!c.isMin && cr <= 0) {
				return 0, nil
			}
		}
		return st.addNonNull(spec, av.GetValue(row), mem)
	}
}

func (c *aggColumn) finalizeRangeToVector(
	start, end int,
	spec *compiledAggSpec,
	dst *eval.Vector,
	mem memTracker,
) error {
	for gIdx := start; gIdx < end; gIdx++ {
		switch c.kind {
		case aggColCount:
			if err := dst.AppendValue(record.IntValue(c.counts[gIdx])); err != nil {
				return err
			}
		case aggColSumInt:
			if !c.hasVal[gIdx] {
				if err := dst.AppendNull(); err != nil {
					return err
				}
			} else if err := dst.AppendValue(record.IntValue(c.iVals[gIdx])); err != nil {
				return err
			}
		case aggColSumFloat:
			if !c.hasVal[gIdx] {
				if err := dst.AppendNull(); err != nil {
					return err
				}
			} else if err := dst.AppendValue(record.FloatValue(c.fVals[gIdx] + c.fComps[gIdx])); err != nil {
				return err
			}
		case aggColAvg:
			if c.counts[gIdx] == 0 {
				if err := dst.AppendNull(); err != nil {
					return err
				}
			} else if err := dst.AppendValue(record.FloatValue((c.fVals[gIdx] + c.fComps[gIdx]) / float64(c.counts[gIdx]))); err != nil {
				return err
			}
		case aggColStddev:
			if c.counts[gIdx] <= 1 {
				if err := dst.AppendNull(); err != nil {
					return err
				}
			} else {
				variance := c.m2s[gIdx] / float64(c.counts[gIdx]-1)
				if variance < 0 {
					variance = 0
				}
				if err := dst.AppendValue(record.FloatValue(math.Sqrt(variance))); err != nil {
					return err
				}
			}
		case aggColBool:
			flag := c.flags[gIdx]
			if flag == 0 {
				if err := dst.AppendNull(); err != nil {
					return err
				}
			} else {
				bv := flag == 2
				if c.isAll {
					bv = flag != 2
				}
				if err := dst.AppendValue(record.BoolValue(bv)); err != nil {
					return err
				}
			}
		case aggColMinMaxInt:
			if !c.hasVal[gIdx] {
				if err := dst.AppendNull(); err != nil {
					return err
				}
			} else if err := dst.AppendValue(record.IntValue(c.iVals[gIdx])); err != nil {
				return err
			}
		case aggColMinMaxFloat:
			if !c.hasVal[gIdx] {
				if err := dst.AppendNull(); err != nil {
					return err
				}
			} else if err := dst.AppendValue(record.FloatValue(c.fVals[gIdx])); err != nil {
				return err
			}
		default:
			val, err := c.states[gIdx].finalize(spec)
			if err != nil {
				return err
			}
			if err := appendAggCell(dst, val); err != nil {
				return err
			}
			c.states[gIdx].release(mem)
		}
	}
	return nil
}

func (c *aggColumn) release(mem memTracker) {
	for i := range c.states {
		c.states[i].release(mem)
	}
	c.counts = nil
	c.iVals = nil
	c.fVals = nil
	c.fComps = nil
	c.m2s = nil
	c.hasVal = nil
	c.flags = nil
	c.states = nil
}

type hashAggOp struct {
	opBase
	tmpl     *compiledHashAgg
	child    Operator
	memBatch eval.MemoryBatcher
	groups   []aggGroupEntry
	keyCols  []*eval.Vector
	// keyExactInts preserves exact >2^53 int64 grouping identity when a mixed
	// int/float key column widens to homogeneous TypeFloat for emission.
	keyExactInts []map[int]int64
	aggCols      []aggColumn
	buckets      []int32
	bucketMask   uint64
	bucketBytes  int64
	keyColTypes  []eval.ColumnType
	aggDynTypes  []eval.ColumnType
	built        bool
	emitPos      int
	childClosed  bool
	outChunk     *eval.Chunk
}

func (o *hashAggOp) releaseOutChunk() {
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
}

func (o *hashAggOp) releaseStorage() {
	o.releaseOutChunk()
	for i := range o.aggCols {
		o.aggCols[i].release(&o.memBatch)
	}
	for i := range o.keyCols {
		if o.keyCols[i] != nil {
			o.keyCols[i].Close()
			o.keyCols[i] = nil
		}
	}
	o.memBatch.ReleaseAll()
	o.bucketBytes = 0
	o.groups = nil
	o.keyCols = nil
	o.keyExactInts = nil
	o.aggCols = nil
	o.buckets = nil
	o.keyColTypes = nil
	o.aggDynTypes = nil
}

func (o *hashAggOp) Open(ctx context.Context) error {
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
	o.built = false
	o.emitPos = 0
	o.childClosed = false
	return o.child.Open(ctx)
}

func (o *hashAggOp) growBuckets() error {
	newCap := aggMinBuckets
	if len(o.buckets) > 0 {
		if len(o.buckets) > math.MaxInt/2 {
			return fmt.Errorf("%w: hash aggregate bucket overflow", ErrMemoryLimitExceeded)
		}
		newCap = len(o.buckets) * 2
	}
	newBytes := int64(newCap) * 4
	if err := o.memBatch.Reallocate(o.bucketBytes, newBytes); err != nil {
		return err
	}
	if newBytes > o.bucketBytes {
		o.stats.AllocBytes += newBytes - o.bucketBytes
	}
	o.bucketBytes = newBytes

	buckets := make([]int32, newCap)
	for i := range buckets {
		buckets[i] = -1
	}
	mask := uint64(newCap - 1)
	for i := range o.groups {
		b := o.groups[i].hash & mask
		o.groups[i].next = buckets[b]
		buckets[b] = int32(i)
	}
	o.buckets = buckets
	o.bucketMask = mask
	return nil
}

const (
	maxExactFloatInt      int64 = 1 << 53
	exactKeyIntEntryBytes int64 = 32
)

func widenHashAggKeyIntToFloat(
	src *eval.Vector,
	mem *eval.MemoryAccount,
	memBatch *eval.MemoryBatcher,
) (*eval.Vector, map[int]int64, int64, error) {
	n := src.Len()
	dst, err := eval.NewVector(eval.ColumnType{Type: record.TypeFloat, Nullable: true}, max(n, 16), mem)
	if err != nil {
		return nil, nil, 0, err
	}
	var exact map[int]int64
	var exactBytes int64
	ints := src.Ints()
	for r := range n {
		if src.IsNull(r) {
			if err := dst.AppendNull(); err != nil {
				dst.Close()
				return nil, nil, 0, err
			}
			continue
		}
		iv := ints[r]
		if iv < -maxExactFloatInt || iv > maxExactFloatInt {
			if memBatch != nil {
				if err := memBatch.Reserve(exactKeyIntEntryBytes); err != nil {
					dst.Close()
					return nil, nil, 0, err
				}
				exactBytes += exactKeyIntEntryBytes
			}
			if exact == nil {
				exact = make(map[int]int64)
			}
			exact[r] = iv
		}
		if err := dst.AppendValue(record.FloatValue(float64(iv))); err != nil {
			dst.Close()
			return nil, nil, 0, err
		}
	}
	delta := max(dst.EstimatedBytes()-src.EstimatedBytes(), 0) + exactBytes
	src.Close()
	return dst, exact, delta, nil
}

func (o *hashAggOp) findOrCreateGroup(
	keyVecs []*eval.Vector,
	keyBorrowed []bool,
	logicalRow, physRow int,
) (int32, error) {
	h := aggHashSeed
	for k, kv := range keyVecs {
		row := logicalRow
		if keyBorrowed[k] {
			row = physRow
		}
		hv, err := eval.HashVectorRow(h, kv, row)
		if err != nil {
			return -1, err
		}
		h = hv
	}

	if len(o.buckets) > 0 {
		b := h & o.bucketMask
		for gIdx := o.buckets[b]; gIdx >= 0; gIdx = o.groups[gIdx].next {
			if o.groups[gIdx].hash != h {
				continue
			}
			matched := true
			for k, kv := range keyVecs {
				row := logicalRow
				if keyBorrowed[k] {
					row = physRow
				}
				if o.keyCols[k] == nil {
					if !kv.IsNull(row) {
						matched = false
						break
					}
					continue
				}
				var c int
				var err error
				if k < len(o.keyExactInts) && o.keyExactInts[k] != nil {
					if exact, hasExact := o.keyExactInts[k][int(gIdx)]; hasExact {
						c, err = valcmp.CompareOrder(
							record.IntValue(exact),
							kv.GetValue(row),
							valcmp.OrderOptions{
								NullsFirst:  true,
								LeftEnumID:  o.tmpl.keyEnumIDs[k],
								RightEnumID: o.tmpl.keyEnumIDs[k],
							},
						)
						if err != nil {
							return -1, err
						}
						if c != 0 {
							matched = false
							break
						}
						continue
					}
				}
				c, err = eval.CompareVectorRows(o.keyCols[k], int(gIdx), kv, row, valcmp.OrderOptions{
					NullsFirst:  true,
					LeftEnumID:  o.tmpl.keyEnumIDs[k],
					RightEnumID: o.tmpl.keyEnumIDs[k],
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
				return gIdx, nil
			}
		}
	}

	if len(o.buckets) == 0 || (len(o.groups)+1)*2 > len(o.buckets) {
		if err := o.growBuckets(); err != nil {
			return -1, err
		}
	}

	if err := o.memBatch.Reserve(aggGroupBaseBytes); err != nil {
		return -1, err
	}
	o.stats.AllocBytes += aggGroupBaseBytes

	for k, kv := range keyVecs {
		row := logicalRow
		if keyBorrowed[k] {
			row = physRow
		}
		if o.keyCols[k] == nil {
			if kv.IsNull(row) {
				continue
			}
			kt := kv.ColumnType()
			kt.Nullable = true
			vec, err := eval.NewVector(kt, max(len(o.groups)+1, 16), o.mem)
			if err != nil {
				return -1, err
			}
			for range len(o.groups) {
				if err := vec.AppendNull(); err != nil {
					vec.Close()
					return -1, err
				}
			}
			o.keyCols[k] = vec
			o.keyColTypes[k] = kt
			o.stats.AllocBytes += vec.EstimatedBytes()
		}
		dst := o.keyCols[k]
		prevBytes := dst.EstimatedBytes()
		if kv.IsNull(row) {
			if err := dst.AppendNull(); err != nil {
				return -1, err
			}
		} else if dst.Type() == record.TypeInt && kv.Type() == record.TypeFloat {
			widened, exact, delta, err := widenHashAggKeyIntToFloat(dst, o.mem, &o.memBatch)
			if err != nil {
				return -1, err
			}
			if exact != nil {
				if o.keyExactInts == nil {
					o.keyExactInts = make([]map[int]int64, len(o.keyCols))
				}
				o.keyExactInts[k] = exact
			}
			o.stats.AllocBytes += delta
			o.keyCols[k] = widened
			o.keyColTypes[k] = widened.ColumnType()
			dst = widened
			prevBytes = dst.EstimatedBytes()
			if err := kv.CopyRowTo(row, dst); err != nil {
				return -1, err
			}
		} else if dst.Type() == record.TypeFloat && kv.Type() == record.TypeInt {
			iv := kv.Ints()[row]
			if iv < -maxExactFloatInt || iv > maxExactFloatInt {
				if err := o.memBatch.Reserve(exactKeyIntEntryBytes); err != nil {
					return -1, err
				}
				o.stats.AllocBytes += exactKeyIntEntryBytes
				if o.keyExactInts == nil {
					o.keyExactInts = make([]map[int]int64, len(o.keyCols))
				}
				if o.keyExactInts[k] == nil {
					o.keyExactInts[k] = make(map[int]int64)
				}
				o.keyExactInts[k][len(o.groups)] = iv
			}
			if err := dst.AppendValue(record.FloatValue(float64(iv))); err != nil {
				return -1, err
			}
		} else if kv.Type() == record.TypeNull {
			if err := dst.AppendNull(); err != nil {
				return -1, err
			}
		} else {
			if err := kv.CopyRowTo(row, dst); err != nil {
				return -1, err
			}
		}
		if curBytes := dst.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
	}

	for a := range o.aggCols {
		if err := o.aggCols[a].appendGroup(&o.memBatch); err != nil {
			return -1, err
		}
		o.stats.AllocBytes += o.aggCols[a].bytesPer
	}

	gIdx := int32(len(o.groups))
	b := h & o.bucketMask
	o.groups = append(o.groups, aggGroupEntry{
		hash: h,
		next: o.buckets[b],
	})
	o.buckets[b] = gIdx
	return gIdx, nil
}

func closeNonBorrowedVectors(vecs []*eval.Vector, borrowed []bool) {
	for i, v := range vecs {
		if v != nil && !borrowed[i] {
			v.Close()
		}
	}
}

func (o *hashAggOp) buildGroups(ctx context.Context) error {
	o.built = true
	o.memBatch.Init(o.mem)
	o.keyColTypes = slices.Clone(o.tmpl.keyTypes)
	o.aggDynTypes = slices.Clone(o.tmpl.aggTypes)

	numKeys := len(o.tmpl.keyTypes)
	o.keyCols = make([]*eval.Vector, numKeys)
	for k, kt := range o.keyColTypes {
		if kt.Type == record.TypeNull {
			continue
		}
		v, err := eval.NewVector(kt, 16, o.mem)
		if err != nil {
			return err
		}
		o.keyCols[k] = v
		o.stats.AllocBytes += v.EstimatedBytes()
	}

	o.aggCols = make([]aggColumn, len(o.tmpl.aggs))
	for a := range o.tmpl.aggs {
		o.aggCols[a] = newAggColumn(&o.tmpl.aggs[a])
	}

	inEvalCtx := o.evalContext(o.tmpl.inPRQLCols)
	keyVecs := make([]*eval.Vector, len(o.tmpl.keyEvals))
	keyBorrowed := make([]bool, len(o.tmpl.keyEvals))
	argVecs := make([]*eval.Vector, len(o.tmpl.aggs))
	argBorrowed := make([]bool, len(o.tmpl.aggs))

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

		clear(keyVecs)
		clear(keyBorrowed)
		for k, ev := range o.tmpl.keyEvals {
			v, br, kAlloc, kErr := eval.BorrowOrEvalVector(ctx, ev, inChunk, o.mem, inEvalCtx)
			if kErr != nil {
				closeNonBorrowedVectors(keyVecs, keyBorrowed)
				return kErr
			}
			o.stats.AllocBytes += kAlloc
			keyVecs[k] = v
			keyBorrowed[k] = br
		}

		clear(argVecs)
		clear(argBorrowed)
		for a := range o.tmpl.aggs {
			if o.tmpl.aggs[a].argEval == nil {
				continue
			}
			v, br, aAlloc, aErr := eval.BorrowOrEvalVector(ctx, o.tmpl.aggs[a].argEval, inChunk, o.mem, inEvalCtx)
			if aErr != nil {
				closeNonBorrowedVectors(argVecs, argBorrowed)
				closeNonBorrowedVectors(keyVecs, keyBorrowed)
				return aErr
			}
			o.stats.AllocBytes += aAlloc
			argVecs[a] = v
			argBorrowed[a] = br
		}

		for k, kv := range keyVecs {
			if o.tmpl.keyTypes[k].Type != record.TypeNull {
				continue
			}
			curT := o.keyColTypes[k].Type
			if curT != record.TypeNull && curT != record.TypeInt && curT != record.TypeFloat {
				continue
			}
			o.keyColTypes[k] = unifyDynamicColumnType(o.keyColTypes[k], record.NullValue(), false)
			for i := range n {
				row := i
				if keyBorrowed[k] {
					row = inChunk.RowIndex(i)
				}
				if !kv.IsNull(row) {
					o.keyColTypes[k] = unifyDynamicColumnType(
						o.keyColTypes[k],
						kv.GetValue(row),
						o.keyColTypes[k].Type == record.TypeNull,
					)
					nt := o.keyColTypes[k].Type
					if nt != record.TypeNull && nt != record.TypeInt && nt != record.TypeFloat {
						break
					}
				}
			}
		}
		for a := range o.tmpl.aggs {
			if o.tmpl.aggTypes[a].Type != record.TypeNull || argVecs[a] == nil {
				continue
			}
			av := argVecs[a]
			for i := range n {
				row := i
				if argBorrowed[a] {
					row = inChunk.RowIndex(i)
				}
				if !av.IsNull(row) {
					o.aggDynTypes[a] = unifyDynamicColumnType(
						o.aggDynTypes[a],
						av.GetValue(row),
						o.aggDynTypes[a].Type == record.TypeNull,
					)
				}
			}
		}

		for i := range n {
			phys := inChunk.RowIndex(i)
			gIdx, err := o.findOrCreateGroup(keyVecs, keyBorrowed, i, phys)
			if err != nil {
				closeNonBorrowedVectors(argVecs, argBorrowed)
				closeNonBorrowedVectors(keyVecs, keyBorrowed)
				return err
			}
			for a := range o.tmpl.aggs {
				spec := &o.tmpl.aggs[a]
				if spec.kind == aggCountAll {
					o.aggCols[a].counts[gIdx]++
					continue
				}
				av := argVecs[a]
				row := i
				if argBorrowed[a] {
					row = phys
				}
				if av.IsNull(row) {
					continue
				}
				alloc, err := o.aggCols[a].addRowVec(gIdx, spec, av, row, &o.memBatch)
				o.stats.AllocBytes += alloc
				if err != nil {
					closeNonBorrowedVectors(argVecs, argBorrowed)
					closeNonBorrowedVectors(keyVecs, keyBorrowed)
					return err
				}
			}
		}

		closeNonBorrowedVectors(argVecs, argBorrowed)
		closeNonBorrowedVectors(keyVecs, keyBorrowed)
	}

	o.memBatch.FlushUnused()
	o.childClosed = true
	return o.child.Close()
}

func (o *hashAggOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o.releaseOutChunk()
	if o.closed {
		return nil, nil
	}
	if !o.built {
		if err := o.buildGroups(ctx); err != nil {
			o.releaseStorage()
			if !o.childClosed {
				o.childClosed = true
				_ = o.child.Close()
			}
			return nil, err
		}
	}
	if o.emitPos >= len(o.groups) {
		o.releaseStorage()
		return nil, nil
	}

	batchEnd := min(o.emitPos+eval.DefaultBatchSize, len(o.groups))
	batchN := batchEnd - o.emitPos

	intermTypes := make([]eval.ColumnType, 0, len(o.keyColTypes)+len(o.aggDynTypes))
	intermTypes = append(intermTypes, fallbackStorableTypes(o.keyColTypes)...)
	intermTypes = append(intermTypes, fallbackStorableTypes(o.aggDynTypes)...)

	intermChunk, err := eval.NewChunk(intermTypes, batchN, o.mem)
	if err != nil {
		o.releaseStorage()
		return nil, err
	}
	defer intermChunk.Close()
	o.stats.AllocBytes += intermChunk.EstimatedBytes()

	numKeys := len(o.keyColTypes)
	for k := range numKeys {
		src := o.keyCols[k]
		dst := intermChunk.Cols[k]
		if src == nil {
			for range batchN {
				if err := dst.AppendNull(); err != nil {
					o.releaseStorage()
					return nil, err
				}
			}
			continue
		}
		if src.ColumnType().Equal(dst.ColumnType()) {
			for gIdx := o.emitPos; gIdx < batchEnd; gIdx++ {
				if err := src.CopyRowTo(gIdx, dst); err != nil {
					o.releaseStorage()
					return nil, err
				}
			}
			continue
		}
		for gIdx := o.emitPos; gIdx < batchEnd; gIdx++ {
			if err := appendAggCell(dst, src.GetValue(gIdx)); err != nil {
				o.releaseStorage()
				return nil, err
			}
		}
	}
	for a := range o.tmpl.aggs {
		if err := o.aggCols[a].finalizeRangeToVector(
			o.emitPos, batchEnd, &o.tmpl.aggs[a], intermChunk.Cols[numKeys+a], &o.memBatch,
		); err != nil {
			o.releaseStorage()
			return nil, err
		}
	}
	intermChunk.Len = batchN

	out, pAlloc, err := evalPostChunk(ctx, intermChunk, o.tmpl.postEvals, o.evalContext(o.tmpl.intermPRQL), o.mem)
	o.stats.AllocBytes += pAlloc
	if err != nil {
		o.releaseStorage()
		return nil, err
	}

	o.emitPos = batchEnd
	o.outChunk = out
	o.stats.RowsOut += int64(batchN)
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *hashAggOp) Close() error {
	o.releaseStorage()
	o.closed = true
	if !o.childClosed {
		o.childClosed = true
		return o.child.Close()
	}
	return nil
}

func (o *hashAggOp) Children() []Operator { return []Operator{o.child} }
func (o *hashAggOp) Explain() ExplainNode {
	return o.buildExplain("HashAggregate", o.tmpl.explainStr, []Operator{o.child})
}

func (o *hashAggOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.built = false
	o.emitPos = 0
	o.childClosed = false
	return o.child.Rebind(params)
}
