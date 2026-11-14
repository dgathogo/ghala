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

// HashJoinOperator evaluates an equi-join by building a hash table over the
// inner side's key column and probing it once per outer row, so an inner table
// of N rows is walked once rather than once per outer row. It supports the same
// join sides as NestedLoopJoinOperator and mirrors its output and NULL
// semantics: the combined row is the outer values followed by the inner values,
// and a NULL key never matches.
//
// It is valid only when the condition is a single equality between one outer and
// one inner column; buildJoinOperator constructs it only then, and it keys on
// those two columns directly instead of re-evaluating the condition per pair.
type HashJoinOperator struct {
	Outer      Operator
	Inner      Operator
	InnerTable string
	On         prql.Expr
	Side       string
	Params     []any
	schema     []string

	// outerKeyIdx and innerKeyIdx are the key columns' positions within the
	// outer and inner tuples respectively.
	outerKeyIdx int
	innerKeyIdx int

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
}

// NewHashJoinOperator creates a HashJoinOperator over the given equi-join keys.
// outerKey indexes the outer tuple, while innerKey.Index is in the join frame's
// coordinates — the outer columns are a prefix, so the inner column's local
// position is innerKey.Index minus the outer width.
func NewHashJoinOperator(
	outer Operator,
	inner Operator,
	innerTable string,
	on prql.Expr,
	outerKey, innerKey *prql.ColumnRef,
	side string,
	params []any,
) (*HashJoinOperator, error) {
	if outer == nil || inner == nil {
		return nil, errors.New("join requires both outer and inner operators")
	}
	if on == nil {
		return nil, errors.New("join requires 'on' condition expression")
	}
	if outerKey == nil || innerKey == nil {
		return nil, errors.New("hash join requires both join keys")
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

	outerSchema := outer.Schema()
	innerSchema := inner.Schema()
	innerKeyIdx := innerKey.Index - len(outerSchema)
	if outerKey.Index < 0 || outerKey.Index >= len(outerSchema) {
		return nil, fmt.Errorf("hash join outer key %q is not an outer column", outerKey.Name)
	}
	if innerKeyIdx < 0 || innerKeyIdx >= len(innerSchema) {
		return nil, fmt.Errorf("hash join inner key %q is not an inner column", innerKey.Name)
	}

	combinedSchema := make([]string, 0, len(outerSchema)+len(innerSchema))
	combinedSchema = append(combinedSchema, outerSchema...)
	for _, col := range innerSchema {
		if strings.Contains(col, ".") {
			combinedSchema = append(combinedSchema, col)
		} else {
			combinedSchema = append(combinedSchema, innerTable+"."+col)
		}
	}

	return &HashJoinOperator{
		Outer:       outer,
		Inner:       inner,
		InnerTable:  innerTable,
		On:          on,
		Side:        normalizedSide,
		Params:      params,
		schema:      combinedSchema,
		outerKeyIdx: outerKey.Index,
		innerKeyIdx: innerKeyIdx,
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
		key := cloned.Values[op.innerKeyIdx]
		if isNullValue(key) {
			continue
		}
		keyBuf = appendJoinKey(keyBuf[:0], key)
		k := string(keyBuf)
		op.buckets[k] = append(op.buckets[k], idx)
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
			key := op.currentOuter.Values[op.outerKeyIdx]
			if isNullValue(key) {
				op.currentBucket = nil
			} else {
				op.keyBuf = appendJoinKey(op.keyBuf[:0], key)
				op.currentBucket = op.buckets[string(op.keyBuf)]
			}
		}

		for op.bucketCursor < len(op.currentBucket) {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			i := op.currentBucket[op.bucketCursor]
			op.bucketCursor++
			op.matchedCurrentOuter = true
			op.matchedInner[i] = true
			return snapshot(op.combine(op.currentOuter, op.innerTuples[i])), nil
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

// buildJoinOperator builds the join operator for a condition: a hash join when
// the condition is a single equi-join between one outer and one inner column,
// and the nested-loop join otherwise (a range condition, a cross join, or a
// condition that does not relate one outer column to one inner column). Both
// produce the same rows and schema.
func buildJoinOperator(
	outer, inner Operator,
	innerTable string,
	on prql.Expr,
	side string,
	params []any,
) (Operator, error) {
	outerKey, innerKey, ok := equiJoinKeys(on, len(outer.Schema()), len(inner.Schema()))
	if ok {
		return NewHashJoinOperator(outer, inner, innerTable, on, outerKey, innerKey, side, params)
	}
	return NewNestedLoopJoinOperator(outer, inner, innerTable, on, side, params)
}

// equiJoinKeys reports the outer and inner key columns of a single equality
// between one outer column and one inner column. outerWidth is the number of
// columns on the outer side: the join condition is resolved against the frame of
// outer columns followed by inner columns, so a column reference below
// outerWidth is an outer column and one at or above it is an inner column. A
// non-equality, or an equality that does not cross the two sides, is not a
// hash-join key.
func equiJoinKeys(
	on prql.Expr,
	outerWidth, innerWidth int,
) (outer, inner *prql.ColumnRef, ok bool) {
	bin, isBinary := on.(*prql.Binary)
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

// appendJoinKey appends a canonical key for a join-column value. It extends
// appendGroupKey so numeric values that compare equal also key equal: an int 1
// and a float 1.0 hash to the same bucket, matching the CompareValues equality
// the nested-loop join uses. A NULL is never keyed by callers, since it never
// matches.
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
