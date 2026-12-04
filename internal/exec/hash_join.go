package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"ghala.dev/internal/composite"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
)

// DefaultHashJoinBuildLimit caps the number of build-side rows a hash join
// materializes in memory when HashJoinOperator.MaxBuildRows is zero.
const DefaultHashJoinBuildLimit = 1_000_000

// ErrHashJoinMemoryLimit is returned by HashJoinOperator.Init when the build
// side exceeds the configured row limit.
var ErrHashJoinMemoryLimit = errors.New("ghala: hash join build side exceeds row limit")

// joinKey pairs an outer key with the inner key it must equal. A bare column key
// uses outerIdx/innerIdx (innerIdx indexes the inner tuple; outerIdx the outer
// tuple). A computed key — an expression rather than a pathless column, such as
// `this.a + 1` — sets outerExpr/innerExpr instead, evaluated against the outer
// and inner tuples respectively. The types are the resolved key types, used to
// decide whether an index probe can encode the outer value faithfully (see
// sameKeyType); a computed key is never index-probed.
type joinKey struct {
	outerIdx  int
	innerIdx  int
	outerType prql.Type
	innerType prql.Type
	outerExpr prql.Expr
	innerExpr prql.Expr
}

// HashJoinOperator evaluates an equi-join by building a hash table over one side's
// key columns and probing it once per row of the other, so a table of N rows is
// walked once rather than once per pair. It hashes whichever input estimateRows
// reports smaller — the inner on a tie or an unknown estimate — and streams the
// other as the probe, so a small outer probing a large inner does not hash the
// large side. It supports the same join sides as NestedLoopJoinOperator and
// mirrors its output and NULL semantics: the combined row is the outer values
// followed by the inner values whichever side was hashed, and a NULL key never
// matches.
//
// The key is one or more cross-side equalities. Any other conjunct of the
// condition — a range, a same-side equality, a comparison against a constant — is
// evaluated as a residual per candidate pair, so a compound condition still
// hashes on its equality part instead of degrading to a nested loop.
type HashJoinOperator struct {
	Outer        Operator
	Inner        Operator
	InnerTable   string
	Side         string
	Params       []any
	MaxBuildRows int
	schema       []string

	// outerWidth and innerWidth are the two sides' column counts, cached so
	// combine does not walk the operator chain for Schema() on every row.
	outerWidth int
	innerWidth int

	// keys are the cross-side equalities the hash table is built on; residual is
	// the rest of the condition (nil when the condition is exactly the keys),
	// evaluated per candidate pair.
	keys     []joinKey
	residual prql.Expr

	// buildIsOuter selects which input is consumed into the hash table. It is
	// false (build the inner) unless estimateRows says the outer is smaller, so a
	// small outer probing a large inner does not hash the large side; the other
	// input streams as the probe. Either way the output row is [outer..., inner...].
	buildIsOuter bool

	// preserveBuild and preserveProbe report whether the join emits the build's or
	// the probe's unmatched rows; when false the corresponding matched-flag
	// bookkeeping is skipped, so an inner join neither allocates nor writes it.
	preserveBuild bool
	preserveProbe bool

	// table is a flat chained hash table mapping encoded join keys to build-row
	// indices. A NULL-keyed build row is stored in buildRows (so a left, right,
	// or full join can emit it) but never chained, since a NULL key never matches.
	table joinHashTable

	// buildRows holds one header per cached build row and buildFlat is their flat
	// backing store — row i occupies buildFlat[i*width:(i+1)*width] — so the cache
	// costs one amortized allocation rather than a slice per row. matchedBuild
	// marks the rows a probe row matched, so a preserved build side can emit the
	// unmatched ones.
	buildRows    []Tuple
	buildFlat    []any
	matchedBuild []bool

	currentProbe        *Tuple
	probeHash           uint64
	chainIdx            int32
	matchedCurrentProbe bool

	// probeRows is the explain-analyze counter: one increment per probe-side row.
	probeRows int64
	// buildRowCount is the explain-analyze counter: the build side's row count,
	// captured at Init because Close nils the build buffer.
	buildRowCount int64

	// emittingUnmatchedBuild is set once the probe side is exhausted when the
	// build side is preserved (a left or full build on the outer, a right or full
	// build on the inner); unmatchedCursor then walks the cached build tuples.
	emittingUnmatchedBuild bool
	unmatchedCursor        int

	// keyBuf backs the probe key encoding; it is reused across probe rows.
	keyBuf []byte

	// keyCtx evaluates a computed key expression against one side's tuple, with
	// FrameOffset set to the outer width for the inner side so a reference into
	// the combined frame resolves against the inner tuple.
	keyCtx EvalContext

	// evalBuf and combined back the combined output row, reused across emitted
	// pairs, so the handed-out row is borrowed: a consumer that retains it must
	// Clone it.
	evalBuf  []any
	combined Tuple
	// evalCtx evaluates the residual against a combined row.
	evalCtx EvalContext
}

// NewHashJoinOperator creates a HashJoinOperator over the given cross-side
// equality keys, applying residual (which may be nil) to each candidate pair. The
// key indices index the outer and inner tuples respectively; the hash is built on
// whichever side estimateRows reports smaller (see chooseBuildSide).
func NewHashJoinOperator(
	outer Operator,
	inner Operator,
	innerTable string,
	keys []joinKey,
	residual prql.Expr,
	side string,
	params []any,
) (*HashJoinOperator, error) {
	if outer == nil || inner == nil {
		return nil, errors.New("join requires both outer and inner operators")
	}
	if len(keys) == 0 {
		return nil, errors.New("hash join requires at least one key")
	}
	normalizedSide := strings.ToLower(side)
	if normalizedSide == "" {
		normalizedSide = "inner"
	}
	switch normalizedSide {
	case "inner", "left", "right", "full":
	default:
		return nil, fmt.Errorf(
			"unsupported join side %q (want inner, left, right, or full)",
			side,
		)
	}

	outerLen := len(outer.Schema())
	innerLen := len(inner.Schema())
	if err := validateJoinKeys(keys, outerLen, innerLen); err != nil {
		return nil, err
	}

	combinedSchema := buildJoinSchema(outer.Schema(), inner.Schema(), innerTable)

	return &HashJoinOperator{
		Outer:        outer,
		Inner:        inner,
		InnerTable:   innerTable,
		Side:         normalizedSide,
		Params:       params,
		schema:       combinedSchema,
		outerWidth:   outerLen,
		innerWidth:   innerLen,
		keys:         keys,
		residual:     residual,
		buildIsOuter: chooseBuildSide(outer, inner),
	}, nil
}

func validateJoinKeys(keys []joinKey, outerLen, innerLen int) error {
	for _, k := range keys {
		if k.outerExpr == nil && (k.outerIdx < 0 || k.outerIdx >= outerLen) {
			return fmt.Errorf("hash join outer key index %d is out of range", k.outerIdx)
		}
		if k.innerExpr == nil && (k.innerIdx < 0 || k.innerIdx >= innerLen) {
			return fmt.Errorf("hash join inner key index %d is out of range", k.innerIdx)
		}
	}
	return nil
}

func buildJoinSchema(outerSchema, innerSchema []string, innerTable string) []string {
	combinedSchema := make([]string, 0, len(outerSchema)+len(innerSchema))
	combinedSchema = append(combinedSchema, outerSchema...)
	for _, col := range innerSchema {
		if strings.Contains(col, ".") {
			combinedSchema = append(combinedSchema, col)
		} else {
			combinedSchema = append(combinedSchema, innerTable+"."+col)
		}
	}
	return combinedSchema
}

// Init consumes the chosen build side into the hash table and leaves the other
// side to stream as the probe. Every build tuple is retained (a preserved build
// side emits the unmatched ones) but only the non-NULL keys are bucketed.
func (op *HashJoinOperator) Init(ctx context.Context) error {
	if err := op.Outer.Init(ctx); err != nil {
		return err
	}
	if err := op.Inner.Init(ctx); err != nil {
		return err
	}

	// buildIsOuter is final by Init (a caller may set it after construction), so
	// the preserved-side flags are computed here rather than in the constructor.
	op.preserveBuild = op.buildPreserved()
	op.preserveProbe = op.probePreserved()

	op.evalCtx = EvalContext{Params: op.Params}
	op.keyCtx = EvalContext{Params: op.Params}
	op.buildRows = op.buildRows[:0]
	op.buildFlat = op.buildFlat[:0]
	op.currentProbe = nil
	op.probeHash = 0
	op.chainIdx = -1
	op.matchedCurrentProbe = false
	op.emittingUnmatchedBuild = false
	op.unmatchedCursor = 0
	op.probeRows = 0

	build := op.buildSide()
	limit := op.MaxBuildRows
	if limit <= 0 {
		limit = DefaultHashJoinBuildLimit
	}
	// A leaf scan's exact row count sizes the flat cache up front so it never
	// grows; cap at limit so an oversized scan does not over-allocate before the
	// guard rejects it.
	width := len(build.Schema())
	expectedRows := 0
	if n, ok := exactRowCount(build); ok && n > 0 {
		expectedRows = min(n, limit)
		if cap(op.buildRows) < expectedRows {
			op.buildRows = make([]Tuple, 0, expectedRows)
		}
		if cap(op.buildFlat) < expectedRows*width {
			op.buildFlat = make([]any, 0, expectedRows*width)
		}
	}
	op.table.reset(expectedRows)
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		tuple, err := build.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			return err
		}
		if len(op.buildRows) >= limit {
			return fmt.Errorf("%w (%d rows)", ErrHashJoinMemoryLimit, limit)
		}
		op.buildRows = append(op.buildRows, Tuple{RowID: tuple.RowID})
		op.buildFlat = append(op.buildFlat, tuple.Values...)
		keyBuf, ok, kerr := op.appendJoinKeys(op.keyBuf[:0], tuple, !op.buildIsOuter)
		if kerr != nil {
			return kerr
		}
		op.keyBuf = keyBuf
		op.table.record(keyBuf, ok)
	}
	op.table.build()
	// Point each header at its slice of the finished buffer; done after the drain
	// because appending may have moved it.
	for i := range op.buildRows {
		op.buildRows[i].Values = op.buildFlat[i*width : (i+1)*width]
	}
	// Only a preserved build side reads the matched flags, so an inner or left
	// join neither allocates nor writes them.
	if op.preserveBuild {
		op.matchedBuild = reuseBools(op.matchedBuild, len(op.buildRows))
	} else {
		op.matchedBuild = nil
	}
	op.buildRowCount = int64(len(op.buildRows))
	return nil
}

func (op *HashJoinOperator) Next(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}

		// Phase 2: emit the preserved build side's unmatched rows once the probe
		// side is exhausted.
		if op.emittingUnmatchedBuild {
			for op.unmatchedCursor < len(op.buildRows) {
				i := op.unmatchedCursor
				op.unmatchedCursor++
				if !op.matchedBuild[i] {
					return op.combineUnmatchedBuild(&op.buildRows[i]), nil
				}
			}
			return nil, io.EOF
		}

		// Phase 1: probe-driven.
		if op.currentProbe == nil {
			probeTup, err := op.probeSide().Next(ctx)
			if errors.Is(err, io.EOF) {
				if op.preserveBuild {
					op.emittingUnmatchedBuild = true
					op.unmatchedCursor = 0
					continue
				}
				return nil, io.EOF
			}
			if err != nil {
				return nil, err
			}
			// The probe side is not advanced while this row drives the bucket walk,
			// so its borrowed tuple stays valid and need not be copied.
			op.currentProbe = probeTup
			op.probeRows++
			op.matchedCurrentProbe = false
			key, ok, kerr := op.appendJoinKeys(op.keyBuf[:0], op.currentProbe, op.buildIsOuter)
			if kerr != nil {
				return nil, kerr
			}
			op.keyBuf = key
			if !ok {
				op.chainIdx = -1
			} else {
				op.probeHash = hashJoinKey(key)
				op.chainIdx = op.table.first(op.probeHash)
			}
		}

		for op.chainIdx >= 0 {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			i := int(op.chainIdx)
			op.chainIdx = op.table.next[i]
			if !op.table.matches(i, op.probeHash, op.keyBuf) {
				continue
			}
			combined := op.combinePair(op.currentProbe, &op.buildRows[i])
			if op.residual != nil {
				op.evalCtx.Tuple = combined
				res, err := Eval(op.residual, &op.evalCtx)
				if err != nil {
					return nil, err
				}
				if b, isBool := res.(bool); !isBool || !b {
					continue
				}
			}
			op.matchedCurrentProbe = true
			if op.preserveBuild {
				op.matchedBuild[i] = true
			}
			return combined, nil
		}

		// No (further) build match for this probe tuple.
		if op.preserveProbe && !op.matchedCurrentProbe {
			combined := op.combineUnmatchedProbe(op.currentProbe)
			op.currentProbe = nil
			return combined, nil
		}

		op.currentProbe = nil
	}
}

// buildSide and probeSide name the two inputs by role: the hash table is built
// from buildSide and probed by probeSide.
func (op *HashJoinOperator) buildSide() Operator {
	if op.buildIsOuter {
		return op.Outer
	}
	return op.Inner
}

func (op *HashJoinOperator) probeSide() Operator {
	if op.buildIsOuter {
		return op.Inner
	}
	return op.Outer
}

// buildPreserved reports whether the join emits the build side's unmatched rows,
// which is when the build side is a preserved side: the outer side of a left or
// full join, or the inner side of a right or full join.
func (op *HashJoinOperator) buildPreserved() bool {
	if op.buildIsOuter {
		return op.Side == "left" || op.Side == "full"
	}
	return op.Side == "right" || op.Side == "full"
}

// probePreserved reports whether the join emits the probe side's unmatched rows.
func (op *HashJoinOperator) probePreserved() bool {
	if op.buildIsOuter {
		return op.Side == "right" || op.Side == "full"
	}
	return op.Side == "left" || op.Side == "full"
}

// combinePair builds one [outer..., inner...] row from a probe and a matched
// build tuple, mapping each to its logical side.
func (op *HashJoinOperator) combinePair(probe, build *Tuple) *Tuple {
	if op.buildIsOuter {
		return op.combine(build, probe)
	}
	return op.combine(probe, build)
}

// combineUnmatchedProbe NULL-extends a probe tuple with no match (the build side
// is absent).
func (op *HashJoinOperator) combineUnmatchedProbe(probe *Tuple) *Tuple {
	if op.buildIsOuter {
		return op.combine(nil, probe)
	}
	return op.combine(probe, nil)
}

// combineUnmatchedBuild NULL-extends an unmatched build tuple (the probe side is
// absent).
func (op *HashJoinOperator) combineUnmatchedBuild(build *Tuple) *Tuple {
	if op.buildIsOuter {
		return op.combine(build, nil)
	}
	return op.combine(nil, build)
}

// chooseBuildSide reports whether a hash join should build its table on the outer
// input. Hashing the estimated-smaller input keeps the build — a clone and a
// bucket insert per row — proportional to the smaller side, so a small outer
// probing a large inner does not hash the large side. A tie or an unknown
// estimate keeps the historical inner build, so the choice is a pure
// optimization.
func chooseBuildSide(outer, inner Operator) bool {
	outerRows, outerOK := estimateRows(outer)
	innerRows, innerOK := estimateRows(inner)
	if !outerOK || !innerOK {
		return false
	}
	return outerRows < innerRows
}

// combine builds one output row into the reusable buffer: the outer values
// followed by the inner values, with NULLs for a missing side. The returned
// tuple is borrowed: it is valid only until the next call, and a consumer that
// retains it must Clone it.
func (op *HashJoinOperator) combine(outer, inner *Tuple) *Tuple {
	return combineJoinRows(
		&op.evalBuf,
		&op.combined,
		outer,
		inner,
		op.outerWidth,
		op.innerWidth,
	)
}

func (op *HashJoinOperator) Close() error {
	clear(op.buildRows)
	op.buildRows = op.buildRows[:0]
	clear(op.buildFlat)
	op.buildFlat = op.buildFlat[:0]
	op.matchedBuild = op.matchedBuild[:0]
	op.table.reset(0)
	op.currentProbe = nil
	op.probeHash = 0
	op.chainIdx = -1
	op.keyBuf = op.keyBuf[:0]
	clear(op.evalBuf)
	op.evalBuf = op.evalBuf[:0]
	op.combined = Tuple{}
	_ = op.Outer.Close()
	_ = op.Inner.Close()
	return nil
}

func (op *HashJoinOperator) Schema() []string {
	return op.schema
}

// buildJoinOperator builds the join operator for a condition. It is the single
// place the strategy is chosen: a hash join when the condition has at least one
// cross-side equality (hashing on those keys and evaluating the rest per
// candidate), an index join when an inner index serves the equality keys or a
// single cross-side range, and the nested-loop join otherwise (no cross-side
// equality or range, a cross join, or a condition that is not a conjunction of
// comparisons). All produce the same rows and schema.
//
// The index join is chosen only when the cost model prices its probe below the
// alternative — a hash build for an equi-join, the nested loop for a range — so a
// large outer probing a small indexed inner hashes instead of probing.
func buildJoinOperator(
	outer, inner Operator,
	innerTable string,
	on prql.Expr,
	side string,
	params []any,
) (Operator, error) {
	outerWidth := len(outer.Schema())
	innerWidth := len(inner.Schema())
	keys, residual, ok := equiJoinKeys(on, outerWidth, innerWidth)
	if ok {
		if plan, indexOK := indexJoinCandidate(inner, keys, side); indexOK &&
			chooseJoinStrategyForKeys(outer, inner, keys, true, true, false) == joinStrategyIndex {
			return NewIndexJoinOperator(
				outer, plan.inner, innerTable, plan.indexName, plan.keys, residual, side, params,
			)
		}
		return NewHashJoinOperator(outer, inner, innerTable, keys, residual, side, params)
	}
	// No cross-side equality: a single cross-side range can still probe an inner
	// index, so a non-equi join over an indexed inner is not O(outer×inner).
	if key, op, residual, ok := rangeJoinKey(on, outerWidth, innerWidth); ok {
		if plan, indexOK := rangeJoinCandidate(outer, inner, key, side); indexOK &&
			chooseJoinStrategy(outer, inner, 1, false, true, true) == joinStrategyIndex {
			return NewRangeIndexJoinOperator(
				outer, plan.inner, innerTable, plan.indexName, plan.keys[0], op, residual, side, params,
			)
		}
	}
	return NewNestedLoopJoinOperator(outer, inner, innerTable, on, side, params)
}

// equiJoinKeys splits a join condition into its cross-side equality keys and the
// remaining conjuncts. The condition is flattened on `and`; every conjunct that
// is an equality between one outer-only and one inner-only expression becomes a
// key, and every other conjunct becomes residual. A side may be a bare column or
// a computed expression (`this.a + 1`), so an expression equi-join hashes on the
// evaluated expression instead of degrading to a nested loop. ok is false when
// there is no cross-side equality, in which case the caller keeps the nested-loop
// join. outerWidth is the number of outer columns: the condition is resolved
// against the frame of outer columns followed by inner columns, so an index below
// outerWidth is an outer column and one at or above it (within innerWidth) is an
// inner column.
func equiJoinKeys(
	on prql.Expr,
	outerWidth, innerWidth int,
) (keys []joinKey, residual prql.Expr, ok bool) {
	var rest []prql.Expr
	for _, c := range flattenAnd(on) {
		outer, inner, isKey := crossSideEquality(c, outerWidth, innerWidth)
		if !isKey {
			rest = append(rest, c)
			continue
		}
		keys = append(keys, newJoinKey(outer, inner, outerWidth))
	}
	if len(keys) == 0 {
		return nil, nil, false
	}
	return keys, andAll(rest), true
}

// newJoinKey builds a joinKey from the outer and inner key expressions. A bare
// pathless column uses its frame index; any other expression is evaluated against
// its side's tuple, and its index is left unset so no index probe claims it.
func newJoinKey(outer, inner prql.Expr, outerWidth int) joinKey {
	k := joinKey{outerIdx: -1, innerIdx: -1}
	if ref, ok := columnRefKey(outer); ok {
		k.outerIdx = ref.Index
		k.outerType = ref.Type
	} else {
		k.outerExpr = outer
	}
	if ref, ok := columnRefKey(inner); ok {
		k.innerIdx = ref.Index - outerWidth
		k.innerType = ref.Type
	} else {
		k.innerExpr = inner
	}
	return k
}

// crossSideEquality reports whether e is an equality between one outer-only and
// one inner-only expression, returning the outer and inner expressions. A side
// may be a bare column or a computed expression; an expression that references
// both sides (or a column outside the frame) is not a key.
func crossSideEquality(
	e prql.Expr,
	outerWidth, innerWidth int,
) (outer, inner prql.Expr, ok bool) {
	bin, isBinary := e.(*prql.Binary)
	if !isBinary || bin.Op != token.TokenEq {
		return nil, nil, false
	}
	switch {
	case exprSide(bin.Left, outerWidth, innerWidth) == sideOuter &&
		exprSide(bin.Right, outerWidth, innerWidth) == sideInner:
		return bin.Left, bin.Right, true
	case exprSide(bin.Right, outerWidth, innerWidth) == sideOuter &&
		exprSide(bin.Left, outerWidth, innerWidth) == sideInner:
		return bin.Right, bin.Left, true
	default:
		return nil, nil, false
	}
}

// exprSide classifies an expression by the frame columns it references: only
// outer columns, only inner columns, or neither/both. A constant expression
// references neither side and is not a key.
func exprSide(e prql.Expr, outerWidth, innerWidth int) int {
	outer, inner := false, false
	collectRefs(e, func(idx int) {
		switch {
		case isOuterColumn(idx, outerWidth):
			outer = true
		case isInnerColumn(idx, outerWidth, innerWidth):
			inner = true
		default:
			// A reference outside the frame disqualifies the side.
			outer, inner = true, true
		}
	})
	switch {
	case outer && !inner:
		return sideOuter
	case inner && !outer:
		return sideInner
	default:
		return sideNone
	}
}

// The three sides an expression can reference: only outer columns, only inner
// columns, or neither/both.
const (
	sideNone  = 0
	sideOuter = -1
	sideInner = 1
)

// columnRefKey returns a scalar column reference usable as a join key: a
// ColumnRef with no composite path.
func columnRefKey(e prql.Expr) (*prql.ColumnRef, bool) {
	ref, ok := e.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 {
		return nil, false
	}
	return ref, true
}

// isOuterColumn reports whether a frame index names a column on the outer side.
func isOuterColumn(idx, outerWidth int) bool {
	return idx >= 0 && idx < outerWidth
}

// isInnerColumn reports whether a frame index names a column on the inner side.
func isInnerColumn(idx, outerWidth, innerWidth int) bool {
	local := idx - outerWidth
	return local >= 0 && local < innerWidth
}

// andAll conjoins conjuncts with `and`, or returns nil for none.
func andAll(conjuncts []prql.Expr) prql.Expr {
	var pred prql.Expr
	for _, c := range conjuncts {
		if pred == nil {
			pred = c
			continue
		}
		pred = &prql.Binary{Op: token.TokenAnd, Left: pred, Right: c}
	}
	return pred
}

// appendJoinKeys appends the canonical encoding of the key values to b and
// reports whether every key value is non-NULL. A NULL key never matches, so the
// caller skips the row (build side) or probes nothing (probe side). inner selects
// which side of each joinKey to encode; a computed key's expression is evaluated
// against tup, with the inner side's frame offset set so a reference into the
// combined frame resolves against the inner tuple.
func (op *HashJoinOperator) appendJoinKeys(b []byte, tup *Tuple, inner bool) ([]byte, bool, error) {
	return appendJoinKeysFor(op.keys, &op.keyCtx, op.outerWidth, b, tup, inner)
}

func appendJoinKeysFor(
	keys []joinKey,
	keyCtx *EvalContext,
	outerWidth int,
	b []byte,
	tup *Tuple,
	inner bool,
) ([]byte, bool, error) {
	for _, k := range keys {
		v, err := joinKeyValueFor(k, keyCtx, outerWidth, tup, inner)
		if err != nil {
			return b, false, err
		}
		if isNullValue(v) {
			return b, false, nil
		}
		if rec, isComp := v.(*composite.Record); isComp && compositeHasNull(rec) {
			return b, false, nil
		}
		b = appendGroupKey(b, v)
	}
	return b, true, nil
}

// joinKeyValueFor resolves one key's value against a tuple: a bare column reads
// its index, a computed key evaluates its expression against the tuple.
func joinKeyValueFor(
	k joinKey,
	keyCtx *EvalContext,
	outerWidth int,
	tup *Tuple,
	inner bool,
) (any, error) {
	if inner {
		if k.innerExpr != nil {
			keyCtx.Tuple = tup
			keyCtx.FrameOffset = outerWidth
			return Eval(k.innerExpr, keyCtx)
		}
		return tup.Values[k.innerIdx], nil
	}
	if k.outerExpr != nil {
		keyCtx.Tuple = tup
		keyCtx.FrameOffset = 0
		return Eval(k.outerExpr, keyCtx)
	}
	return tup.Values[k.outerIdx], nil
}

// integralKey reports whether f is an integer-valued float that fits in an
// int64, and returns it as one so it shares a key with the equal integer.
func integralKey(f float64) (int64, bool) {
	// 2^63 is exactly representable as a float64; math.MaxInt64 is not, so the
	// upper bound is compared against it as a float to avoid a rounded overflow.
	const twoTo63 = 9223372036854775808.0
	if f != math.Trunc(f) || f < -twoTo63 || f >= twoTo63 {
		return 0, false
	}
	return int64(f), true
}
