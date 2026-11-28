package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// NestedLoopJoinOperator performs a nested-loop join. It supports INNER, LEFT,
// RIGHT, and FULL joins, plus the cross join PRQL writes as a `true` condition.
// The outer side streams and the inner side is cached, so the operator is
// O(outer × inner) time with O(inner) memory.
type NestedLoopJoinOperator struct {
	Outer      Operator
	Inner      Operator
	InnerTable string
	// On is the join condition; nil for a cross join (a `true` condition).
	On     prql.Expr
	Side   string
	Params []any
	schema []string

	// fast holds the condition's simple conjuncts, resolved once at construction
	// into (side, index) accessors and constants, so a pair is evaluated against
	// the two tuples via CompareValues before the combined row is materialized.
	// residual is the conjunction of the conjuncts the fast path cannot evaluate (a
	// computed or container operand), evaluated on the combined row; it is the
	// whole condition when no conjunct is simple.
	fast     []joinConjunct
	residual prql.Expr

	// outerWidth and innerWidth are the two sides' column counts, cached so
	// combine does not walk the operator chain for Schema() on every row.
	outerWidth int
	innerWidth int

	// preserveOuter and preserveInner report whether the join emits the outer's or
	// the inner's unmatched rows (a left/full or right/full join). When false, the
	// corresponding matched-flag bookkeeping is skipped entirely, so an inner join
	// neither allocates nor writes the flags it never reads.
	preserveOuter bool
	preserveInner bool

	// innerRows holds one header per cached inner row and innerFlat is their flat
	// backing store — row i occupies innerFlat[i*width:(i+1)*width] — so the cache
	// costs one amortized allocation rather than a slice per row. The inner
	// iterator is drained once and never advanced again, so its borrowed rows
	// would otherwise be overwritten.
	innerRows    []Tuple
	innerFlat    []any
	matchedInner []bool

	currentOuter        *Tuple
	innerCursor         int
	matchedCurrentOuter bool

	// pairsEvaluated is the explain-analyze counter: one increment per inner
	// iteration the predicate is evaluated on. combines counts the combined rows
	// materialized, so a plan shows how many pairs survived the fast predicate.
	pairsEvaluated int64
	combines       int64

	// emittingUnmatchedInner is set once the outer side is exhausted for a
	// right or full join; unmatchedCursor then walks the cached inner tuples.
	emittingUnmatchedInner bool
	unmatchedCursor        int

	// evalBuf backs the combined tuple the join hands out; it is reused across
	// combinations, so the returned tuple is borrowed. A consumer that retains a
	// row must Clone it, exactly as the scan's borrowed tuples require.
	evalBuf []any
	// combined is the reusable tuple header wrapping evalBuf, so handing out a
	// combination allocates nothing.
	combined Tuple

	// Reusable evaluation context to reduce allocations.
	evalCtx *EvalContext
}

// NewNestedLoopJoinOperator creates a NestedLoopJoinOperator.
func NewNestedLoopJoinOperator(
	outer Operator,
	inner Operator,
	innerTable string,
	on prql.Expr,
	side string,
	params []any,
) (*NestedLoopJoinOperator, error) {
	if outer == nil || inner == nil {
		return nil, errors.New("join requires both outer and inner operators")
	}
	if on == nil {
		return nil, errors.New("join requires 'on' condition expression")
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
	// A `true` condition is a cross join: there is no predicate to evaluate.
	if isTrueLiteral(on) {
		on = nil
	}

	outerSchema := outer.Schema()
	innerSchema := inner.Schema()

	combinedSchema := make([]string, 0, len(outerSchema)+len(innerSchema))
	combinedSchema = append(combinedSchema, outerSchema...)

	for _, col := range innerSchema {
		if strings.Contains(col, ".") {
			combinedSchema = append(combinedSchema, col)
		} else {
			combinedSchema = append(combinedSchema, innerTable+"."+col)
		}
	}

	fast, residual := compileJoinPredicate(on, len(outerSchema), len(innerSchema), params)

	return &NestedLoopJoinOperator{
		Outer:         outer,
		Inner:         inner,
		InnerTable:    innerTable,
		On:            on,
		Side:          normalizedSide,
		Params:        params,
		schema:        combinedSchema,
		fast:          fast,
		residual:      residual,
		outerWidth:    len(outerSchema),
		innerWidth:    len(innerSchema),
		preserveOuter: normalizedSide == "left" || normalizedSide == "full",
		preserveInner: normalizedSide == "right" || normalizedSide == "full",
		currentOuter:  nil,
		innerCursor:   0,
		evalCtx:       &EvalContext{Params: params},
	}, nil
}

// isTrueLiteral reports whether e is the boolean literal `true`, the condition
// PRQL uses to express a cross join.
func isTrueLiteral(e prql.Expr) bool {
	lit, ok := e.(*prql.Literal)
	if !ok {
		return false
	}
	b, ok := lit.Value.(bool)
	return ok && b
}

func (op *NestedLoopJoinOperator) Init(ctx context.Context) error {
	if err := op.Outer.Init(ctx); err != nil {
		return err
	}
	if err := op.Inner.Init(ctx); err != nil {
		return err
	}

	op.innerRows = op.innerRows[:0]
	op.innerFlat = op.innerFlat[:0]
	op.currentOuter = nil
	op.innerCursor = 0
	op.matchedCurrentOuter = false
	op.emittingUnmatchedInner = false
	op.unmatchedCursor = 0
	op.pairsEvaluated = 0
	op.combines = 0

	// Cache the inner rows in one flat buffer, so the whole cache costs one
	// amortized allocation instead of a []any and a *Tuple per row. A leaf scan's
	// exact row count sizes the buffer up front so it never grows; otherwise it
	// grows by append.
	width := len(op.Inner.Schema())
	op.innerRows = op.innerRows[:0]
	op.innerFlat = op.innerFlat[:0]
	if n, ok := exactRowCount(op.Inner); ok && n > 0 {
		if cap(op.innerRows) < n {
			op.innerRows = make([]Tuple, 0, n)
		}
		if cap(op.innerFlat) < n*width {
			op.innerFlat = make([]any, 0, n*width)
		}
	}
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
		op.innerRows = append(op.innerRows, Tuple{RowID: tuple.RowID})
		op.innerFlat = append(op.innerFlat, tuple.Values...)
	}
	// Point each header at its slice of the finished buffer; done after the drain
	// because appending may have moved it.
	for i := range op.innerRows {
		op.innerRows[i].Values = op.innerFlat[i*width : (i+1)*width]
	}

	// Track which inner rows matched, so a right or full join can emit the
	// unmatched ones once the outer side is exhausted. Only a preserved inner side
	// reads the flags, so an inner or left join neither allocates nor writes them.
	if op.preserveInner {
		op.matchedInner = reuseBools(op.matchedInner, len(op.innerRows))
	} else {
		op.matchedInner = nil
	}

	return nil
}

func (op *NestedLoopJoinOperator) Next(ctx context.Context) (*Tuple, error) {
	// preserveInner and matchedInner are immutable for the duration of the walk;
	// hoist them into locals so the match path does not reload them from the struct
	// after every call (the compiler cannot prove a method call does not mutate
	// them). A nil matchedInner means the inner side is not preserved, so the write
	// is skipped.
	preserveInner := op.preserveInner
	matchedInner := op.matchedInner
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}

		// Phase 2 (right/full): emit unmatched inner rows once the outer side
		// is exhausted.
		if op.emittingUnmatchedInner {
			for op.unmatchedCursor < len(op.innerRows) {
				i := op.unmatchedCursor
				op.unmatchedCursor++
				if !op.matchedInner[i] {
					return op.combine(nil, &op.innerRows[i]), nil
				}
			}
			return nil, io.EOF
		}

		// Phase 1: outer-driven.
		if op.currentOuter == nil {
			outerTup, err := op.Outer.Next(ctx)
			if errors.Is(err, io.EOF) {
				if preserveInner {
					op.emittingUnmatchedInner = true
					op.unmatchedCursor = 0
					continue
				}
				return nil, io.EOF
			}
			if err != nil {
				return nil, err
			}
			// The outer iterator is not advanced while this row drives the inner
			// loop, so its borrowed tuple stays valid and need not be copied.
			op.currentOuter = outerTup
			op.innerCursor = 0
			op.matchedCurrentOuter = false
		}

		for op.innerCursor < len(op.innerRows) {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			i := op.innerCursor
			innerTup := &op.innerRows[i]
			op.innerCursor++
			op.pairsEvaluated++

			// Evaluate the simple conjuncts against the two tuples before
			// materializing the combined row, so a rejected pair costs no combine.
			if !op.fastMatch(op.currentOuter, innerTup) {
				continue
			}
			combined := op.combine(op.currentOuter, innerTup)
			if op.residual != nil {
				op.evalCtx.Tuple = combined
				res, err := Eval(op.residual, op.evalCtx)
				if err != nil {
					return nil, err
				}
				b, ok := res.(bool)
				if !ok || !b {
					continue
				}
			}
			op.matchedCurrentOuter = true
			if matchedInner != nil {
				matchedInner[i] = true
			}
			return combined, nil
		}

		// Inner exhausted for this outer tuple.
		if op.preserveOuter && !op.matchedCurrentOuter {
			combined := op.combine(op.currentOuter, nil)
			op.currentOuter = nil
			return combined, nil
		}

		op.currentOuter = nil
	}
}

// fastMatch reports whether the pair satisfies every compiled conjunct.
func (op *NestedLoopJoinOperator) fastMatch(outer, inner *Tuple) bool {
	for i := range op.fast {
		if !op.fast[i].match(outer, inner) {
			return false
		}
	}
	return true
}

// combine builds one output row into the reusable evaluation buffer: the outer
// values followed by the inner values, with NULLs for a missing side. The
// returned tuple aliases the buffer and the reusable header, so it is borrowed:
// it is valid only until the next call, and a consumer that retains it must
// Clone it.
func (op *NestedLoopJoinOperator) combine(outer, inner *Tuple) *Tuple {
	op.combines++
	return combineJoinRows(
		&op.evalBuf,
		&op.combined,
		outer,
		inner,
		op.outerWidth,
		op.innerWidth,
	)
}

// reuseBools returns a zeroed bool slice of length n, reusing buf's backing array
// when it is large enough so a repeated Init does not reallocate.
func reuseBools(buf []bool, n int) []bool {
	if cap(buf) < n {
		return make([]bool, n)
	}
	buf = buf[:n]
	clear(buf)
	return buf
}

// combineJoinRows writes the outer values followed by the inner values into buf,
// NULL-filling whichever side is nil, and returns hdr aliasing the buffer's
// slice. It is shared by the nested-loop, hash, and index joins so all three
// produce the same combined row. The result is reused across calls, so a caller
// that retains it must Clone it first.
func combineJoinRows(buf *[]any, hdr, outer, inner *Tuple, outerLen, innerLen int) *Tuple {
	total := outerLen + innerLen
	if cap(*buf) < total {
		*buf = make([]any, total)
	}
	vals := (*buf)[:total]
	// Each present side's copy overwrites its own slots, so only the slots a side
	// leaves untouched need clearing. A full-width present side — the common case
	// — leaves none, so the buffer is not rewritten wholesale per row.
	outerN := 0
	if outer != nil {
		outerN = copy(vals[:outerLen], outer.Values)
	}
	clear(vals[outerN:outerLen])
	innerN := 0
	if inner != nil {
		innerN = copy(vals[outerLen:], inner.Values)
	}
	clear(vals[outerLen+innerN:])

	rowID := page.RowID(0)
	if outer != nil {
		rowID = outer.RowID
	}
	hdr.RowID = rowID
	hdr.Values = vals
	return hdr
}

func (op *NestedLoopJoinOperator) Close() error {
	clear(op.innerRows)
	op.innerRows = op.innerRows[:0]
	clear(op.innerFlat)
	op.innerFlat = op.innerFlat[:0]
	op.matchedInner = op.matchedInner[:0]
	op.currentOuter = nil
	clear(op.evalBuf)
	op.evalBuf = op.evalBuf[:0]
	op.combined = Tuple{}
	_ = op.Outer.Close()
	_ = op.Inner.Close()
	return nil
}

func (op *NestedLoopJoinOperator) Schema() []string {
	return op.schema
}
