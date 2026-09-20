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

// NestedLoopJoinOperator performs a nested-loop join (INNER or LEFT).
type NestedLoopJoinOperator struct {
	Outer               Operator
	Inner               Operator
	InnerTable          string
	On                  prql.Expr
	Side                string
	Params              []any
	schema              []string
	innerTuples         []*Tuple
	currentOuter        *Tuple
	innerCursor         int
	matchedCurrentOuter bool
	// Reusable evaluation context to reduce allocations
	evalCtx *EvalContext
	// Reusable tuple values slice to reduce allocations
	reuseVals []any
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
	if normalizedSide != "inner" && normalizedSide != "left" {
		return nil, fmt.Errorf("unsupported join side %q (only 'inner' and 'left' are supported)", side)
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

	totalLen := len(outerSchema) + len(innerSchema)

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
		evalCtx:      &EvalContext{Schema: combinedSchema, Params: params},
		reuseVals:    make([]any, totalLen),
	}, nil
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

	// Cache all inner tuples
	for {
		if err := checkContext(ctx); err != nil {
			return err
		}
		tuple, err := op.Inner.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			return err
		}
		op.innerTuples = append(op.innerTuples, tuple)
	}

	return nil
}

func (op *NestedLoopJoinOperator) Next(ctx context.Context) (*Tuple, error) {
	// Reuse the evaluation context
	op.evalCtx.Tuple = nil

	for {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}

		if op.currentOuter == nil {
			outerTup, err := op.Outer.Next(ctx)
			if err != nil {
				return nil, err // io.EOF or error
			}
			op.currentOuter = outerTup
			op.innerCursor = 0
			op.matchedCurrentOuter = false
		}

		for op.innerCursor < len(op.innerTuples) {
			if err := checkContext(ctx); err != nil {
				return nil, err
			}
			innerTup := op.innerTuples[op.innerCursor]
			op.innerCursor++

			combined := op.combineTuples(op.currentOuter, innerTup)
			op.evalCtx.Tuple = combined

			matched, err := Eval(op.On, op.evalCtx)
			if err != nil {
				return nil, err
			}

			if b, ok := matched.(bool); ok && b {
				op.matchedCurrentOuter = true
				return combined, nil
			}
		}

		// Inner exhausted for this outer tuple
		if op.Side == "left" && !op.matchedCurrentOuter {
			combined := op.combineTuples(op.currentOuter, nil)
			op.currentOuter = nil
			return combined, nil
		}

		op.currentOuter = nil
	}
}

func (op *NestedLoopJoinOperator) combineTuples(outer, inner *Tuple) *Tuple {
	outerLen := len(op.Outer.Schema())
	innerLen := len(op.Inner.Schema())

	// Reuse the pre-allocated slice
	vals := op.reuseVals
	if len(vals) < outerLen+innerLen {
		vals = make([]any, outerLen+innerLen)
	}

	// Initialize all values to nil first to handle left joins properly
	for i := range vals {
		vals[i] = nil
	}

	if outer != nil {
		copy(vals[:outerLen], outer.Values)
	}
	if inner != nil {
		copy(vals[outerLen:outerLen+innerLen], inner.Values)
	}

	rowID := page.RowID(0)
	if outer != nil {
		rowID = outer.RowID
	}

	// Create new tuple but reuse the values slice
	return &Tuple{
		RowID:  rowID,
		Values: vals[:outerLen+innerLen],
	}
}

func (op *NestedLoopJoinOperator) Close() error {
	op.innerTuples = nil
	op.currentOuter = nil
	_ = op.Outer.Close()
	_ = op.Inner.Close()
	return nil
}

func (op *NestedLoopJoinOperator) Schema() []string {
	return op.schema
}
