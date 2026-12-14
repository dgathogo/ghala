package eval

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

// Expression evaluation limits and constants.
const (
	MaxEvalDepth         = 256
	MaxRegexPatternBytes = 4096
	maxRegexCacheEntries = 256
	PRQLVersion          = "0.13.0"
)

// Sentinel errors returned by expression evaluation.
var (
	ErrDivisionByZero = errors.New("exec: division by zero")
	ErrOverflow       = errors.New("exec: integer overflow")
	ErrEvalDepth      = errors.New("exec: expression depth exceeds limit")
	ErrUnimplemented  = errors.New("exec: unimplemented expression or function")
	ErrNonConstant    = errors.New("exec: expression is not constant")
)

// Params holds positional query parameters ($1 is Params[0], etc.).
type Params []record.Value

// RowView provides read-only column access over a single row for scalar evaluation.
type RowView interface {
	NumCols() int
	Col(idx int) (record.Value, error)
}

// ExcludedRowView optionally provides access to proposed `excluded.*` columns
// during `on conflict ... do update` evaluation.
type ExcludedRowView interface {
	RowView
	NumExcludedCols() int
	ExcludedCol(idx int) (record.Value, error)
}

// SliceRowView adapts a []record.Value into a RowView.
type SliceRowView []record.Value

// NumCols returns the number of columns in s.
func (s SliceRowView) NumCols() int { return len(s) }

// Col returns the value at column idx.
func (s SliceRowView) Col(idx int) (record.Value, error) {
	if idx < 0 || idx >= len(s) {
		return record.Value{}, ErrRowOutOfBounds
	}
	return s[idx], nil
}

// ConflictRowView pairs an existing RowView with a proposed Excluded RowView.
type ConflictRowView struct {
	Existing RowView
	Excluded RowView
}

// NumCols returns the column count of Existing.
func (c ConflictRowView) NumCols() int {
	if c.Existing == nil {
		return 0
	}
	return c.Existing.NumCols()
}

// Col returns column idx from Existing.
func (c ConflictRowView) Col(idx int) (record.Value, error) {
	if c.Existing == nil {
		return record.Value{}, ErrRowOutOfBounds
	}
	return c.Existing.Col(idx)
}

// NumExcludedCols returns the column count of Excluded.
func (c ConflictRowView) NumExcludedCols() int {
	if c.Excluded == nil {
		return 0
	}
	return c.Excluded.NumCols()
}

// ExcludedCol returns column idx from Excluded.
func (c ConflictRowView) ExcludedCol(idx int) (record.Value, error) {
	if c.Excluded == nil {
		return record.Value{}, ErrRowOutOfBounds
	}
	return c.Excluded.Col(idx)
}

// EvalContext configures scalar or vectorized expression evaluation.
//
//nolint:revive // canonical eval entry type name
type EvalContext struct {
	Row              RowView
	Excluded         RowView
	Params           Params
	Now              time.Time
	HasNow           bool
	Schema           []ir.Column
	Mem              *MemoryAccount
	DisallowVolatile bool
}

type evalNode struct {
	expr        ir.Expr
	outType     ColumnType
	hasConst    bool
	constVal    record.Value
	re          *regexp.Regexp
	reErr       error
	hasPattern  bool
	hasJSONPath bool
	jsonPath    jsonb.CompiledPath
	jsonPathErr error
	inSet       *compiledInSet
	children    []*evalNode
	branches    []evalBranch
}

type inSetKind uint8

const (
	inSetEmpty inSetKind = iota + 1
	inSetAllNull
	inSetBool
	inSetNumeric
	inSetText
	inSetBlob
	inSetDate
	inSetTime
	inSetTimestamp
	inSetUUID
	inSetEnum
)

type tsKey struct {
	sec  int64
	nsec uint32
}

type compiledInSet struct {
	kind     inSetKind
	hasNull  bool
	enumID   int
	hasFalse bool
	hasTrue  bool
	intSet   map[int64]struct{}
	floatSet map[uint64]struct{}
	textSet  map[string]struct{}
	dateSet  map[int32]struct{}
	uuidSet  map[[16]byte]struct{}
	tsSet    map[tsKey]struct{}
	enumSet  map[int16]struct{}
}

type evalBranch struct {
	cond *evalNode
	val  *evalNode
}

// ExprEvaluator is an immutable, goroutine-safe compiled scalar expression
// evaluator supporting both vectorized batch execution and scalar evaluation.
type ExprEvaluator struct {
	root       *evalNode
	inputTypes []ColumnType
	schema     []ir.Column
	rc         regexCache
}

// NewExprEvaluator compiles expr against inputTypes and optional PRQL column metadata.
func NewExprEvaluator(
	expr ir.Expr,
	inputTypes []ColumnType,
	schema []ir.Column,
) (*ExprEvaluator, error) {
	if expr == nil {
		return nil, fmt.Errorf("%w: nil expression", ErrInvalidArgument)
	}
	var clonedTypes []ColumnType
	if len(inputTypes) > 0 {
		clonedTypes = make([]ColumnType, len(inputTypes))
		for i := range inputTypes {
			clonedTypes[i] = inputTypes[i].Clone()
		}
	}
	ev := &ExprEvaluator{
		inputTypes: clonedTypes,
		schema:     schema,
	}
	root, _, err := compileEvalNode(expr, 1, inputTypes, schema, &ev.rc)
	if err != nil {
		return nil, err
	}
	ev.root = root
	return ev, nil
}

func compileEvalNode(
	expr ir.Expr,
	depth int,
	inputTypes []ColumnType,
	schema []ir.Column,
	rc *regexCache,
) (node *evalNode, pureConst bool, err error) {
	if expr == nil {
		return nil, false, fmt.Errorf("%w: nil expression", ErrInvalidArgument)
	}
	if depth > MaxEvalDepth {
		return nil, false, fmt.Errorf("%w: depth %d exceeds %d", ErrEvalDepth, depth, MaxEvalDepth)
	}

	n := &evalNode{
		expr:    expr,
		outType: inferExprColumnType(expr, inputTypes, schema),
	}

	pureConst = true
	switch ex := expr.(type) {
	case *ir.Literal, *ir.BlobLit, *ir.EnumRef:
		// Leaf constants.
	case *ir.ColumnRef, *ir.ExcludedRef, *ir.RowRef, *ir.Param:
		pureConst = false
	case *ir.Unary:
		sub, subConst, err := compileEvalNode(ex.Expr, depth+1, inputTypes, schema, rc)
		if err != nil {
			return nil, false, err
		}
		n.children = []*evalNode{sub}
		pureConst = subConst
	case *ir.IsNull:
		sub, subConst, err := compileEvalNode(ex.Expr, depth+1, inputTypes, schema, rc)
		if err != nil {
			return nil, false, err
		}
		n.children = []*evalNode{sub}
		pureConst = subConst
	case *ir.Binary:
		left, lConst, err := compileEvalNode(ex.Left, depth+1, inputTypes, schema, rc)
		if err != nil {
			return nil, false, err
		}
		right, rConst, err := compileEvalNode(ex.Right, depth+1, inputTypes, schema, rc)
		if err != nil {
			return nil, false, err
		}
		n.children = []*evalNode{left, right}
		pureConst = lConst && rConst
		if ex.Op == token.TokenRegex && rConst {
			precompileNodeRegex(n, right, rc)
		}
	case *ir.Case:
		n.branches = make([]evalBranch, len(ex.Branches))
		for i, br := range ex.Branches {
			cNode, cConst, err := compileEvalNode(br.Condition, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
			vNode, vConst, err := compileEvalNode(br.Value, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
			n.branches[i] = evalBranch{cond: cNode, val: vNode}
			pureConst = pureConst && cConst && vConst
		}
	case *ir.FString:
		n.children = make([]*evalNode, len(ex.Parts))
		for i, p := range ex.Parts {
			if p.Expr == nil {
				continue
			}
			sub, subConst, err := compileEvalNode(p.Expr, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
			n.children[i] = sub
			pureConst = pureConst && subConst
		}
	case *ir.Array:
		n.children = make([]*evalNode, len(ex.Items))
		for i, item := range ex.Items {
			sub, subConst, err := compileEvalNode(item, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
			n.children[i] = sub
			pureConst = pureConst && subConst
		}
		// Arrays are not scalar record.Values; do not constant-fold into constVal.
		return n, pureConst, nil
	case *ir.Range:
		var startN, endN *evalNode
		sConst, eConst := true, true
		if ex.Start != nil {
			startN, sConst, err = compileEvalNode(ex.Start, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
		}
		if ex.End != nil {
			endN, eConst, err = compileEvalNode(ex.End, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
		}
		n.children = []*evalNode{startN, endN}
		// Ranges are not scalar record.Values; do not constant-fold into constVal.
		return n, sConst && eConst, nil
	case *ir.Tuple:
		n.children = make([]*evalNode, len(ex.Fields))
		for i, f := range ex.Fields {
			sub, subConst, err := compileEvalNode(f.Value, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
			n.children[i] = sub
			pureConst = pureConst && subConst
		}
	case *ir.Call:
		if ex.Func == "std.date.now" {
			pureConst = false
		}
		n.children = make([]*evalNode, len(ex.Args))
		lastConst := false
		for i, a := range ex.Args {
			sub, subConst, err := compileEvalNode(a.Value, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
			n.children[i] = sub
			pureConst = pureConst && subConst
			lastConst = subConst
		}
		if ex.Func == "std.regex_search" && len(n.children) == 2 && lastConst {
			precompileNodeRegex(n, n.children[1], rc)
		}
		if ex.Func == "std.in" && len(n.children) == 2 {
			n.inSet = compileInSet(n.children[0])
		}
		if ex.Func == "std.json.get" && len(n.children) == 2 && n.children[0].hasConst {
			precompileNodeJSONPath(n, n.children[0])
		}
	default:
		return nil, false, fmt.Errorf("%w: unsupported expression %T", ErrUnimplemented, expr)
	}

	if pureConst {
		// Only cache constant folding when evaluation succeeds without error,
		// so dead short-circuit branches (e.g. false && (1/0 == 1)) never fault at compile time.
		if val, ferr := evalScalarCompiled(n, &EvalContext{Schema: schema, DisallowVolatile: true}, rc); ferr == nil {
			n.hasConst = true
			n.constVal = val
		}
	}
	return n, pureConst, nil
}

func precompileNodeRegex(parent, patternNode *evalNode, rc *regexCache) {
	val, err := evalScalarCompiled(patternNode, &EvalContext{DisallowVolatile: true}, rc)
	if err != nil || val.IsNull() || val.Type() != record.TypeText {
		return
	}
	re, rerr := rc.compile(val.Text())
	parent.hasPattern = true
	parent.re = re
	parent.reErr = rerr
}

func precompileNodeJSONPath(parent, pathNode *evalNode) {
	val := pathNode.constVal
	if val.IsToast() || val.IsNull() || val.Type() != record.TypeText || !utf8.ValidString(val.Text()) {
		return
	}
	cp, err := jsonb.CompilePath(val.Text())
	parent.hasJSONPath = true
	parent.jsonPath = cp
	parent.jsonPathErr = err
}

// OutputType returns the inferred ColumnType of the compiled expression.
func (e *ExprEvaluator) OutputType() ColumnType {
	if e == nil || e.root == nil {
		return ColumnType{}
	}
	return e.root.outType.Clone()
}

var emptySelection = []uint32{}

// EvalBatch evaluates the compiled expression over chunk with optional runtime context.
func (e *ExprEvaluator) EvalBatch(
	ctx context.Context,
	chunk *Chunk,
	mem *MemoryAccount,
	ectx *EvalContext,
) (*Vector, error) {
	if e == nil || e.root == nil {
		return nil, fmt.Errorf("%w: nil evaluator", ErrInvalidArgument)
	}
	if chunk == nil {
		return nil, fmt.Errorf("%w: nil chunk", ErrInvalidArgument)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	runCtx := normalizeBatchContext(ectx, e.schema)
	var sel []uint32
	if chunk.HasSel {
		sel = chunk.Sel
		if sel == nil {
			sel = emptySelection
		}
		for _, idx := range sel {
			if int(idx) >= chunk.Len {
				return nil, ErrRowOutOfBounds
			}
		}
	}
	return evalBatchNode(ctx, e.root, chunk, sel, mem, &runCtx, &e.rc)
}

// EvalFilter evaluates a boolean predicate over chunk, appending matching physical
// row indices to dstSel[:0].
func (e *ExprEvaluator) EvalFilter(
	ctx context.Context,
	chunk *Chunk,
	dstSel []uint32,
	ectx *EvalContext,
) ([]uint32, error) {
	if e == nil || e.root == nil {
		return nil, fmt.Errorf("%w: nil evaluator", ErrInvalidArgument)
	}
	if chunk == nil {
		return nil, fmt.Errorf("%w: nil chunk", ErrInvalidArgument)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	out := dstSel[:0]
	n := chunk.LogicalLen()
	if n == 0 {
		return out, nil
	}
	runCtx := normalizeBatchContext(ectx, e.schema)
	var sel []uint32
	if chunk.HasSel {
		sel = chunk.Sel
		if sel == nil {
			sel = emptySelection
		}
		for _, idx := range sel {
			if int(idx) >= chunk.Len {
				return nil, ErrRowOutOfBounds
			}
		}
	}
	if fusedSel, handled, ferr := tryEvalFilterNode(ctx, e.root, chunk, sel, out, &runCtx); handled {
		return fusedSel, ferr
	}
	var mem *MemoryAccount
	if ectx != nil {
		mem = ectx.Mem
	}
	vec, err := e.EvalBatch(ctx, chunk, mem, ectx)
	if err != nil {
		return nil, err
	}
	defer vec.Close()

	if vec.Type() != record.TypeBool {
		for i := range n {
			if !vec.IsNull(i) {
				return nil, fmt.Errorf(
					"%w: filter predicate must return bool, got %s",
					record.ErrTypeMismatch,
					vec.Type(),
				)
			}
		}
		return out, nil
	}
	bools := vec.Bools()
	for i := range n {
		if !vec.IsNull(i) && bools[i] {
			out = append(out, uint32(chunk.RowIndex(i)))
		}
	}
	return out, nil
}

// EvalRow evaluates the compiled expression against a single row context.
func (e *ExprEvaluator) EvalRow(ectx *EvalContext) (record.Value, error) {
	if e == nil || e.root == nil {
		return record.Value{}, fmt.Errorf("%w: nil evaluator", ErrInvalidArgument)
	}
	runCtx := normalizeBatchContext(ectx, e.schema)
	return evalScalarCompiled(e.root, &runCtx, &e.rc)
}

func normalizeBatchContext(ectx *EvalContext, schema []ir.Column) EvalContext {
	if ectx == nil {
		return EvalContext{
			Now:    time.Now().UTC(),
			HasNow: true,
			Schema: schema,
		}
	}
	out := *ectx
	if len(out.Schema) == 0 {
		out.Schema = schema
	}
	if !out.HasNow && out.Now.IsZero() && !out.DisallowVolatile {
		out.Now = time.Now().UTC()
		out.HasNow = true
	} else if !out.Now.IsZero() {
		out.Now = out.Now.UTC()
		out.HasNow = true
	}
	return out
}

// EvalScalar evaluates expr with optional EvalContext.
//
//nolint:revive // canonical eval entry point name
func EvalScalar(expr ir.Expr, ectx *EvalContext) (record.Value, error) {
	if expr == nil {
		return record.Value{}, fmt.Errorf("%w: nil expression", ErrInvalidArgument)
	}
	var runCtx EvalContext
	if ectx != nil {
		runCtx = *ectx
	}
	if !runCtx.HasNow && runCtx.Now.IsZero() && !runCtx.DisallowVolatile {
		runCtx.Now = time.Now().UTC()
		runCtx.HasNow = true
	} else if !runCtx.Now.IsZero() {
		runCtx.Now = runCtx.Now.UTC()
		runCtx.HasNow = true
	}
	node, _, err := compileEvalNode(expr, 1, nil, runCtx.Schema, nil)
	if err != nil {
		return record.Value{}, err
	}
	return evalScalarCompiled(node, &runCtx, nil)
}

// FoldConstant evaluates expr if and only if it is a pure deterministic constant expression.
func FoldConstant(expr ir.Expr) (record.Value, bool, error) {
	if expr == nil {
		return record.NullValue(), false, fmt.Errorf("%w: nil expression", ErrInvalidArgument)
	}
	node, pureConst, err := compileEvalNode(expr, 1, nil, nil, nil)
	if err != nil {
		return record.NullValue(), false, err
	}
	if !pureConst {
		return record.NullValue(), false, nil
	}
	if node.hasConst {
		return node.constVal.Clone(), true, nil
	}
	val, err := evalScalarCompiled(node, &EvalContext{DisallowVolatile: true}, nil)
	if err != nil {
		return record.NullValue(), false, err
	}
	return val, true, nil
}
