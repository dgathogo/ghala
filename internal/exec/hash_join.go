package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// joinKey pairs an outer key column with the inner key column it must equal.
// outerIdx indexes the outer tuple; innerIdx indexes the inner tuple.
type joinKey struct {
	outerIdx int
	innerIdx int
}

// HashJoinOperator evaluates an equi-join by building a hash table over the inner
// side's key columns and probing it once per outer row, so an inner table of N
// rows is walked once rather than once per outer row. It supports the same join
// sides as NestedLoopJoinOperator and mirrors its output and NULL semantics: the
// combined row is the outer values followed by the inner values, and a NULL key
// never matches.
//
// The key is one or more cross-side equalities. Any other conjunct of the
// condition — a range, a same-side equality, a comparison against a constant — is
// evaluated as a residual per candidate pair, so a compound condition still
// hashes on its equality part instead of degrading to a nested loop.
type HashJoinOperator struct {
	Outer      Operator
	Inner      Operator
	InnerTable string
	Side       string
	Params     []any
	schema     []string

	// keys are the cross-side equalities the hash table is built on; residual is
	// the rest of the condition (nil when the condition is exactly the keys),
	// evaluated per candidate pair.
	keys     []joinKey
	residual prql.Expr

	// buckets maps a join key to the indices of the inner tuples carrying it. A
	// NULL-keyed inner row is stored in innerTuples (so a right or full join can
	// emit it) but never bucketed, since a NULL key never matches.
	buckets map[string][]int

	innerTuples  []*Tuple
	matchedInner []bool

	currentOuter        *Tuple
	currentBucket       []int
	bucketCursor        int
	matchedCurrentOuter bool

	// emittingUnmatchedInner is set once the outer side is exhausted for a right
	// or full join; unmatchedCursor then walks the cached inner tuples.
	emittingUnmatchedInner bool
	unmatchedCursor        int

	// keyBuf backs the probe key encoding; it is reused across outer rows.
	keyBuf []byte

	// evalBuf and combined back the combined output row, reused across emitted
	// pairs; a result is snapshotted before it is handed to the caller.
	evalBuf  []any
	combined Tuple
	// evalCtx evaluates the residual against a combined row.
	evalCtx EvalContext
}

// NewHashJoinOperator creates a HashJoinOperator over the given cross-side
// equality keys, applying residual (which may be nil) to each candidate pair.
// The key indices index the outer and inner tuples respectively.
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
	for _, k := range keys {
		if k.outerIdx < 0 || k.outerIdx >= outerLen {
			return nil, fmt.Errorf("hash join outer key index %d is out of range", k.outerIdx)
		}
		if k.innerIdx < 0 || k.innerIdx >= innerLen {
			return nil, fmt.Errorf("hash join inner key index %d is out of range", k.innerIdx)
		}
	}

	combinedSchema := make([]string, 0, outerLen+innerLen)
	combinedSchema = append(combinedSchema, outer.Schema()...)
	for _, col := range inner.Schema() {
		if strings.Contains(col, ".") {
			combinedSchema = append(combinedSchema, col)
		} else {
			combinedSchema = append(combinedSchema, innerTable+"."+col)
		}
	}

	return &HashJoinOperator{
		Outer:      outer,
		Inner:      inner,
		InnerTable: innerTable,
		Side:       normalizedSide,
		Params:     params,
		schema:     combinedSchema,
		keys:       keys,
		residual:   residual,
	}, nil
}

// Init consumes the whole inner relation into the hash table. Every inner tuple
// is retained (a right or full join emits the unmatched ones) but only the
// non-NULL keys are bucketed.
func (op *HashJoinOperator) Init(ctx context.Context) error {
	if err := op.Outer.Init(ctx); err != nil {
		return err
	}
	if err := op.Inner.Init(ctx); err != nil {
		return err
	}

	op.evalCtx = EvalContext{Params: op.Params}
	op.innerTuples = op.innerTuples[:0]
	op.buckets = make(map[string][]int)
	op.currentOuter = nil
	op.currentBucket = nil
	op.bucketCursor = 0
	op.matchedCurrentOuter = false
	op.emittingUnmatchedInner = false
	op.unmatchedCursor = 0

	var keyBuf []byte
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		tuple, err := op.Inner.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			return err
		}
		cloned := tuple.Clone()
		idx := len(op.innerTuples)
		op.innerTuples = append(op.innerTuples, cloned)
		var ok bool
		keyBuf, ok = appendJoinKeys(keyBuf[:0], cloned.Values, op.keys, true)
		if !ok {
			continue
		}
		key := string(keyBuf)
		op.buckets[key] = append(op.buckets[key], idx)
	}
	op.matchedInner = make([]bool, len(op.innerTuples))
	return nil
}

func (op *HashJoinOperator) Next(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}

		// Phase 2 (right/full): emit unmatched inner rows once the outer side
		// is exhausted.
		if op.emittingUnmatchedInner {
			for op.unmatchedCursor < len(op.innerTuples) {
				i := op.unmatchedCursor
				op.unmatchedCursor++
				if !op.matchedInner[i] {
					return snapshot(op.combine(nil, op.innerTuples[i])), nil
				}
			}
			return nil, io.EOF
		}

		// Phase 1: outer-driven.
		if op.currentOuter == nil {
			outerTup, err := op.Outer.Next(ctx)
			if errors.Is(err, io.EOF) {
				if op.Side == "right" || op.Side == "full" {
					op.emittingUnmatchedInner = true
					op.unmatchedCursor = 0
					continue
				}
				return nil, io.EOF
			}
			if err != nil {
				return nil, err
			}
			op.currentOuter = outerTup.Clone()
			op.matchedCurrentOuter = false
			op.bucketCursor = 0
			key, ok := appendJoinKeys(op.keyBuf[:0], op.currentOuter.Values, op.keys, false)
			op.keyBuf = key
			if !ok {
				op.currentBucket = nil
			} else {
				op.currentBucket = op.buckets[string(key)]
			}
		}

		for op.bucketCursor < len(op.currentBucket) {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			i := op.currentBucket[op.bucketCursor]
			op.bucketCursor++
			combined := op.combine(op.currentOuter, op.innerTuples[i])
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
			op.matchedCurrentOuter = true
			op.matchedInner[i] = true
			return snapshot(combined), nil
		}

		// No (further) inner match for this outer tuple.
		if (op.Side == "left" || op.Side == "full") && !op.matchedCurrentOuter {
			combined := op.combine(op.currentOuter, nil)
			op.currentOuter = nil
			return snapshot(combined), nil
		}

		op.currentOuter = nil
	}
}

// combine builds one output row into the reusable buffer: the outer values
// followed by the inner values, with NULLs for a missing side. The result must
// be snapshotted before it is handed to a caller.
func (op *HashJoinOperator) combine(outer, inner *Tuple) *Tuple {
	return combineJoinRows(
		&op.evalBuf,
		&op.combined,
		outer,
		inner,
		len(op.Outer.Schema()),
		len(op.Inner.Schema()),
	)
}

func (op *HashJoinOperator) Close() error {
	op.innerTuples = nil
	op.matchedInner = nil
	op.buckets = nil
	op.currentOuter = nil
	op.currentBucket = nil
	op.keyBuf = nil
	op.evalBuf = nil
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
// candidate), and the nested-loop join otherwise (no cross-side equality, a
// cross join, or a condition that is not a conjunction of comparisons). Both
// produce the same rows and schema.
func buildJoinOperator(
	outer, inner Operator,
	innerTable string,
	on prql.Expr,
	side string,
	params []any,
) (Operator, error) {
	keys, residual, ok := equiJoinKeys(on, len(outer.Schema()), len(inner.Schema()))
	if !ok {
		return NewNestedLoopJoinOperator(outer, inner, innerTable, on, side, params)
	}
	if innerScan, keyIdx, ok := indexJoinCandidate(outer, inner, keys, side); ok {
		return NewIndexJoinOperator(
			outer, innerScan, innerTable, keys[0].outerIdx, keyIdx, residual, side, params,
		)
	}
	return NewHashJoinOperator(outer, inner, innerTable, keys, residual, side, params)
}

// equiJoinKeys splits a join condition into its cross-side equality keys and the
// remaining conjuncts. The condition is flattened on `and`; every conjunct that
// is an equality between one outer and one inner column becomes a key, and every
// other conjunct becomes residual. ok is false when there is no cross-side
// equality, in which case the caller keeps the nested-loop join. outerWidth is
// the number of outer columns: the condition is resolved against the frame of
// outer columns followed by inner columns, so an index below outerWidth is an
// outer column and one at or above it (within innerWidth) is an inner column.
func equiJoinKeys(
	on prql.Expr,
	outerWidth, innerWidth int,
) (keys []joinKey, residual prql.Expr, ok bool) {
	var rest []prql.Expr
	for _, c := range flattenAnd(on) {
		outerRef, innerRef, isKey := crossSideEquality(c, outerWidth, innerWidth)
		if !isKey {
			rest = append(rest, c)
			continue
		}
		keys = append(keys, joinKey{outerIdx: outerRef.Index, innerIdx: innerRef.Index - outerWidth})
	}
	if len(keys) == 0 {
		return nil, nil, false
	}
	return keys, andAll(rest), true
}

// crossSideEquality reports whether e is an equality between one outer and one
// inner scalar column, returning the outer and inner references.
func crossSideEquality(
	e prql.Expr,
	outerWidth, innerWidth int,
) (outer, inner *prql.ColumnRef, ok bool) {
	bin, isBinary := e.(*prql.Binary)
	if !isBinary || bin.Op != token.TokenEq {
		return nil, nil, false
	}
	left, leftOK := columnRefKey(bin.Left)
	right, rightOK := columnRefKey(bin.Right)
	if !leftOK || !rightOK {
		return nil, nil, false
	}
	switch {
	case isOuterColumn(left.Index, outerWidth) && isInnerColumn(right.Index, outerWidth, innerWidth):
		return left, right, true
	case isOuterColumn(right.Index, outerWidth) && isInnerColumn(left.Index, outerWidth, innerWidth):
		return right, left, true
	default:
		return nil, nil, false
	}
}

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

// appendJoinKeys appends the canonical encoding of the key columns to b and
// reports whether every key value is non-NULL. A NULL key never matches, so the
// caller skips the row (build side) or probes nothing (probe side). inner
// selects which side of each joinKey to encode.
func appendJoinKeys(b []byte, values []any, keys []joinKey, inner bool) ([]byte, bool) {
	for _, k := range keys {
		idx := k.outerIdx
		if inner {
			idx = k.innerIdx
		}
		v := values[idx]
		if isNullValue(v) {
			return b, false
		}
		b = appendJoinKey(b, v)
	}
	return b, true
}

// appendJoinKey appends a canonical key for a join-column value. It extends
// appendGroupKey so numeric values that compare equal also key equal: an int 1
// and a float 1.0 hash to the same bucket, matching the CompareValues equality
// the nested-loop join uses. A NULL is never keyed by callers, since it never
// matches. Successive calls concatenate unambiguously, so a multi-column key is
// the concatenation of its columns' encodings.
func appendJoinKey(b []byte, v any) []byte {
	switch val := v.(type) {
	case float64:
		if key, ok := integralKey(val); ok {
			return appendGroupKey(b, key)
		}
	case float32:
		if key, ok := integralKey(float64(val)); ok {
			return appendGroupKey(b, key)
		}
	}
	return appendGroupKey(b, v)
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
