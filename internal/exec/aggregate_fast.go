package exec

import (
	"cmp"
	"fmt"
	"math"
	"strings"

	"ghala.dev/internal/prql"
)

type flatAggKind uint8

const (
	flatAggCountRow flatAggKind = iota
	flatAggCountCol
	flatAggSum
	flatAggMin
	flatAggMax
	flatAggAvg
)

type flatAggSpec struct {
	kind   flatAggKind
	colIdx int
}

type flatAggSlot struct {
	iSum    int64
	fSum    float64
	count   int64
	best    any
	seen    bool
	isFloat bool
}

type fastKeyMode uint8

const (
	fastKeyUnset fastKeyMode = iota
	fastKeyString
	fastKeyInt64
	fastKeyMigrated
)

// compileFastAggPlan reports whether a grouped aggregate qualifies for the flat
// single-key fast path: one bare pathless column key and assignments composed
// strictly of count/sum/min/max/average over bare pathless columns or rows.
func compileFastAggPlan(
	keys []prql.Assignment,
	specs []aggSpec,
	assigns []prql.Assignment,
) (int, []flatAggSpec, bool) {
	if len(keys) != 1 || len(specs) != len(assigns) {
		return 0, nil, false
	}
	keyRef, ok := keys[0].Value.(*prql.ColumnRef)
	if !ok || keyRef == nil || len(keyRef.Path) != 0 || keyRef.Index < 0 {
		return 0, nil, false
	}
	fast := make([]flatAggSpec, len(assigns))
	for i, a := range assigns {
		call, ok := a.Value.(*prql.Call)
		if !ok {
			return 0, nil, false
		}
		var kind flatAggKind
		switch call.Func {
		case "std.count":
			if specs[i].arg == nil {
				fast[i] = flatAggSpec{kind: flatAggCountRow, colIdx: -1}
				continue
			}
			kind = flatAggCountCol
		case "std.sum":
			kind = flatAggSum
		case "std.min":
			kind = flatAggMin
		case "std.max":
			kind = flatAggMax
		case "std.average":
			kind = flatAggAvg
		default:
			return 0, nil, false
		}
		colRef, ok := specs[i].arg.(*prql.ColumnRef)
		if !ok || colRef == nil || len(colRef.Path) != 0 || colRef.Index < 0 {
			return 0, nil, false
		}
		fast[i] = flatAggSpec{kind: kind, colIdx: colRef.Index}
	}
	return keyRef.Index, fast, true
}

func rowColVal(row []any, idx int) any {
	if idx < 0 || idx >= len(row) {
		return nil
	}
	return row[idx]
}

func fastInt64Key(v any) (int64, bool) {
	switch val := v.(type) {
	case int64:
		return val, true
	case int:
		return int64(val), true
	case int32:
		return int64(val), true
	case float64:
		if math.IsNaN(val) {
			return 0, false
		}
		return integralKey(val)
	case float32:
		f := float64(val)
		if math.IsNaN(f) {
			return 0, false
		}
		return integralKey(f)
	default:
		return 0, false
	}
}

func (op *HashAggregateOperator) allocFastGroup(keyVal any) int {
	gi := len(op.fastKeys)
	op.fastKeys = append(op.fastKeys, keyVal)
	for range len(op.fastSpecs) {
		op.fastSlots = append(op.fastSlots, flatAggSlot{})
	}
	return gi
}

func (op *HashAggregateOperator) lookupOrCreateFastGroup(keyVal any) (int, bool) {
	if isNullValue(keyVal) {
		if op.nullGroupIdx < 0 {
			op.nullGroupIdx = op.allocFastGroup(keyVal)
		}
		return op.nullGroupIdx, false
	}

	switch op.fastMode {
	case fastKeyUnset:
		if s, ok := keyVal.(string); ok {
			op.fastMode = fastKeyString
			if op.strIdx == nil {
				op.strIdx = make(map[string]int, 16)
			}
			gi := op.allocFastGroup(s)
			op.strIdx[s] = gi
			return gi, false
		}
		if ik, ok := fastInt64Key(keyVal); ok {
			op.fastMode = fastKeyInt64
			if op.intIdx == nil {
				op.intIdx = make(map[int64]int, 16)
			}
			gi := op.allocFastGroup(keyVal)
			op.intIdx[ik] = gi
			return gi, false
		}
		return 0, true

	case fastKeyString:
		s, ok := keyVal.(string)
		if !ok {
			return 0, true
		}
		if gi, exists := op.strIdx[s]; exists {
			return gi, false
		}
		gi := op.allocFastGroup(s)
		op.strIdx[s] = gi
		return gi, false

	case fastKeyInt64:
		ik, ok := fastInt64Key(keyVal)
		if !ok {
			return 0, true
		}
		if gi, exists := op.intIdx[ik]; exists {
			return gi, false
		}
		gi := op.allocFastGroup(keyVal)
		op.intIdx[ik] = gi
		return gi, false

	default:
		return 0, true
	}
}

// migrateFastToGeneric moves groups accumulated in the flat representation into
// the generic map/groups index when an unsupported or mixed key type arrives
// mid-stream.
func (op *HashAggregateOperator) migrateFastToGeneric() {
	nSpecs := len(op.fastSpecs)
	op.index = make(map[string]*aggGroup, len(op.fastKeys)+16)
	op.groups = make([]*aggGroup, 0, len(op.fastKeys))
	if cap(op.keyVals) < 1 {
		op.keyVals = make([]any, 0, 1)
	} else {
		op.keyVals = op.keyVals[:0]
	}
	for gi, keyVal := range op.fastKeys {
		op.keyBuf = appendGroupKey(op.keyBuf[:0], keyVal)
		accs := make([]aggAccumulator, nSpecs)
		base := gi * nSpecs
		for si, spec := range op.fastSpecs {
			accs[si] = op.fastSlots[base+si].toAccumulator(spec.kind)
		}
		g := &aggGroup{
			keyValues: []any{keyVal},
			accs:      accs,
		}
		op.index[string(op.keyBuf)] = g
		op.groups = append(op.groups, g)
	}
	op.fastMode = fastKeyMigrated
	op.resetFastState()
}

func (op *HashAggregateOperator) resetFastState() {
	clear(op.fastKeys)
	op.fastKeys = op.fastKeys[:0]
	clear(op.fastSlots)
	op.fastSlots = op.fastSlots[:0]
	op.nullGroupIdx = -1
	clear(op.strIdx)
	clear(op.intIdx)
}

func (s *flatAggSlot) toAccumulator(kind flatAggKind) aggAccumulator {
	switch kind {
	case flatAggCountRow, flatAggCountCol:
		return &countAccumulator{n: s.count}
	case flatAggSum:
		return &sumAccumulator{
			iSum:    s.iSum,
			fSum:    s.fSum,
			seen:    s.seen,
			isFloat: s.isFloat,
		}
	case flatAggMin:
		return &minMaxAccumulator{best: s.best, seen: s.seen, max: false}
	case flatAggMax:
		return &minMaxAccumulator{best: s.best, seen: s.seen, max: true}
	case flatAggAvg:
		return &avgAccumulator{sum: s.fSum, count: s.count}
	default:
		return nil
	}
}

func (s *flatAggSlot) result(kind flatAggKind) any {
	switch kind {
	case flatAggCountRow, flatAggCountCol:
		return s.count
	case flatAggSum:
		if !s.seen {
			return nil
		}
		if s.isFloat {
			return s.fSum
		}
		return s.iSum
	case flatAggMin, flatAggMax:
		if !s.seen {
			return nil
		}
		return s.best
	case flatAggAvg:
		if s.count == 0 {
			return nil
		}
		return s.fSum / float64(s.count)
	default:
		return nil
	}
}

func (s *flatAggSlot) addSum(val any) error {
	if isNullValue(val) {
		return nil
	}
	if !s.isFloat {
		if iv, ok := val.(int64); ok {
			s.iSum += iv
			s.seen = true
			return nil
		}
		if iv, ok := toInt64(val); ok {
			s.iSum += iv
			s.seen = true
			return nil
		}
	}
	f, ok := toFloat64(val)
	if !ok {
		return fmt.Errorf("sum: cannot add %T", val)
	}
	if !s.isFloat {
		s.fSum = float64(s.iSum)
		s.isFloat = true
	}
	s.fSum += f
	s.seen = true
	return nil
}

func (s *flatAggSlot) addAvg(val any) error {
	if isNullValue(val) {
		return nil
	}
	switch v := val.(type) {
	case int64:
		s.fSum += float64(v)
		s.count++
		return nil
	case float64:
		s.fSum += v
		s.count++
		return nil
	default:
		f, ok := toFloat64(val)
		if !ok {
			return fmt.Errorf("average: cannot average %T", val)
		}
		s.fSum += f
		s.count++
		return nil
	}
}

func (s *flatAggSlot) addMinMax(val any, isMax bool) {
	if isNullValue(val) {
		return
	}
	if !s.seen {
		s.best = val
		s.seen = true
		return
	}
	c := compareFastVal(val, s.best)
	if (isMax && c > 0) || (!isMax && c < 0) {
		s.best = val
	}
}

func compareFastVal(val, best any) int {
	switch v := val.(type) {
	case int64:
		if b, ok := best.(int64); ok {
			return cmp.Compare(v, b)
		}
	case float64:
		if b, ok := best.(float64); ok {
			return compareFloats(v, b)
		}
	case string:
		if b, ok := best.(string); ok {
			return strings.Compare(v, b)
		}
	}
	return CompareValues(val, best)
}

func (op *HashAggregateOperator) accumulateFastRow(row []any) error {
	keyVal := rowColVal(row, op.fastKeyCol)
	gi, needMigrate := op.lookupOrCreateFastGroup(keyVal)
	if needMigrate {
		op.migrateFastToGeneric()
		tup := Tuple{Values: row}
		return op.accumulate(&tup)
	}
	nSpecs := len(op.fastSpecs)
	slots := op.fastSlots[gi*nSpecs : (gi+1)*nSpecs]
	for si, spec := range op.fastSpecs {
		switch spec.kind {
		case flatAggCountRow:
			slots[si].count++
		case flatAggCountCol:
			if !isNullValue(rowColVal(row, spec.colIdx)) {
				slots[si].count++
			}
		case flatAggSum:
			if err := slots[si].addSum(rowColVal(row, spec.colIdx)); err != nil {
				return err
			}
		case flatAggMin:
			slots[si].addMinMax(rowColVal(row, spec.colIdx), false)
		case flatAggMax:
			slots[si].addMinMax(rowColVal(row, spec.colIdx), true)
		case flatAggAvg:
			if err := slots[si].addAvg(rowColVal(row, spec.colIdx)); err != nil {
				return err
			}
		}
	}
	return nil
}
