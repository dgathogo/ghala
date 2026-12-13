package exec

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"time"
	"unsafe"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const (
	aggHashSeed           uint64 = 0x9e3779b97f4a7c15
	aggMinBuckets         int    = 16
	aggGroupBaseBytes     int64  = int64(unsafe.Sizeof(aggGroupEntry{}))
	aggValueSlotBytes     int64  = int64(unsafe.Sizeof(record.Value{}))
	aggStateSizeBytes     int64  = int64(unsafe.Sizeof(aggState{}))
	aggDistinctEntryBytes int64  = int64(unsafe.Sizeof(aggDistinctEntry{}))
	aggConcatElemOverhead int64  = 24
)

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
	argEval *ExprEvaluator
	outType ColumnType
	enumID  int
	prqlCol prql.Column
	fnName  string
}

// ---------------------------------------------------------------------------
// Distinct Set (WorkMem-bounded, valcmp.HashValue + CompareOrder)
// ---------------------------------------------------------------------------

type aggDistinctEntry struct {
	val  record.Value
	hash uint64
	next int32
}

type aggDistinctSet struct {
	entries         []aggDistinctEntry
	buckets         []int32
	bucketMask      uint64
	entriesReserved int64
	bucketsReserved int64
	enumID          int
}

func (s *aggDistinctSet) add(v record.Value, mem *MemoryAccount) (int64, error) {
	h, err := valcmp.HashValue(aggHashSeed, v)
	if err != nil {
		return 0, err
	}
	if len(s.buckets) > 0 {
		opts := valcmp.OrderOptions{
			NullsFirst:  true,
			LeftEnumID:  s.enumID,
			RightEnumID: s.enumID,
		}
		b := h & s.bucketMask
		for idx := s.buckets[b]; idx >= 0; idx = s.entries[idx].next {
			if s.entries[idx].hash != h {
				continue
			}
			c, cerr := valcmp.CompareOrder(s.entries[idx].val, v, opts)
			if cerr != nil {
				return 0, cerr
			}
			if c == 0 {
				return 0, nil
			}
		}
	}

	var alloc int64
	if len(s.buckets) == 0 || (len(s.entries)+1)*2 > len(s.buckets) {
		newCap := aggMinBuckets
		if len(s.buckets) > 0 {
			if len(s.buckets) > math.MaxInt/2 {
				return 0, fmt.Errorf("%w: distinct bucket table overflow", ErrMemoryLimitExceeded)
			}
			newCap = len(s.buckets) * 2
		}
		newBytes := int64(newCap) * 4
		if mem != nil {
			if err := mem.Reallocate(s.bucketsReserved, newBytes); err != nil {
				return 0, err
			}
		}
		if newBytes > s.bucketsReserved {
			alloc += newBytes - s.bucketsReserved
		}
		s.bucketsReserved = newBytes
		buckets := make([]int32, newCap)
		for i := range buckets {
			buckets[i] = -1
		}
		mask := uint64(newCap - 1)
		for i := range s.entries {
			b := s.entries[i].hash & mask
			s.entries[i].next = buckets[b]
			buckets[b] = int32(i)
		}
		s.buckets = buckets
		s.bucketMask = mask
	}

	cloned := v.Clone()
	entryBytes := aggDistinctEntryBytes + valueHeapBytes(cloned)
	if mem != nil {
		if err := mem.Reserve(entryBytes); err != nil {
			return alloc, err
		}
	}
	alloc += entryBytes
	s.entriesReserved += entryBytes

	idx := int32(len(s.entries))
	b := h & s.bucketMask
	s.entries = append(s.entries, aggDistinctEntry{
		val:  cloned,
		hash: h,
		next: s.buckets[b],
	})
	s.buckets[b] = idx
	return alloc, nil
}

func (s *aggDistinctSet) release(mem *MemoryAccount) {
	if s == nil {
		return
	}
	if mem != nil {
		if s.entriesReserved > 0 {
			mem.Release(s.entriesReserved)
		}
		if s.bucketsReserved > 0 {
			mem.Release(s.bucketsReserved)
		}
	}
	s.entriesReserved = 0
	s.bucketsReserved = 0
	s.entries = nil
	s.buckets = nil
}

// ---------------------------------------------------------------------------
// Shared Accumulator State
// ---------------------------------------------------------------------------

type aggState struct {
	count         int64
	hasVal        bool
	sawFalse      bool
	anyTrue       bool
	iSum          int64
	fSum          float64
	fComp         float64
	mean          float64
	m2            float64
	best          record.Value
	bestReserved  int64
	distinct      *aggDistinctSet
	elems         [][]byte
	payloadBytes  int64
	elemsReserved int64
}

func toNumericFloat(v record.Value, fnName string) (float64, error) {
	switch v.Type() {
	case record.TypeInt:
		return float64(v.Int64()), nil
	case record.TypeFloat:
		return v.Float64(), nil
	default:
		return 0, fmt.Errorf("%w: %s requires numeric argument, got %s", record.ErrTypeMismatch, fnName, v.Type())
	}
}

func neumaierAdd(sum, comp, x float64) (float64, float64) {
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return sum + x, 0
	}
	t := sum + x
	if math.IsInf(t, 0) || math.IsNaN(t) {
		return t, 0
	}
	if math.Abs(sum) >= math.Abs(x) {
		comp += (sum - t) + x
	} else {
		comp += (x - t) + sum
	}
	return t, comp
}

func (s *aggState) addNonNull(spec *compiledAggSpec, v record.Value, mem *MemoryAccount) (int64, error) {
	switch spec.kind {
	case aggCountAll, aggCountCol:
		s.count++
		return 0, nil

	case aggCountDistinct:
		if s.distinct == nil {
			s.distinct = &aggDistinctSet{enumID: spec.enumID}
		}
		return s.distinct.add(v, mem)

	case aggSumInt:
		if v.Type() != record.TypeInt {
			return 0, fmt.Errorf("%w: sum requires int, got %s", record.ErrTypeMismatch, v.Type())
		}
		next, err := addInt64(s.iSum, v.Int64())
		if err != nil {
			return 0, err
		}
		s.iSum = next
		s.hasVal = true
		return 0, nil

	case aggSumFloat:
		x, err := toNumericFloat(v, "sum")
		if err != nil {
			return 0, err
		}
		s.fSum, s.fComp = neumaierAdd(s.fSum, s.fComp, x)
		s.hasVal = true
		return 0, nil

	case aggMin, aggMax:
		isMin := spec.kind == aggMin
		if !s.hasVal {
			cloned := v.Clone()
			nb := valueHeapBytes(cloned)
			if mem != nil && nb > 0 {
				if err := mem.Reserve(nb); err != nil {
					return 0, err
				}
			}
			s.best = cloned
			s.bestReserved = nb
			s.hasVal = true
			return nb, nil
		}
		opts := valcmp.OrderOptions{LeftEnumID: spec.enumID, RightEnumID: spec.enumID}
		c, err := valcmp.CompareOrder(v, s.best, opts)
		if err != nil {
			return 0, err
		}
		if (isMin && c < 0) || (!isMin && c > 0) {
			cloned := v.Clone()
			nb := valueHeapBytes(cloned)
			var delta int64
			if mem != nil {
				if err := mem.Reallocate(s.bestReserved, nb); err != nil {
					return 0, err
				}
			}
			if nb > s.bestReserved {
				delta = nb - s.bestReserved
			}
			s.best = cloned
			s.bestReserved = nb
			return delta, nil
		}
		return 0, nil

	case aggAvg:
		x, err := toNumericFloat(v, "average")
		if err != nil {
			return 0, err
		}
		s.count++
		s.fSum, s.fComp = neumaierAdd(s.fSum, s.fComp, x)
		return 0, nil

	case aggStddev:
		x, err := toNumericFloat(v, "stddev")
		if err != nil {
			return 0, err
		}
		s.count++
		delta := x - s.mean
		s.mean += delta / float64(s.count)
		delta2 := x - s.mean
		s.m2 += delta * delta2
		return 0, nil

	case aggAny:
		if v.Type() != record.TypeBool {
			return 0, fmt.Errorf("%w: any requires bool, got %s", record.ErrTypeMismatch, v.Type())
		}
		s.hasVal = true
		if v.Bool() {
			s.anyTrue = true
		}
		return 0, nil

	case aggAll:
		if v.Type() != record.TypeBool {
			return 0, fmt.Errorf("%w: all requires bool, got %s", record.ErrTypeMismatch, v.Type())
		}
		s.hasVal = true
		if !v.Bool() {
			s.sawFalse = true
		}
		return 0, nil

	case aggConcatArray:
		raw, err := valueToJSONBBytes(v)
		if err != nil {
			return 0, err
		}
		newCount := len(s.elems) + 1
		if newCount > jsonb.MaxVarLength/8 {
			return 0, record.ErrValueTooLarge
		}
		projectedTotal := int64(9) + int64(newCount)*8 + s.payloadBytes + int64(len(raw))
		if projectedTotal > jsonb.MaxVarLength {
			return 0, record.ErrValueTooLarge
		}
		delta := int64(len(raw)) + aggConcatElemOverhead
		if mem != nil {
			if err := mem.Reserve(delta); err != nil {
				return 0, err
			}
		}
		s.elems = append(s.elems, raw)
		s.payloadBytes += int64(len(raw))
		s.elemsReserved += delta
		return delta, nil

	default:
		return 0, fmt.Errorf("%w: unsupported aggregate kind %d", ErrUnimplemented, spec.kind)
	}
}

func (s *aggState) finalize(spec *compiledAggSpec) (record.Value, error) {
	switch spec.kind {
	case aggCountAll, aggCountCol:
		return record.IntValue(s.count), nil
	case aggCountDistinct:
		if s.distinct == nil {
			return record.IntValue(0), nil
		}
		return record.IntValue(int64(len(s.distinct.entries))), nil
	case aggSumInt:
		if !s.hasVal {
			return record.NullValue(), nil
		}
		return record.IntValue(s.iSum), nil
	case aggSumFloat:
		if !s.hasVal {
			return record.NullValue(), nil
		}
		return record.FloatValue(s.fSum + s.fComp), nil
	case aggMin, aggMax:
		if !s.hasVal {
			return record.NullValue(), nil
		}
		return s.best.Clone(), nil
	case aggAvg:
		if s.count == 0 {
			return record.NullValue(), nil
		}
		return record.FloatValue((s.fSum + s.fComp) / float64(s.count)), nil
	case aggStddev:
		if s.count <= 1 {
			return record.NullValue(), nil
		}
		variance := s.m2 / float64(s.count-1)
		if variance < 0 {
			variance = 0
		}
		return record.FloatValue(math.Sqrt(variance)), nil
	case aggAny:
		if !s.hasVal {
			return record.NullValue(), nil
		}
		return record.BoolValue(s.anyTrue), nil
	case aggAll:
		if !s.hasVal {
			return record.NullValue(), nil
		}
		return record.BoolValue(!s.sawFalse), nil
	case aggConcatArray:
		if len(s.elems) == 0 {
			return record.NullValue(), nil
		}
		elemCount := len(s.elems)
		dirSize := elemCount * 8
		payloadStart := 9 + dirSize
		total := payloadStart + int(s.payloadBytes)
		buf := make([]byte, 0, total)
		buf = append(buf, byte(jsonb.TypeArray))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(total))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(elemCount))
		dirStart := len(buf)
		buf = buf[:dirStart+dirSize]
		offset := payloadStart
		for i, raw := range s.elems {
			dirPos := dirStart + i*8
			binary.LittleEndian.PutUint32(buf[dirPos:dirPos+4], uint32(offset))
			binary.LittleEndian.PutUint32(buf[dirPos+4:dirPos+8], uint32(len(raw)))
			buf = append(buf, raw...)
			offset += len(raw)
		}
		return record.JSONBValue(buf)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported aggregate kind %d", ErrUnimplemented, spec.kind)
	}
}

func (s *aggState) release(mem *MemoryAccount) {
	if s.distinct != nil {
		s.distinct.release(mem)
		s.distinct = nil
	}
	if mem != nil {
		if s.bestReserved > 0 {
			mem.Release(s.bestReserved)
		}
		if s.elemsReserved > 0 {
			mem.Release(s.elemsReserved)
		}
	}
	s.bestReserved = 0
	s.elemsReserved = 0
	s.best = record.Value{}
	s.elems = nil
	s.payloadBytes = 0
}

// ---------------------------------------------------------------------------
// Compilation Helpers for Aggregate & PostExprs
// ---------------------------------------------------------------------------

func exprIsDynamic(e prql.Expr, schema []prql.Column) bool {
	ref, ok := e.(*prql.ColumnRef)
	if !ok || ref.Index < 0 || ref.Index >= len(schema) {
		return false
	}
	col := schema[ref.Index]
	for _, fid := range ref.Path {
		var found *prql.Column
		for i := range col.Fields {
			if col.Fields[i].FieldID == fid {
				found = &col.Fields[i]
				break
			}
		}
		if found == nil {
			return false
		}
		col = *found
	}
	return col.Type == prql.TypeUnknown || col.Type == prql.TypeNull
}

func compileAggSpecs(
	aggs []plan.AggregateCall,
	inTypes []ColumnType,
	inPRQL []prql.Column,
) ([]compiledAggSpec, []ColumnType, []prql.Column, error) {
	specs := make([]compiledAggSpec, len(aggs))
	outTypes := make([]ColumnType, len(aggs))
	prqlCols := make([]prql.Column, len(aggs))

	for i, a := range aggs {
		var (
			kind    aggKind
			argEval *ExprEvaluator
			outT    ColumnType
			enumID  int
			err     error
		)
		compileSingleArg := func() error {
			if len(a.Args) != 1 || a.Args[0].Value == nil {
				return fmt.Errorf("%w: aggregate %q requires 1 argument", ErrInvalidArgument, a.Func)
			}
			argEval, err = NewExprEvaluatorWithSchema(a.Args[0].Value, inTypes, inPRQL)
			return err
		}

		switch a.Func {
		case "std.count":
			if len(a.Args) > 1 {
				return nil, nil, nil, fmt.Errorf("%w: count takes at most 1 argument", ErrInvalidArgument)
			}
			if len(a.Args) == 0 {
				kind = aggCountAll
			} else if _, isRow := a.Args[0].Value.(*prql.RowRef); isRow {
				kind = aggCountAll
			} else {
				if err := compileSingleArg(); err != nil {
					return nil, nil, nil, err
				}
				kind = aggCountCol
			}
			outT = ColumnType{Type: record.TypeInt, Nullable: false}

		case "std.count_distinct":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			kind = aggCountDistinct
			outT = ColumnType{Type: record.TypeInt, Nullable: false}
			enumID = argEval.OutputType().EnumID

		case "std.sum":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			argT := argEval.OutputType()
			if argT.Type == record.TypeInt && a.Type != prql.TypeFloat {
				kind = aggSumInt
				outT = ColumnType{Type: record.TypeInt, Nullable: true}
			} else {
				kind = aggSumFloat
				outT = ColumnType{Type: record.TypeFloat, Nullable: true}
			}

		case "std.min", "std.max":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			if a.Func == "std.min" {
				kind = aggMin
			} else {
				kind = aggMax
			}
			outT = argEval.OutputType()
			outT.Nullable = true
			if exprIsDynamic(a.Args[0].Value, inPRQL) || outT.Type == record.TypeNull {
				outT = ColumnType{Type: record.TypeNull, Nullable: true, EnumID: a.EnumID}
			} else if !isStorableColumnType(outT) {
				rt := irTypeToRecordType(a.Type)
				if rt.ValidColumnType() && rt != record.TypeStruct {
					outT = ColumnType{Type: rt, Nullable: true, EnumID: a.EnumID}
				} else {
					outT = ColumnType{Type: record.TypeNull, Nullable: true, EnumID: a.EnumID}
				}
			}
			enumID = outT.EnumID

		case "std.average":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			kind = aggAvg
			outT = ColumnType{Type: record.TypeFloat, Nullable: true}

		case "std.stddev":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			kind = aggStddev
			outT = ColumnType{Type: record.TypeFloat, Nullable: true}

		case "std.any":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			kind = aggAny
			outT = ColumnType{Type: record.TypeBool, Nullable: true}

		case "std.all", "std.every":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			kind = aggAll
			outT = ColumnType{Type: record.TypeBool, Nullable: true}

		case "std.concat_array":
			if err := compileSingleArg(); err != nil {
				return nil, nil, nil, err
			}
			kind = aggConcatArray
			outT = ColumnType{Type: record.TypeJSON, Nullable: true}

		default:
			return nil, nil, nil, fmt.Errorf("%w: unsupported aggregate function %q", ErrUnimplemented, a.Func)
		}

		specs[i] = compiledAggSpec{
			kind:    kind,
			argEval: argEval,
			outType: outT,
			enumID:  enumID,
			prqlCol: prql.Column{
				Name:     a.Name,
				Segments: slices.Clone(a.Segments),
				Type:     a.Type,
				TypeName: a.TypeName,
				EnumID:   a.EnumID,
				Fields:   clonePRQLCols(a.Fields),
			},
			fnName: a.Func,
		}
		outTypes[i] = outT
		prqlCols[i] = specs[i].prqlCol
	}

	return specs, outTypes, prqlCols, nil
}

func compilePostExprs(
	postExprs []prql.Expr,
	outputCols []prql.Column,
	intermTypes []ColumnType,
	intermPRQL []prql.Column,
) ([]*ExprEvaluator, []ColumnType, []prql.Column, error) {
	if len(postExprs) != len(outputCols) {
		return nil, nil, nil, fmt.Errorf(
			"%w: aggregate post-expression count %d != output column count %d",
			ErrInvalidArgument, len(postExprs), len(outputCols),
		)
	}
	evals := make([]*ExprEvaluator, len(postExprs))
	outTypes := make([]ColumnType, len(postExprs))
	for i, expr := range postExprs {
		ev, err := NewExprEvaluatorWithSchema(expr, intermTypes, intermPRQL)
		if err != nil {
			return nil, nil, nil, err
		}
		evals[i] = ev
		ct := ev.OutputType()
		if !isStorableColumnType(ct) {
			ct = prqlColumnToColumnType(outputCols[i])
		}
		outTypes[i] = ct
	}
	return evals, outTypes, clonePRQLCols(outputCols), nil
}

func evalPostChunk(
	ctx context.Context,
	intermChunk *Chunk,
	postEvals []*ExprEvaluator,
	evalCtx *EvalContext,
	mem *MemoryAccount,
) (*Chunk, int64, error) {
	n := intermChunk.LogicalLen()
	vecs := make([]*Vector, len(postEvals))
	var alloc int64
	for i, ev := range postEvals {
		vec, err := ev.EvalBatchWithContext(ctx, intermChunk, mem, evalCtx)
		if err != nil {
			for j := range i {
				vecs[j].Close()
			}
			return nil, alloc, err
		}
		alloc += vec.EstimatedBytes()
		vecs[i] = vec
	}
	return &Chunk{
		Cols: vecs,
		Len:  n,
		mem:  mem,
	}, alloc, nil
}

func fallbackStorableTypes(types []ColumnType) []ColumnType {
	out := make([]ColumnType, len(types))
	for i, ct := range types {
		if !isStorableColumnType(ct) {
			out[i] = ColumnType{Type: record.TypeBool, Nullable: true}
		} else {
			out[i] = ct
		}
	}
	return out
}

func appendAggCell(dst *Vector, val record.Value) error {
	if val.IsNull() {
		return dst.AppendNull()
	}
	if dst.Type() == record.TypeFloat && val.Type() == record.TypeInt {
		return dst.AppendValue(record.FloatValue(float64(val.Int64())))
	}
	return dst.AppendValue(val)
}

func evalAggArgVectors(
	ctx context.Context,
	specs []compiledAggSpec,
	chunk *Chunk,
	mem *MemoryAccount,
	evalCtx *EvalContext,
) ([]*Vector, int64, error) {
	vecs := make([]*Vector, len(specs))
	var alloc int64
	for i := range specs {
		if specs[i].argEval == nil {
			continue
		}
		v, err := specs[i].argEval.EvalBatchWithContext(ctx, chunk, mem, evalCtx)
		if err != nil {
			closeVectorSlice(vecs[:i])
			return nil, alloc, err
		}
		alloc += v.EstimatedBytes()
		vecs[i] = v
	}
	return vecs, alloc, nil
}

// ---------------------------------------------------------------------------
// SimpleAggregate Operator (0 group keys; always emits exactly 1 row)
// ---------------------------------------------------------------------------

type countCellsKind uint8

const (
	countCellsNone countCellsKind = iota
	countCellsTable
	countCellsIndex
)

type compiledSimpleAgg struct {
	input          compiledNode
	aggs           []compiledAggSpec
	aggTypes       []ColumnType
	intermPRQL     []prql.Column
	inPRQLCols     []prql.Column
	postEvals      []*ExprEvaluator
	outSchema      []ColumnType
	prqlCols       []prql.Column
	countKind      countCellsKind
	countRoot      page.ID
	directCountOut bool
	explainStr     string
}

func isIdentityAggPostExprs(postExprs []prql.Expr, numAggs int) bool {
	if len(postExprs) != numAggs {
		return false
	}
	for i, e := range postExprs {
		ref, ok := e.(*prql.ColumnRef)
		if !ok || len(ref.Path) != 0 || ref.Index != i {
			return false
		}
	}
	return true
}

func compileSimpleAggregateNode(n *plan.PhysicalSimpleAggregate) (*compiledSimpleAgg, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: SimpleAggregate missing input", ErrInvalidArgument)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	inTypes := inNode.schema()
	inPRQL := inNode.prqlSchema()

	specs, aggTypes, intermPRQL, err := compileAggSpecs(n.Aggs, inTypes, inPRQL)
	if err != nil {
		return nil, err
	}
	postEvals, outSchema, outPRQL, err := compilePostExprs(n.PostExprs, n.OutputCols, aggTypes, intermPRQL)
	if err != nil {
		return nil, err
	}

	var countKind countCellsKind
	var countRoot page.ID
	allCountAll := len(specs) > 0
	for i := range specs {
		if specs[i].kind != aggCountAll {
			allCountAll = false
			break
		}
	}
	if allCountAll {
		switch in := n.Input.(type) {
		case *plan.PhysicalTableScan:
			if in.Table != nil && in.RowKeyRange == nil && in.LimitHint == 0 {
				countKind = countCellsTable
				countRoot = in.Table.RootPageID
			}
		case *plan.PhysicalIndexScan:
			if in.Index != nil && len(in.KeyBounds) == 0 && in.LimitHint == 0 {
				countKind = countCellsIndex
				countRoot = in.Index.RootPageID
			}
		}
	}
	directCountOut := countKind != countCellsNone &&
		len(outSchema) == len(specs) &&
		isIdentityAggPostExprs(n.PostExprs, len(specs))

	return &compiledSimpleAgg{
		input:          inNode,
		aggs:           specs,
		aggTypes:       aggTypes,
		intermPRQL:     intermPRQL,
		inPRQLCols:     inPRQL,
		postEvals:      postEvals,
		outSchema:      outSchema,
		prqlCols:       outPRQL,
		countKind:      countKind,
		countRoot:      countRoot,
		directCountOut: directCountOut,
		explainStr:     n.Explain(),
	}, nil
}

func (c *compiledSimpleAgg) schema() []ColumnType      { return c.outSchema }
func (c *compiledSimpleAgg) prqlSchema() []prql.Column { return c.prqlCols }
func (c *compiledSimpleAgg) instantiate(env *execEnv, params Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &simpleAggOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
		child:  child,
	}, nil
}

type simpleAggOp struct {
	opBase
	tmpl        *compiledSimpleAgg
	child       Operator
	states      []aggState
	dynTypes    []ColumnType
	outChunk    *Chunk
	emitted     bool
	childClosed bool
}

func (o *simpleAggOp) releaseStorage() {
	for i := range o.states {
		o.states[i].release(o.mem)
	}
	o.states = nil
	o.dynTypes = nil
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
}

func (o *simpleAggOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.emitted = false
	if o.tmpl.countKind != countCellsNone {
		o.childClosed = true
		return nil
	}
	o.childClosed = false
	return o.child.Open(ctx)
}

func (o *simpleAggOp) countCellsFast(ctx context.Context) (int64, error) {
	if o.env.pageReader == nil {
		return 0, fmt.Errorf("%w: SimpleAggregate CountCells requires PageReader", ErrInvalidArgument)
	}
	reader := countingPageReader{inner: o.env.pageReader}
	var total int64
	var err error
	if o.tmpl.countKind == countCellsIndex {
		total, err = btree.Index{Root: o.tmpl.countRoot}.CountCells(ctx, &reader)
	} else {
		total, err = btree.Table{Root: o.tmpl.countRoot}.CountCells(ctx, &reader)
	}
	o.stats.PagesRead += reader.reads
	if err != nil {
		return 0, err
	}
	o.stats.RowsIn += total
	return total, nil
}

func (o *simpleAggOp) accumulateInput(ctx context.Context) error {
	o.states = make([]aggState, len(o.tmpl.aggs))
	o.dynTypes = make([]ColumnType, len(o.tmpl.aggTypes))
	copy(o.dynTypes, o.tmpl.aggTypes)

	inEvalCtx := o.evalContext(o.tmpl.inPRQLCols)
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

		argVecs, vAlloc, err := evalAggArgVectors(ctx, o.tmpl.aggs, inChunk, o.mem, inEvalCtx)
		if err != nil {
			return err
		}
		o.stats.AllocBytes += vAlloc

		for a := range o.tmpl.aggs {
			spec := &o.tmpl.aggs[a]
			if spec.kind == aggCountAll {
				o.states[a].count += int64(n)
				continue
			}
			av := argVecs[a]
			if o.tmpl.aggTypes[a].Type == record.TypeNull && av != nil {
				o.dynTypes[a] = unifyDynamicColumnType(o.dynTypes[a], record.NullValue(), false)
				for i := range n {
					if !av.IsNull(i) {
						o.dynTypes[a] = unifyDynamicColumnType(
							o.dynTypes[a],
							av.GetValue(i),
							o.dynTypes[a].Type == record.TypeNull,
						)
					}
				}
			}
			for i := range n {
				if av.IsNull(i) {
					continue
				}
				alloc, err := o.states[a].addNonNull(spec, av.GetValue(i), o.mem)
				o.stats.AllocBytes += alloc
				if err != nil {
					closeVectorSlice(argVecs)
					return err
				}
			}
		}
		closeVectorSlice(argVecs)
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *simpleAggOp) Next(ctx context.Context) (*Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.emitted {
		o.releaseStorage()
		return nil, nil
	}
	o.emitted = true

	if o.tmpl.countKind != countCellsNone {
		total, err := o.countCellsFast(ctx)
		if err != nil {
			o.releaseStorage()
			return nil, err
		}
		if o.tmpl.directCountOut {
			outChunk, err := NewChunkWithMemory(o.outSchema, 1, o.mem)
			if err != nil {
				o.releaseStorage()
				return nil, err
			}
			for a := range o.tmpl.aggs {
				if err := outChunk.Cols[a].AppendValue(record.IntValue(total)); err != nil {
					outChunk.Close()
					o.releaseStorage()
					return nil, err
				}
			}
			outChunk.Len = 1
			o.outChunk = outChunk
			o.stats.AllocBytes += outChunk.EstimatedBytes()
			o.stats.RowsOut++
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
		o.states = make([]aggState, len(o.tmpl.aggs))
		for a := range o.tmpl.aggs {
			o.states[a].count = total
		}
		o.dynTypes = slices.Clone(o.tmpl.aggTypes)
	} else if err := o.accumulateInput(ctx); err != nil {
		o.releaseStorage()
		if !o.childClosed {
			o.childClosed = true
			_ = o.child.Close()
		}
		return nil, err
	}

	intermTypes := fallbackStorableTypes(o.dynTypes)
	intermChunk, err := NewChunkWithMemory(intermTypes, 1, o.mem)
	if err != nil {
		o.releaseStorage()
		return nil, err
	}
	defer intermChunk.Close()
	o.stats.AllocBytes += intermChunk.EstimatedBytes()

	for a := range o.tmpl.aggs {
		val, err := o.states[a].finalize(&o.tmpl.aggs[a])
		if err != nil {
			o.releaseStorage()
			return nil, err
		}
		if err := appendAggCell(intermChunk.Cols[a], val); err != nil {
			o.releaseStorage()
			return nil, err
		}
	}
	intermChunk.Len = 1

	out, pAlloc, err := evalPostChunk(ctx, intermChunk, o.tmpl.postEvals, o.evalContext(o.tmpl.intermPRQL), o.mem)
	o.stats.AllocBytes += pAlloc
	if err != nil {
		o.releaseStorage()
		return nil, err
	}
	for i := range o.states {
		o.states[i].release(o.mem)
	}
	o.states = nil

	o.outChunk = out
	o.stats.RowsOut += 1
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *simpleAggOp) Close() error {
	o.releaseStorage()
	o.closed = true
	if !o.childClosed {
		o.childClosed = true
		return o.child.Close()
	}
	return nil
}

func (o *simpleAggOp) Schema() []ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *simpleAggOp) Children() []Operator { return []Operator{o.child} }
func (o *simpleAggOp) Explain() ExplainNode {
	return o.buildExplain("SimpleAggregate", o.tmpl.explainStr, []Operator{o.child})
}
func (o *simpleAggOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *simpleAggOp) Rebind(params Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.emitted = false
	if o.tmpl.countKind != countCellsNone {
		o.childClosed = true
		return nil
	}
	o.childClosed = false
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// HashAggregate Operator (>= 1 group keys, WorkMem-bounded)
// ---------------------------------------------------------------------------

type compiledHashAgg struct {
	input      compiledNode
	keyEvals   []*ExprEvaluator
	keyTypes   []ColumnType
	keyEnumIDs []int
	aggs       []compiledAggSpec
	aggTypes   []ColumnType
	intermPRQL []prql.Column
	inPRQLCols []prql.Column
	postEvals  []*ExprEvaluator
	outSchema  []ColumnType
	prqlCols   []prql.Column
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

	keyEvals := make([]*ExprEvaluator, len(n.GroupKeys))
	keyTypes := make([]ColumnType, len(n.GroupKeys))
	keyEnumIDs := make([]int, len(n.GroupKeys))
	keyPRQL := make([]prql.Column, len(n.GroupKeys))
	for i, k := range n.GroupKeys {
		ev, err := NewExprEvaluatorWithSchema(k.Value, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		keyEvals[i] = ev
		kt := ev.OutputType()
		kt.Nullable = true
		if exprIsDynamic(k.Value, inPRQL) || kt.Type == record.TypeNull {
			kt = ColumnType{Type: record.TypeNull, Nullable: true, EnumID: kt.EnumID}
		}
		keyTypes[i] = kt
		keyEnumIDs[i] = kt.EnumID
		keyPRQL[i] = prql.Column{
			Name:     k.Name,
			Segments: slices.Clone(k.Segments),
			Type:     prql.TypeUnknown,
			EnumID:   kt.EnumID,
		}
	}

	specs, aggTypes, aggPRQL, err := compileAggSpecs(n.Aggs, inTypes, inPRQL)
	if err != nil {
		return nil, err
	}

	intermTypes := make([]ColumnType, 0, len(keyTypes)+len(aggTypes))
	intermTypes = append(intermTypes, keyTypes...)
	intermTypes = append(intermTypes, aggTypes...)
	intermPRQL := make([]prql.Column, 0, len(keyPRQL)+len(aggPRQL))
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

func (c *compiledHashAgg) schema() []ColumnType      { return c.outSchema }
func (c *compiledHashAgg) prqlSchema() []prql.Column { return c.prqlCols }
func (c *compiledHashAgg) instantiate(env *execEnv, params Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &hashAggOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
		child:  child,
		keyBuf: make([]record.Value, len(c.keyEvals)),
	}, nil
}

type aggGroupEntry struct {
	keys     []record.Value
	hash     uint64
	next     int32
	states   []aggState
	memBytes int64
}

type hashAggOp struct {
	opBase
	tmpl            *compiledHashAgg
	child           Operator
	groups          []aggGroupEntry
	buckets         []int32
	bucketMask      uint64
	groupsReserved  int64
	bucketsReserved int64
	keyColTypes     []ColumnType
	aggDynTypes     []ColumnType
	keyBuf          []record.Value
	built           bool
	emitPos         int
	childClosed     bool
	outChunk        *Chunk
}

func (o *hashAggOp) releaseOutChunk() {
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
}

func (o *hashAggOp) releaseStorage() {
	o.releaseOutChunk()
	for i := range o.groups {
		for a := range o.groups[i].states {
			o.groups[i].states[a].release(o.mem)
		}
	}
	if o.mem != nil {
		if o.groupsReserved > 0 {
			o.mem.Release(o.groupsReserved)
		}
		if o.bucketsReserved > 0 {
			o.mem.Release(o.bucketsReserved)
		}
	}
	o.groupsReserved = 0
	o.bucketsReserved = 0
	o.groups = nil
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
	for i := range o.groups {
		b := o.groups[i].hash & mask
		o.groups[i].next = buckets[b]
		buckets[b] = int32(i)
	}
	o.buckets = buckets
	o.bucketMask = mask
	return nil
}

func (o *hashAggOp) findOrCreateGroup(keyVecs []*Vector, row int) (int32, error) {
	h := aggHashSeed
	for k, kv := range keyVecs {
		v := kv.GetValue(row)
		o.keyBuf[k] = v
		hv, err := valcmp.HashValue(h, v)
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
			for k := range o.keyBuf {
				c, err := valcmp.CompareOrder(o.groups[gIdx].keys[k], o.keyBuf[k], valcmp.OrderOptions{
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

	clonedKeys := make([]record.Value, len(o.keyBuf))
	entryBytes := aggGroupBaseBytes +
		int64(len(clonedKeys))*aggValueSlotBytes +
		int64(len(o.tmpl.aggs))*aggStateSizeBytes
	for k, v := range o.keyBuf {
		ck := v.Clone()
		clonedKeys[k] = ck
		entryBytes += valueHeapBytes(ck)
	}
	if err := o.mem.Reserve(entryBytes); err != nil {
		return -1, err
	}
	o.groupsReserved += entryBytes
	o.stats.AllocBytes += entryBytes

	gIdx := int32(len(o.groups))
	b := h & o.bucketMask
	o.groups = append(o.groups, aggGroupEntry{
		keys:     clonedKeys,
		hash:     h,
		next:     o.buckets[b],
		states:   make([]aggState, len(o.tmpl.aggs)),
		memBytes: entryBytes,
	})
	o.buckets[b] = gIdx
	return gIdx, nil
}

func (o *hashAggOp) buildGroups(ctx context.Context) error {
	o.built = true
	o.keyColTypes = slices.Clone(o.tmpl.keyTypes)
	o.aggDynTypes = slices.Clone(o.tmpl.aggTypes)
	inEvalCtx := o.evalContext(o.tmpl.inPRQLCols)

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

		keyVecs, kAlloc, err := evalKeyVectors(ctx, o.tmpl.keyEvals, inChunk, o.mem, inEvalCtx)
		if err != nil {
			return err
		}
		o.stats.AllocBytes += kAlloc

		argVecs, aAlloc, err := evalAggArgVectors(ctx, o.tmpl.aggs, inChunk, o.mem, inEvalCtx)
		if err != nil {
			closeVectorSlice(keyVecs)
			return err
		}
		o.stats.AllocBytes += aAlloc

		for k, kv := range keyVecs {
			if o.tmpl.keyTypes[k].Type != record.TypeNull {
				continue
			}
			o.keyColTypes[k] = unifyDynamicColumnType(o.keyColTypes[k], record.NullValue(), false)
			for i := range n {
				if !kv.IsNull(i) {
					o.keyColTypes[k] = unifyDynamicColumnType(
						o.keyColTypes[k],
						kv.GetValue(i),
						o.keyColTypes[k].Type == record.TypeNull,
					)
				}
			}
		}
		for a := range o.tmpl.aggs {
			if o.tmpl.aggTypes[a].Type != record.TypeNull || argVecs[a] == nil {
				continue
			}
			av := argVecs[a]
			for i := range n {
				if !av.IsNull(i) {
					o.aggDynTypes[a] = unifyDynamicColumnType(
						o.aggDynTypes[a],
						av.GetValue(i),
						o.aggDynTypes[a].Type == record.TypeNull,
					)
				}
			}
		}

		for i := range n {
			gIdx, err := o.findOrCreateGroup(keyVecs, i)
			if err != nil {
				closeVectorSlice(argVecs)
				closeVectorSlice(keyVecs)
				return err
			}
			states := o.groups[gIdx].states
			for a := range o.tmpl.aggs {
				spec := &o.tmpl.aggs[a]
				if spec.kind == aggCountAll {
					states[a].count++
					continue
				}
				av := argVecs[a]
				if av.IsNull(i) {
					continue
				}
				alloc, err := states[a].addNonNull(spec, av.GetValue(i), o.mem)
				o.stats.AllocBytes += alloc
				if err != nil {
					closeVectorSlice(argVecs)
					closeVectorSlice(keyVecs)
					return err
				}
			}
		}

		closeVectorSlice(argVecs)
		closeVectorSlice(keyVecs)
	}

	o.childClosed = true
	return o.child.Close()
}

func (o *hashAggOp) Next(ctx context.Context) (*Chunk, error) {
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

	batchEnd := min(o.emitPos+DefaultBatchSize, len(o.groups))
	batchN := batchEnd - o.emitPos

	intermTypes := make([]ColumnType, 0, len(o.keyColTypes)+len(o.aggDynTypes))
	intermTypes = append(intermTypes, fallbackStorableTypes(o.keyColTypes)...)
	intermTypes = append(intermTypes, fallbackStorableTypes(o.aggDynTypes)...)

	intermChunk, err := NewChunkWithMemory(intermTypes, batchN, o.mem)
	if err != nil {
		o.releaseStorage()
		return nil, err
	}
	defer intermChunk.Close()
	o.stats.AllocBytes += intermChunk.EstimatedBytes()

	numKeys := len(o.keyColTypes)
	for gIdx := o.emitPos; gIdx < batchEnd; gIdx++ {
		grp := &o.groups[gIdx]
		for k, kv := range grp.keys {
			if err := appendAggCell(intermChunk.Cols[k], kv); err != nil {
				o.releaseStorage()
				return nil, err
			}
		}
		for a := range o.tmpl.aggs {
			val, err := grp.states[a].finalize(&o.tmpl.aggs[a])
			if err != nil {
				o.releaseStorage()
				return nil, err
			}
			if err := appendAggCell(intermChunk.Cols[numKeys+a], val); err != nil {
				o.releaseStorage()
				return nil, err
			}
			grp.states[a].release(o.mem)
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

func (o *hashAggOp) Schema() []ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *hashAggOp) Children() []Operator { return []Operator{o.child} }
func (o *hashAggOp) Explain() ExplainNode {
	return o.buildExplain("HashAggregate", o.tmpl.explainStr, []Operator{o.child})
}
func (o *hashAggOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *hashAggOp) Rebind(params Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.built = false
	o.emitPos = 0
	o.childClosed = false
	return o.child.Rebind(params)
}
