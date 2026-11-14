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

	innerTuples  []*Tuple
	matchedInner []bool

	currentOuter        *Tuple
	innerCursor         int
	matchedCurrentOuter bool

	// emittingUnmatchedInner is set once the outer side is exhausted for a
	// right or full join; unmatchedCursor then walks the cached inner tuples.
	emittingUnmatchedInner bool
	unmatchedCursor        int

	// evalBuf backs the combined tuple the join condition is evaluated against;
	// it is reused across combinations. A matching row is snapshotted into a
	// fresh slice so a downstream blocking operator may retain it.
	evalBuf []any
	// combined is the reusable tuple header wrapping evalBuf, so building a
	// combination allocates only the snapshot the caller retains.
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

	return &NestedLoopJoinOperator{
		Outer:        outer,
		Inner:        inner,
		InnerTable:   innerTable,
		On:           on,
		Side:         normalizedSide,
		Params:       params,
		schema:       combinedSchema,
		currentOuter: nil,
		innerCursor:  0,
		evalCtx:      &EvalContext{Params: params},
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

	op.innerTuples = nil
	op.currentOuter = nil
	op.innerCursor = 0
	op.matchedCurrentOuter = false
	op.emittingUnmatchedInner = false
	op.unmatchedCursor = 0

	// Cache all inner tuples.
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
		op.innerTuples = append(op.innerTuples, tuple.Clone())
	}

	// Track which inner tuples matched, so a right or full join can emit the
	// unmatched ones once the outer side is exhausted.
	op.matchedInner = make([]bool, len(op.innerTuples))

	return nil
}

func (op *NestedLoopJoinOperator) Next(ctx context.Context) (*Tuple, error) {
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
			op.innerCursor = 0
			op.matchedCurrentOuter = false
		}

		for op.innerCursor < len(op.innerTuples) {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			i := op.innerCursor
			innerTup := op.innerTuples[i]
			op.innerCursor++

			combined := op.combine(op.currentOuter, innerTup)
			matched := true
			if op.On != nil {
				op.evalCtx.Tuple = combined
				res, err := Eval(op.On, op.evalCtx)
				if err != nil {
					return nil, err
				}
				b, ok := res.(bool)
				matched = ok && b
			}
			if matched {
				op.matchedCurrentOuter = true
				op.matchedInner[i] = true
				return snapshot(combined), nil
			}
		}

		// Inner exhausted for this outer tuple.
		if (op.Side == "left" || op.Side == "full") && !op.matchedCurrentOuter {
			combined := op.combine(op.currentOuter, nil)
			op.currentOuter = nil
			return snapshot(combined), nil
		}

		op.currentOuter = nil
	}
}

// combine builds one output row into the reusable evaluation buffer: the outer
// values followed by the inner values, with NULLs for a missing side. The
// returned tuple aliases the buffer and the reusable header, so it must be
// snapshotted before it is handed to a caller.
func (op *NestedLoopJoinOperator) combine(outer, inner *Tuple) *Tuple {
	return combineJoinRows(
		&op.evalBuf,
		&op.combined,
		outer,
		inner,
		len(op.Outer.Schema()),
		len(op.Inner.Schema()),
	)
}

// combineJoinRows writes the outer values followed by the inner values into buf,
// NULL-filling whichever side is nil, and returns hdr aliasing the buffer's
// slice. It is shared by the nested-loop and hash joins so both produce the same
// combined row. The result is reused across calls, so a caller that retains it
// must snapshot it first.
func combineJoinRows(buf *[]any, hdr, outer, inner *Tuple, outerLen, innerLen int) *Tuple {
	total := outerLen + innerLen
	if cap(*buf) < total {
		*buf = make([]any, total)
	}
	vals := (*buf)[:total]
	for i := range vals {
		vals[i] = nil
	}
	if outer != nil {
		copy(vals[:outerLen], outer.Values)
	}
	if inner != nil {
		copy(vals[outerLen:], inner.Values)
	}

	rowID := page.RowID(0)
	if outer != nil {
		rowID = outer.RowID
	}
	hdr.RowID = rowID
	hdr.Values = vals
	return hdr
}

// snapshot copies a combined tuple into a fresh slice, so the caller owns it
// and a downstream blocking operator (such as sort) may retain it.
func snapshot(t *Tuple) *Tuple {
	vals := make([]any, len(t.Values))
	copy(vals, t.Values)
	return &Tuple{RowID: t.RowID, Values: vals}
}

func (op *NestedLoopJoinOperator) Close() error {
	op.innerTuples = nil
	op.matchedInner = nil
	op.currentOuter = nil
	op.evalBuf = nil
	op.combined = Tuple{}
	_ = op.Outer.Close()
	_ = op.Inner.Close()
	return nil
}

func (op *NestedLoopJoinOperator) Schema() []string {
	return op.schema
}
