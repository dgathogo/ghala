package exec

import (
	"context"
	"errors"
	"fmt"
	"io"

	"ghala.dev/internal/prql"
)

// HashAntiJoinOperator evaluates an unmatched-left equi-join pattern
// (`from L | join side:left R (on) | filter R.<col> == null` where R.<col> is
// proven non-NULL on matched rows) by hashing only the build side's non-NULL
// keys and streaming Outer tuples that fail to match any build row.
//
// Unlike HashJoinOperator, HashAntiJoinOperator always builds on Inner (so a
// parent IndexGroupCountOperator can call initBuild first and check RightEmpty()
// without touching Outer), retains build row values only when residual != nil,
// and never allocates matched-build flags.
type HashAntiJoinOperator struct {
	Outer        Operator
	Inner        Operator
	InnerTable   string
	Params       []any
	MaxBuildRows int
	schema       []string

	outerWidth int
	innerWidth int
	keys       []joinKey
	residual   prql.Expr

	table         joinHashTable
	buildRows     []Tuple
	buildFlat     []any
	buildPrepared bool
	buildRowCount int64
	probeRows     int64

	keyBuf   []byte
	keyCtx   EvalContext
	evalBuf  []any
	combined Tuple
	evalCtx  EvalContext
}

// NewHashAntiJoinOperator creates a HashAntiJoinOperator over cross-side
// equality keys and an optional per-pair residual predicate.
func NewHashAntiJoinOperator(
	outer Operator,
	inner Operator,
	innerTable string,
	keys []joinKey,
	residual prql.Expr,
	params []any,
) (*HashAntiJoinOperator, error) {
	if outer == nil || inner == nil {
		return nil, errors.New("anti join requires both outer and inner operators")
	}
	if len(keys) == 0 {
		return nil, errors.New("hash anti join requires at least one key")
	}
	outerLen := len(outer.Schema())
	innerLen := len(inner.Schema())
	if err := validateJoinKeys(keys, outerLen, innerLen); err != nil {
		return nil, err
	}
	return &HashAntiJoinOperator{
		Outer:      outer,
		Inner:      inner,
		InnerTable: innerTable,
		Params:     params,
		schema:     buildJoinSchema(outer.Schema(), inner.Schema(), innerTable),
		outerWidth: outerLen,
		innerWidth: innerLen,
		keys:       keys,
		residual:   residual,
	}, nil
}

// initBuild drains Inner into the hash table of non-NULL keys. NULL-keyed build
// rows are skipped because NULL can never match any outer probe row.
func (op *HashAntiJoinOperator) initBuild(ctx context.Context) error {
	if err := op.Inner.Init(ctx); err != nil {
		_ = op.Inner.Close()
		return err
	}
	defer func() {
		_ = op.Inner.Close()
	}()
	op.evalCtx = EvalContext{Params: op.Params}
	op.keyCtx = EvalContext{Params: op.Params}
	op.buildRows = op.buildRows[:0]
	op.buildFlat = op.buildFlat[:0]
	op.buildRowCount = 0
	op.probeRows = 0
	op.buildPrepared = false

	limit := op.MaxBuildRows
	if limit <= 0 {
		limit = DefaultHashJoinBuildLimit
	}
	expectedRows := 0
	if n, ok := exactRowCount(op.Inner); ok && n > 0 {
		expectedRows = min(n, limit)
		if op.residual != nil {
			if cap(op.buildRows) < expectedRows {
				op.buildRows = make([]Tuple, 0, expectedRows)
			}
			if cap(op.buildFlat) < expectedRows*op.innerWidth {
				op.buildFlat = make([]any, 0, expectedRows*op.innerWidth)
			}
		}
	}
	op.table.reset(expectedRows)

	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		tup, err := op.Inner.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return err
		}
		op.buildRowCount++
		keyBuf, ok, kerr := appendJoinKeysFor(op.keys, &op.keyCtx, op.outerWidth, op.keyBuf[:0], tup, true)
		op.keyBuf = keyBuf
		if kerr != nil {
			return kerr
		}
		if !ok {
			// A NULL key in R can never match any L row in an equi-join.
			continue
		}
		if op.table.nonNull >= limit {
			return fmt.Errorf("%w (%d rows)", ErrHashJoinMemoryLimit, limit)
		}
		if op.residual != nil {
			op.buildRows = append(op.buildRows, Tuple{RowID: tup.RowID})
			op.buildFlat = append(op.buildFlat, tup.Values...)
		}
		op.table.record(keyBuf, true)
	}
	op.table.build()
	if op.residual != nil && op.innerWidth > 0 {
		for i := range op.buildRows {
			op.buildRows[i].Values = op.buildFlat[i*op.innerWidth : (i+1)*op.innerWidth]
		}
	}
	op.buildPrepared = true
	return nil
}

// RightEmpty reports whether the prepared build side contains zero matchable
// (non-NULL-key) rows, meaning every row from Outer survives unmatched.
func (op *HashAntiJoinOperator) RightEmpty() bool {
	return op.table.nonNull == 0
}

func (op *HashAntiJoinOperator) initProbe(ctx context.Context) error {
	op.buildPrepared = false
	op.probeRows = 0
	return op.Outer.Init(ctx)
}

func (op *HashAntiJoinOperator) Init(ctx context.Context) error {
	if !op.buildPrepared {
		if err := op.initBuild(ctx); err != nil {
			return err
		}
	}
	return op.initProbe(ctx)
}

func (op *HashAntiJoinOperator) Next(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		outerTup, err := op.Outer.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		if err != nil {
			return nil, err
		}
		op.probeRows++

		if op.table.nonNull == 0 {
			return combineJoinRows(
				&op.evalBuf, &op.combined, outerTup, nil, op.outerWidth, op.innerWidth,
			), nil
		}

		key, ok, kerr := appendJoinKeysFor(
			op.keys, &op.keyCtx, op.outerWidth, op.keyBuf[:0], outerTup, false,
		)
		op.keyBuf = key
		if kerr != nil {
			return nil, kerr
		}
		if !ok {
			// A NULL key on the outer side never matches R, so the row is emitted.
			return combineJoinRows(
				&op.evalBuf, &op.combined, outerTup, nil, op.outerWidth, op.innerWidth,
			), nil
		}

		probeHash := hashJoinKey(key)
		matched := false
		for idx := op.table.first(probeHash); idx >= 0; idx = op.table.next[int(idx)] {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			i := int(idx)
			if !op.table.matches(i, probeHash, key) {
				continue
			}
			if op.residual == nil {
				matched = true
				break
			}
			combined := combineJoinRows(
				&op.evalBuf, &op.combined, outerTup, &op.buildRows[i], op.outerWidth, op.innerWidth,
			)
			op.evalCtx.Tuple = combined
			res, err := Eval(op.residual, &op.evalCtx)
			if err != nil {
				return nil, err
			}
			if b, isBool := res.(bool); isBool && b {
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		return combineJoinRows(
			&op.evalBuf, &op.combined, outerTup, nil, op.outerWidth, op.innerWidth,
		), nil
	}
}

func (op *HashAntiJoinOperator) Close() error {
	clear(op.buildRows)
	op.buildRows = op.buildRows[:0]
	clear(op.buildFlat)
	op.buildFlat = op.buildFlat[:0]
	op.table.reset(0)
	op.buildPrepared = false
	op.keyBuf = op.keyBuf[:0]
	clear(op.evalBuf)
	op.evalBuf = op.evalBuf[:0]
	op.combined = Tuple{}
	_ = op.Outer.Close()
	_ = op.Inner.Close()
	return nil
}

func (op *HashAntiJoinOperator) Schema() []string {
	return op.schema
}
