package exec

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

// ---------------------------------------------------------------------------
// IndexScan Operator (batched RowKey lookup for 16-frame deadlock safety)
// ---------------------------------------------------------------------------

type indexOnlyColSource uint8

const (
	idxColRowKey indexOnlyColSource = iota
	idxColKey
	idxColInclude
)

type indexOnlyColMapping struct {
	source indexOnlyColSource
	pos    int
}

func isLosslessKeyRecordType(t record.Type) bool {
	switch t {
	case record.TypeBool,
		record.TypeInt,
		record.TypeText,
		record.TypeBlob,
		record.TypeDate,
		record.TypeTime,
		record.TypeTimestamp,
		record.TypeUUID,
		record.TypeEnum:
		return true
	default:
		return false
	}
}

type compiledIndexScan struct {
	table         *catalog.TableDef
	index         *catalog.IndexDef
	recSchema     *record.Schema
	keySpecs      []record.KeyColumnSpec
	keyColIdxs    []int
	keySubCols    []int
	keyPaths      [][]int
	keyEvals      []*eval.ExprEvaluator
	keyNeedCols   [][]bool
	keyNeedAll    []bool
	keyIsDynamic  []bool
	projInts      []int
	recProjInts   []int
	rowKeyPos     int
	outSchema     []eval.ColumnType
	prqlCols      []ir.Column
	keyBounds     []compiledColRange
	reverse       bool
	unordered     bool
	indexOnly     bool
	needKey       bool
	needInclude   bool
	incSchema     *record.Schema
	indexOnlyMap  []indexOnlyColMapping
	limitHint     int64
	batchSizeHint int
	explainStr    string
}

func resolveCompositeIndexPath(
	colName string,
	colSpec record.ColumnSpec,
	rest []string,
) ([]int, record.ColumnSpec, error) {
	path := make([]int, 0, len(rest))
	curSpec := colSpec
	for _, seg := range rest {
		if curSpec.Type != record.TypeStruct || curSpec.StructSchema == nil {
			return nil, record.ColumnSpec{}, fmt.Errorf(
				"%w: field %q cannot be traversed on column %q", ErrInvalidArgument, seg, colName,
			)
		}
		subIdx := -1
		var subSpec record.ColumnSpec
		for j := range curSpec.StructSchema.NumColumns() {
			cs := curSpec.StructSchema.Column(j)
			if strings.EqualFold(cs.Name, seg) {
				subIdx = j
				subSpec = cs
				break
			}
		}
		if subIdx < 0 {
			return nil, record.ColumnSpec{}, fmt.Errorf(
				"%w: composite field %q not found on column %q", ErrInvalidArgument, seg, colName,
			)
		}
		path = append(path, subIdx)
		curSpec = subSpec
	}
	return path, curSpec, nil
}

func compileIndexScanNode(n *plan.PhysicalIndexScan) (*compiledIndexScan, error) {
	if n.Table == nil || n.Table.RecordSchema() == nil || n.Index == nil {
		return nil, fmt.Errorf("%w: IndexScan missing table or index", ErrInvalidArgument)
	}
	recSchema := n.Table.RecordSchema()
	projInts, recProjInts, rowKeyPos, err := splitProjectedCols(n.ProjectedCols, recSchema.NumColumns())
	if err != nil {
		return nil, err
	}
	if len(n.KeyBounds) > len(n.Index.Keys) {
		return nil, fmt.Errorf("%w: %d key bounds exceed %d index keys",
			ErrInvalidArgument, len(n.KeyBounds), len(n.Index.Keys))
	}
	tblColTypes := eval.ColumnTypesFromSchema(recSchema)
	for colIdx, colDef := range n.Table.Columns {
		if colIdx < len(tblColTypes) && colDef.EnumID != 0 {
			tblColTypes[colIdx].EnumID = colDef.EnumID
		}
	}
	numKeys := len(n.Index.Keys)
	specs := make([]record.KeyColumnSpec, numKeys)
	keyColIdxs := make([]int, numKeys)
	keySubCols := make([]int, numKeys)
	keyPaths := make([][]int, numKeys)
	keyEvals := make([]*eval.ExprEvaluator, numKeys)
	keyNeedCols := make([][]bool, numKeys)
	keyNeedAll := make([]bool, numKeys)
	keyIsDynamic := make([]bool, numKeys)
	for i, k := range n.Index.Keys {
		keyColIdxs[i] = -1
		keySubCols[i] = -1
		if k.Expr != nil {
			ev, err := eval.NewExprEvaluator(k.Expr, tblColTypes, nil)
			if err != nil {
				return nil, err
			}
			keyEvals[i] = ev
			needed := make([]bool, len(n.Table.Columns))
			needAll := false
			collectExecReferencedCols(k.Expr, needed, &needAll)
			keyNeedCols[i] = needed
			keyNeedAll[i] = needAll
			ct := ev.OutputType()
			rt := ct.Type
			enumID := ct.EnumID
			if !rt.ValidColumnType() {
				keyIsDynamic[i] = true
				specs[i] = record.KeyColumnSpec{
					Dynamic:    true,
					Desc:       false,
					NullsFirst: false,
				}
				continue
			}
			specs[i] = record.KeyColumnSpec{
				Type:       rt,
				Desc:       false,
				NullsFirst: false,
				EnumID:     enumID,
			}
			continue
		}
		if len(k.Segments) > 1 {
			_, colIdx, ok := n.Table.Column(k.Segments[0])
			if !ok {
				return nil, fmt.Errorf(
					"%w: index %s key column %q not found",
					ErrInvalidArgument,
					n.Index.Name,
					k.Segments[0],
				)
			}
			path, leafSpec, err := resolveCompositeIndexPath(k.Segments[0], recSchema.Column(colIdx), k.Segments[1:])
			if err != nil {
				return nil, err
			}
			keySubCols[i] = colIdx
			keyPaths[i] = path
			specs[i] = record.KeyColumnSpec{
				Type:       leafSpec.Type,
				Desc:       false,
				NullsFirst: false,
				EnumID:     leafSpec.EnumID,
			}
			continue
		}
		name := k.ColumnName
		if len(k.Segments) == 1 {
			name = k.Segments[0]
		}
		colDef, colIdx, ok := n.Table.Column(name)
		if !ok {
			return nil, fmt.Errorf("%w: index %s key column %q not found", ErrInvalidArgument, n.Index.Name, name)
		}
		keyColIdxs[i] = colIdx
		specs[i] = record.KeyColumnSpec{
			Type:       recSchema.Column(colIdx).Type,
			Desc:       false,
			NullsFirst: false,
			EnumID:     colDef.EnumID,
		}
	}
	bounds := make([]compiledColRange, len(n.KeyBounds))
	for i, kb := range n.KeyBounds {
		cb, err := compileColumnRange(kb)
		if err != nil {
			return nil, err
		}
		bounds[i] = cb
	}
	var (
		needKey      bool
		needInclude  bool
		incSchema    *record.Schema
		indexOnlyMap []indexOnlyColMapping
	)
	if n.IndexOnly {
		var incColIdxs []int
		if len(n.Index.Include) > 0 {
			incSpecs := make([]record.ColumnSpec, len(n.Index.Include))
			incColIdxs = make([]int, len(n.Index.Include))
			for i, incName := range n.Index.Include {
				_, colIdx, ok := n.Table.Column(incName)
				if !ok {
					return nil, fmt.Errorf(
						"%w: index %s include column %q not found",
						ErrInvalidArgument,
						n.Index.Name,
						incName,
					)
				}
				incColIdxs[i] = colIdx
				incSpecs[i] = recSchema.Column(colIdx)
			}
			incSchema, err = record.NewSchema(incSpecs)
			if err != nil {
				return nil, err
			}
		}
		isClusteredPKCol := func(colIdx int) bool {
			return n.Table.ClusteredPK && len(n.Table.PKColumns) == 1 &&
				colIdx >= 0 && colIdx < len(n.Table.Columns) &&
				n.Table.Columns[colIdx].Type == ir.TypeInt &&
				strings.EqualFold(n.Table.Columns[colIdx].Name, n.Table.PKColumns[0])
		}
		indexOnlyMap = make([]indexOnlyColMapping, len(n.ProjectedCols))
		for i, ord := range n.ProjectedCols {
			if ord == plan.RowKeyColumn {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColRowKey}
				continue
			}
			colIdx := int(ord)
			if isClusteredPKCol(colIdx) {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColRowKey}
				continue
			}
			if incPos := slices.Index(incColIdxs, colIdx); incPos >= 0 {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColInclude, pos: incPos}
				needInclude = true
				continue
			}
			if keyPos := slices.Index(keyColIdxs, colIdx); keyPos >= 0 &&
				isLosslessKeyRecordType(recSchema.Column(colIdx).Type) {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColKey, pos: keyPos}
				needKey = true
				continue
			}
			return nil, fmt.Errorf(
				"%w: IndexOnlyScan column %d not covered by index %s",
				ErrInvalidArgument,
				ord,
				n.Index.Name,
			)
		}
	}
	return &compiledIndexScan{
		table:         n.Table,
		index:         n.Index,
		recSchema:     recSchema,
		keySpecs:      specs,
		keyColIdxs:    keyColIdxs,
		keySubCols:    keySubCols,
		keyPaths:      keyPaths,
		keyEvals:      keyEvals,
		keyNeedCols:   keyNeedCols,
		keyNeedAll:    keyNeedAll,
		keyIsDynamic:  keyIsDynamic,
		projInts:      projInts,
		recProjInts:   recProjInts,
		rowKeyPos:     rowKeyPos,
		outSchema:     tableScanColumnTypes(n.Table, n.Columns, n.ProjectedCols),
		prqlCols:      clonePRQLCols(n.Columns),
		keyBounds:     bounds,
		reverse:       n.Reverse,
		unordered:     n.Unordered,
		indexOnly:     n.IndexOnly,
		needKey:       needKey,
		needInclude:   needInclude,
		incSchema:     incSchema,
		indexOnlyMap:  indexOnlyMap,
		limitHint:     n.LimitHint,
		batchSizeHint: n.BatchSizeHint,
		explainStr:    n.Explain(),
	}, nil
}

func (c *compiledIndexScan) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledIndexScan) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledIndexScan) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &indexScanOp{
		opBase:  newOpBase(env, c.outSchema, params),
		tmpl:    c,
		rkBatch: make([]int64, 0, indexFetchBatchSize),
		valBuf:  make([]record.Value, len(c.projInts)),
	}, nil
}

type truncatedBoundCheck struct {
	keyPos   int
	colIdx   int
	subCol   int
	keyPath  []int
	keyEval  *eval.ExprEvaluator
	needCols []bool
	needAll  bool
	enumID   int
	hasLo    bool
	loVal    record.Value
	loIncl   bool
	hasHi    bool
	hiVal    record.Value
	hiIncl   bool
}

type indexRangeScratch struct {
	usedSpecs  []record.KeyColumnSpec
	prefixVals []record.Value
	fullVals   []record.Value
	pfxBytes   []byte
	exactKey   []byte
	loKey      []byte
	hiKey      []byte
	encBuf     []byte
	endBuf     []byte
}

type resolvedIndexRange struct {
	empty         bool
	isUniqueExact bool
	exactKey      []byte
	loKey         []byte
	hiKey         []byte // exclusive upper byte bound; nil means unbounded
	usedSpecs     []record.KeyColumnSpec
	truncCheck    *truncatedBoundCheck
}

func prefixEndInto(dst, p []byte) ([]byte, bool) {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] < 0xFF {
			dst = append(dst[:0], p[:i+1]...)
			dst[i]++
			return dst, true
		}
	}
	return nil, false
}

func truncateKeyPrefix(raw record.Value, maxEscapedBytes int) (record.Value, bool) {
	if maxEscapedBytes < 0 {
		return record.Value{}, false
	}
	switch raw.Type() {
	case record.TypeBlob:
		b := raw.Bytes()
		escaped := 0
		n := 0
		for n < len(b) {
			cost := 1
			if b[n] == 0x00 {
				cost = 2
			}
			if escaped+cost > maxEscapedBytes {
				break
			}
			escaped += cost
			n++
		}
		return record.BlobValue(b[:n]), true
	case record.TypeText:
		s := raw.Text()
		escaped := 0
		pos := 0
		for pos < len(s) {
			_, w := utf8.DecodeRuneInString(s[pos:])
			runeCost := 0
			for j := pos; j < pos+w; j++ {
				if s[j] == 0x00 {
					runeCost += 2
				} else {
					runeCost++
				}
			}
			if escaped+runeCost > maxEscapedBytes {
				break
			}
			escaped += runeCost
			pos += w
		}
		return record.TextValue(s[:pos]), true
	default:
		return record.Value{}, false
	}
}

func resolveTypedBoundValue(
	target record.Type,
	op valcmp.CompareOp,
	raw record.Value,
	isLower bool,
) (val record.Value, hasBound, incl, empty bool, err error) {
	if raw.IsNull() {
		return record.Value{}, false, false, true, nil
	}
	if target == record.TypeInt {
		nb, err := valcmp.NarrowNumericBound(op, raw)
		if err != nil {
			return record.Value{}, false, false, false, err
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			return record.Value{}, false, false, true, nil
		case valcmp.BoundAll:
			return record.Value{}, false, false, false, nil
		case valcmp.BoundExact, valcmp.BoundRange:
			if isLower && nb.Lower != nil {
				return record.IntValue(*nb.Lower), true, nb.LowerInclusive, false, nil
			}
			if !isLower && nb.Upper != nil {
				return record.IntValue(*nb.Upper), true, nb.UpperInclusive, false, nil
			}
			return record.Value{}, false, false, false, nil
		}
	}
	if target == record.TypeFloat && raw.Type() == record.TypeInt {
		i := raw.Int64()
		f := float64(i)
		if f >= -0x1p63 && f < 0x1p63 && int64(f) == i {
			return record.FloatValue(f), true, op == valcmp.OpEq || op == valcmp.OpGte || op == valcmp.OpLte, false, nil
		}
		if op == valcmp.OpEq {
			return record.Value{}, false, false, true, nil
		}
		if isLower {
			return record.FloatValue(math.Nextafter(f, math.Inf(-1))), true, true, false, nil
		}
		return record.FloatValue(math.Nextafter(f, math.Inf(1))), true, true, false, nil
	}
	if raw.Type() != target {
		return record.Value{}, false, false, false, fmt.Errorf(
			"%w: index bound got %s, want %s", record.ErrTypeMismatch, raw.Type(), target,
		)
	}
	return raw, true, op == valcmp.OpEq || op == valcmp.OpGte || op == valcmp.OpLte, false, nil
}

func validateDynamicBoundValue(v record.Value) (bool, error) {
	if v.IsNull() {
		return true, nil
	}
	vt := v.Type()
	if !vt.ValidColumnType() || !vt.KeyOrderable() {
		return false, fmt.Errorf(
			"%w: dynamic index bound type %s is not orderable",
			record.ErrTypeMismatch,
			vt,
		)
	}
	return false, nil
}

func sameDynamicBoundFamily(a, b record.Type) bool {
	if a == b {
		return true
	}
	return (a == record.TypeInt || a == record.TypeFloat) &&
		(b == record.TypeInt || b == record.TypeFloat)
}

func resolveSingleIndexColBound(
	cb compiledColRange,
	spec record.KeyColumnSpec,
	isDynamic bool,
	ectx *eval.EvalContext,
) (loVal record.Value, hasLo, loIncl bool, hiVal record.Value, hasHi, hiIncl, empty bool, resolvedSpec record.KeyColumnSpec, err error) {
	resolvedSpec = spec
	dyn := isDynamic || spec.Dynamic
	if cb.lower.ep.IsSet {
		rawLo, rerr := resolveEndpointValue(cb.lower, ectx)
		if rerr != nil {
			return record.Value{}, false, false, record.Value{}, false, false, false, resolvedSpec, rerr
		}
		op := valcmp.OpGt
		if cb.lower.ep.Inclusive {
			op = valcmp.OpGte
		}
		if cb.colRange.IsExact && cb.lower.ep.Expr == cb.upper.ep.Expr && cb.lower.ep.Expr != nil {
			op = valcmp.OpEq
		}
		if dyn {
			var emptyNull bool
			emptyNull, err = validateDynamicBoundValue(rawLo)
			if err != nil || emptyNull {
				return record.Value{}, false, false, record.Value{}, false, false, emptyNull, resolvedSpec, err
			}
			loVal, hasLo, loIncl = rawLo, true, op == valcmp.OpEq || op == valcmp.OpGte
		} else {
			loVal, hasLo, loIncl, empty, err = resolveTypedBoundValue(resolvedSpec.Type, op, rawLo, true)
			if err != nil || empty {
				return record.Value{}, false, false, record.Value{}, false, false, empty, resolvedSpec, err
			}
		}
		if op == valcmp.OpEq {
			return loVal, true, true, loVal, true, true, false, resolvedSpec, nil
		}
	}
	if cb.upper.ep.IsSet {
		rawHi, rerr := resolveEndpointValue(cb.upper, ectx)
		if rerr != nil {
			return record.Value{}, false, false, record.Value{}, false, false, false, resolvedSpec, rerr
		}
		op := valcmp.OpLt
		if cb.upper.ep.Inclusive {
			op = valcmp.OpLte
		}
		if dyn {
			var emptyNull bool
			emptyNull, err = validateDynamicBoundValue(rawHi)
			if err != nil || emptyNull {
				return record.Value{}, false, false, record.Value{}, false, false, emptyNull, resolvedSpec, err
			}
			hiVal, hasHi, hiIncl = rawHi, true, op == valcmp.OpEq || op == valcmp.OpLte
		} else {
			hiVal, hasHi, hiIncl, empty, err = resolveTypedBoundValue(resolvedSpec.Type, op, rawHi, false)
			if err != nil || empty {
				return record.Value{}, false, false, record.Value{}, false, false, empty, resolvedSpec, err
			}
		}
	}
	if hasLo && hasHi {
		if dyn && !sameDynamicBoundFamily(loVal.Type(), hiVal.Type()) {
			return record.Value{}, false, false, record.Value{}, false, false, true, resolvedSpec, nil
		}
		cmpRes, cerr := valcmp.CompareOrder(
			loVal, hiVal,
			valcmp.OrderOptions{LeftEnumID: resolvedSpec.EnumID, RightEnumID: resolvedSpec.EnumID},
		)
		if cerr != nil {
			return record.Value{}, false, false, record.Value{}, false, false, false, resolvedSpec, cerr
		}
		if cmpRes > 0 || (cmpRes == 0 && (!loIncl || !hiIncl)) {
			return record.Value{}, false, false, record.Value{}, false, false, true, resolvedSpec, nil
		}
	}
	return loVal, hasLo, loIncl, hiVal, hasHi, hiIncl, false, resolvedSpec, nil
}

func encodeBoundSide(
	pfxBytes []byte,
	specs []record.KeyColumnSpec,
	prefixVals []record.Value,
	val record.Value,
	isLower, incl bool,
	sc *indexRangeScratch,
) (loSide, hiSide []byte, truncated, empty bool, err error) {
	spec := specs[len(specs)-1]
	sc.fullVals = append(append(sc.fullVals[:0], prefixVals...), val)
	enc, err := record.EncodeKey(sc.encBuf[:0], specs, sc.fullVals)
	if err == nil {
		sc.encBuf = enc
		if isLower != spec.Desc {
			// Lower byte bound in ASC, or upper value bound in DESC.
			if incl {
				return enc, nil, false, false, nil
			}
			next, ok := prefixEndInto(sc.endBuf[:0], enc)
			if !ok {
				return nil, nil, false, true, nil
			}
			sc.endBuf = next
			return next, nil, false, false, nil
		}
		// Upper byte bound in ASC, or lower value bound in DESC.
		if incl {
			if end, ok := prefixEndInto(sc.endBuf[:0], enc); ok {
				sc.endBuf = end
				return nil, end, false, false, nil
			}
			sc.endBuf = append(append(sc.endBuf[:0], pfxBytes...), 0x02)
			return nil, sc.endBuf, false, false, nil
		}
		return nil, enc, false, false, nil
	}
	if !errors.Is(err, record.ErrIndexKeyTooLarge) {
		return nil, nil, false, false, err
	}

	// Stored index keys are <= MaxIndexKeyBytes; truncate Text/Blob to a valid prefix and filter rows exactly.
	headerBytes := 1
	if spec.Dynamic {
		headerBytes = 2
	}
	budget := record.MaxIndexKeyBytes - len(pfxBytes) - headerBytes - 2
	pfxVal, ok := truncateKeyPrefix(val, budget)
	if !ok {
		return nil, nil, false, true, nil
	}
	sc.fullVals = append(append(sc.fullVals[:0], prefixVals...), pfxVal)
	encP, err := record.EncodeKey(sc.encBuf[:0], specs, sc.fullVals)
	if err != nil {
		if errors.Is(err, record.ErrIndexKeyTooLarge) {
			return nil, nil, false, true, nil
		}
		return nil, nil, false, false, err
	}
	sc.encBuf = encP
	unterm := encP[:len(encP)-2]
	if isLower != spec.Desc {
		if !spec.Desc {
			return encP, nil, true, false, nil
		}
		return unterm, nil, true, false, nil
	}
	if end, ok := prefixEndInto(sc.endBuf[:0], unterm); ok {
		sc.endBuf = end
		return nil, end, true, false, nil
	}
	sc.endBuf = append(append(sc.endBuf[:0], pfxBytes...), 0x02)
	return nil, sc.endBuf, true, false, nil
}

func tightenScratchByteInterval(sc *indexRangeScratch, newLo, newHi []byte) {
	if newLo != nil && (sc.loKey == nil || bytes.Compare(newLo, sc.loKey) > 0) {
		sc.loKey = append(sc.loKey[:0], newLo...)
	}
	if newHi != nil && (sc.hiKey == nil || bytes.Compare(newHi, sc.hiKey) < 0) {
		sc.hiKey = append(sc.hiKey[:0], newHi...)
	}
}

func resolveIndexKeyRange(
	tmpl *compiledIndexScan,
	ectx *eval.EvalContext,
	sc *indexRangeScratch,
) (resolvedIndexRange, error) {
	if sc == nil {
		sc = &indexRangeScratch{}
	}
	if cap(sc.usedSpecs) < len(tmpl.keySpecs) {
		sc.usedSpecs = slices.Clone(tmpl.keySpecs)
	} else {
		sc.usedSpecs = sc.usedSpecs[:len(tmpl.keySpecs)]
		copy(sc.usedSpecs, tmpl.keySpecs)
	}
	usedSpecs := sc.usedSpecs
	if len(tmpl.keyBounds) == 0 {
		return resolvedIndexRange{usedSpecs: usedSpecs}, nil
	}

	m := len(tmpl.keyBounds)
	prefixVals := sc.prefixVals[:0]
	var lastLo, lastHi record.Value
	var hasLo, loIncl, hasHi, hiIncl bool

	for i := range m {
		lv, hLo, lIn, hv, hHi, hIn, empty, rSpec, err := resolveSingleIndexColBound(
			tmpl.keyBounds[i], usedSpecs[i], tmpl.keyIsDynamic[i], ectx,
		)
		if err != nil {
			sc.prefixVals = prefixVals
			return resolvedIndexRange{}, err
		}
		if empty {
			sc.prefixVals = prefixVals
			return resolvedIndexRange{empty: true}, nil
		}
		usedSpecs[i] = rSpec
		if i < m-1 {
			if !hLo || !hHi || !lIn || !hIn {
				sc.prefixVals = prefixVals
				return resolvedIndexRange{}, fmt.Errorf("%w: non-exact prefix bound at key %d", ErrInvalidArgument, i)
			}
			c, err := valcmp.CompareOrder(
				lv, hv, valcmp.OrderOptions{LeftEnumID: rSpec.EnumID, RightEnumID: rSpec.EnumID},
			)
			if err != nil {
				sc.prefixVals = prefixVals
				return resolvedIndexRange{}, err
			}
			if c != 0 {
				sc.prefixVals = prefixVals
				return resolvedIndexRange{empty: true}, nil
			}
			prefixVals = append(prefixVals, lv)
			continue
		}
		lastLo, hasLo, loIncl = lv, hLo, lIn
		lastHi, hasHi, hiIncl = hv, hHi, hIn
	}
	sc.prefixVals = prefixVals

	var pfxBytes []byte
	if m > 1 {
		var err error
		pfxBytes, err = record.EncodeKey(sc.pfxBytes[:0], usedSpecs[:m-1], prefixVals)
		if err != nil {
			if errors.Is(err, record.ErrIndexKeyTooLarge) {
				return resolvedIndexRange{empty: true}, nil
			}
			return resolvedIndexRange{}, err
		}
		sc.pfxBytes = pfxBytes
	}

	tailSpec := usedSpecs[m-1]
	allExact := hasLo && hasHi && loIncl && hiIncl
	if allExact {
		c, err := valcmp.CompareOrder(
			lastLo, lastHi,
			valcmp.OrderOptions{LeftEnumID: tailSpec.EnumID, RightEnumID: tailSpec.EnumID},
		)
		if err != nil {
			return resolvedIndexRange{}, err
		}
		allExact = c == 0
	}
	if allExact {
		sc.fullVals = append(append(sc.fullVals[:0], prefixVals...), lastLo)
		exactKey, err := record.EncodeKey(sc.exactKey[:0], usedSpecs[:m], sc.fullVals)
		if err != nil {
			if errors.Is(err, record.ErrIndexKeyTooLarge) {
				return resolvedIndexRange{empty: true}, nil
			}
			return resolvedIndexRange{}, err
		}
		sc.exactKey = exactKey
		if tmpl.index.Unique && m == len(tmpl.index.Keys) {
			return resolvedIndexRange{
				isUniqueExact: true,
				exactKey:      exactKey,
				usedSpecs:     usedSpecs,
			}, nil
		}
	}

	sc.loKey = append(append(sc.loKey[:0], pfxBytes...), 0x01)
	sc.hiKey = append(append(sc.hiKey[:0], pfxBytes...), 0x02)
	if tailSpec.Dynamic {
		var famType record.Type
		if hasLo {
			famType = lastLo.Type()
		} else if hasHi {
			famType = lastHi.Type()
		}
		if famType != record.TypeNull {
			if famLo, famHi, ok := record.EncodeDynamicFamilyPrefix(tailSpec, famType); ok {
				sc.endBuf = append(append(sc.endBuf[:0], pfxBytes...), famLo...)
				sc.encBuf = append(append(sc.encBuf[:0], pfxBytes...), famHi...)
				tightenScratchByteInterval(sc, sc.endBuf, sc.encBuf)
			}
		}
	}
	var truncCheck *truncatedBoundCheck

	makeTruncCheck := func() *truncatedBoundCheck {
		return &truncatedBoundCheck{
			keyPos:   m - 1,
			colIdx:   tmpl.keyColIdxs[m-1],
			subCol:   tmpl.keySubCols[m-1],
			keyPath:  tmpl.keyPaths[m-1],
			keyEval:  tmpl.keyEvals[m-1],
			needCols: tmpl.keyNeedCols[m-1],
			needAll:  tmpl.keyNeedAll[m-1],
			enumID:   tailSpec.EnumID,
		}
	}

	if hasLo {
		sLo, sHi, trunc, empty, err := encodeBoundSide(pfxBytes, usedSpecs[:m], prefixVals, lastLo, true, loIncl, sc)
		if err != nil {
			return resolvedIndexRange{}, err
		}
		if empty {
			return resolvedIndexRange{empty: true}, nil
		}
		tightenScratchByteInterval(sc, sLo, sHi)
		if trunc {
			truncCheck = makeTruncCheck()
			truncCheck.hasLo = true
			truncCheck.loVal = lastLo.Clone()
			truncCheck.loIncl = loIncl
		}
	}

	if hasHi {
		sLo, sHi, trunc, empty, err := encodeBoundSide(pfxBytes, usedSpecs[:m], prefixVals, lastHi, false, hiIncl, sc)
		if err != nil {
			return resolvedIndexRange{}, err
		}
		if empty {
			return resolvedIndexRange{empty: true}, nil
		}
		tightenScratchByteInterval(sc, sLo, sHi)
		if trunc {
			if truncCheck == nil {
				truncCheck = makeTruncCheck()
			}
			truncCheck.hasHi = true
			truncCheck.hiVal = lastHi.Clone()
			truncCheck.hiIncl = hiIncl
		}
	}

	if sc.hiKey != nil && bytes.Compare(sc.loKey, sc.hiKey) >= 0 {
		return resolvedIndexRange{empty: true}, nil
	}

	return resolvedIndexRange{
		loKey:      sc.loKey,
		hiKey:      sc.hiKey,
		usedSpecs:  usedSpecs,
		truncCheck: truncCheck,
	}, nil
}
