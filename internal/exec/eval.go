package exec

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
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
type EvalContext struct {
	Row              RowView
	Excluded         RowView
	Params           Params
	Now              time.Time
	HasNow           bool
	Schema           []prql.Column
	Mem              *MemoryAccount
	DisallowVolatile bool
}

type evalNode struct {
	expr        prql.Expr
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
	schema     []prql.Column
	rc         regexCache
}

// NewExprEvaluator compiles expr against inputTypes into a reusable ExprEvaluator.
func NewExprEvaluator(expr prql.Expr, inputTypes []ColumnType) (*ExprEvaluator, error) {
	return NewExprEvaluatorWithSchema(expr, inputTypes, nil)
}

// NewExprEvaluatorWithSchema compiles expr with optional PRQL column metadata.
func NewExprEvaluatorWithSchema(
	expr prql.Expr,
	inputTypes []ColumnType,
	schema []prql.Column,
) (*ExprEvaluator, error) {
	if expr == nil {
		return nil, fmt.Errorf("%w: nil expression", ErrInvalidArgument)
	}
	var clonedTypes []ColumnType
	if len(inputTypes) > 0 {
		clonedTypes = make([]ColumnType, len(inputTypes))
		for i := range inputTypes {
			clonedTypes[i] = inputTypes[i].clone()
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
	expr prql.Expr,
	depth int,
	inputTypes []ColumnType,
	schema []prql.Column,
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
	case *prql.Literal, *prql.BlobLit, *prql.EnumRef:
		// Leaf constants.
	case *prql.ColumnRef, *prql.ExcludedRef, *prql.RowRef, *prql.Param:
		pureConst = false
	case *prql.Unary:
		sub, subConst, err := compileEvalNode(ex.Expr, depth+1, inputTypes, schema, rc)
		if err != nil {
			return nil, false, err
		}
		n.children = []*evalNode{sub}
		pureConst = subConst
	case *prql.IsNull:
		sub, subConst, err := compileEvalNode(ex.Expr, depth+1, inputTypes, schema, rc)
		if err != nil {
			return nil, false, err
		}
		n.children = []*evalNode{sub}
		pureConst = subConst
	case *prql.Binary:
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
	case *prql.Case:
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
	case *prql.FString:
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
	case *prql.Array:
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
	case *prql.Range:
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
	case *prql.Tuple:
		n.children = make([]*evalNode, len(ex.Fields))
		for i, f := range ex.Fields {
			sub, subConst, err := compileEvalNode(f.Value, depth+1, inputTypes, schema, rc)
			if err != nil {
				return nil, false, err
			}
			n.children[i] = sub
			pureConst = pureConst && subConst
		}
	case *prql.Call:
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
	return e.root.outType.clone()
}

// EvalBatch evaluates the compiled expression over the selected rows of chunk.
func (e *ExprEvaluator) EvalBatch(ctx context.Context, chunk *Chunk, mem *MemoryAccount) (*Vector, error) {
	return e.EvalBatchWithContext(ctx, chunk, mem, nil)
}

var emptySelection = []uint32{}

// EvalBatchWithContext evaluates the compiled expression with explicit runtime context.
func (e *ExprEvaluator) EvalBatchWithContext(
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

// EvalFilter evaluates a boolean predicate over the selected rows of chunk,
// appending matching physical row indices to dstSel[:0].
func (e *ExprEvaluator) EvalFilter(
	ctx context.Context,
	chunk *Chunk,
	dstSel []uint32,
) ([]uint32, error) {
	return e.EvalFilterWithContext(ctx, chunk, dstSel, nil)
}

// EvalFilterWithContext evaluates a boolean predicate with explicit runtime context.
func (e *ExprEvaluator) EvalFilterWithContext(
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
	vec, err := e.EvalBatchWithContext(ctx, chunk, mem, ectx)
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
	return e.evalRow(ectx)
}

func (e *ExprEvaluator) evalRow(ectx *EvalContext) (record.Value, error) {
	if e == nil || e.root == nil {
		return record.Value{}, fmt.Errorf("%w: nil evaluator", ErrInvalidArgument)
	}
	runCtx := normalizeBatchContext(ectx, e.schema)
	return evalScalarCompiled(e.root, &runCtx, &e.rc)
}

func normalizeBatchContext(ectx *EvalContext, schema []prql.Column) EvalContext {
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

// EvalScalar evaluates expr over a single row and parameter list.
func EvalScalar(expr prql.Expr, row RowView, params Params) (record.Value, error) {
	return EvalScalarWithContext(expr, &EvalContext{
		Row:    row,
		Params: params,
		Now:    time.Now().UTC(),
		HasNow: true,
	})
}

// EvalScalarWithContext evaluates expr with explicit EvalContext.
func EvalScalarWithContext(expr prql.Expr, ectx *EvalContext) (record.Value, error) {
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
func FoldConstant(expr prql.Expr) (record.Value, bool, error) {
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

// ---------------------------------------------------------------------------
// Scalar evaluation
// ---------------------------------------------------------------------------

func evalScalarCompiled(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if node.hasConst {
		return node.constVal.Clone(), nil
	}
	switch ex := node.expr.(type) {
	case *prql.Literal:
		return evalLiteral(ex)
	case *prql.BlobLit:
		return record.BlobValue(ex.Data), nil
	case *prql.EnumRef:
		return record.EnumValue(ex.Value), nil
	case *prql.Param:
		return coerceParamValue(ex, ectx.Params)
	case *prql.ColumnRef:
		return evalColumnRefScalar(ex.Index, ex.Path, ectx.Row, ectx.Schema)
	case *prql.ExcludedRef:
		return evalExcludedRefScalar(ex.Index, ex.Path, ectx)
	case *prql.RowRef:
		return evalRowRefScalar(ex, ectx.Row)
	case *prql.Tuple:
		fields := make([]record.Value, len(node.children))
		for i, ch := range node.children {
			v, err := evalScalarCompiled(ch, ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			fields[i] = v
		}
		return record.StructValue(fields), nil
	case *prql.Unary:
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		return evalUnaryScalar(ex.Op, v)
	case *prql.IsNull:
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		isNull := v.IsNull()
		if ex.Not {
			return record.BoolValue(!isNull), nil
		}
		return record.BoolValue(isNull), nil
	case *prql.Binary:
		return evalBinaryScalar(node, ex, ectx, rc)
	case *prql.Case:
		for _, br := range node.branches {
			cv, err := evalScalarCompiled(br.cond, ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			tri, err := valToTriBool(cv)
			if err != nil {
				return record.Value{}, err
			}
			if tri.IsTrue() {
				return evalScalarCompiled(br.val, ectx, rc)
			}
		}
		return record.NullValue(), nil
	case *prql.FString:
		return evalFStringScalar(node, ex, ectx, rc)
	case *prql.Array, *prql.Range:
		return record.Value{}, fmt.Errorf(
			"%w: collection literal %T is only valid inside `in`",
			record.ErrTypeMismatch,
			ex,
		)
	case *prql.Call:
		return evalCallScalar(node, ex, ectx, rc)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported expression %T", ErrUnimplemented, node.expr)
	}
}

func evalColumnRefScalar(colIdx int, path []int, row RowView, schema []prql.Column) (record.Value, error) {
	if row == nil {
		return record.Value{}, fmt.Errorf("%w: column reference requires row", ErrInvalidArgument)
	}
	val, err := row.Col(colIdx)
	if err != nil {
		return record.Value{}, err
	}
	var colMeta *prql.Column
	if colIdx >= 0 && colIdx < len(schema) {
		colMeta = &schema[colIdx]
	}
	return walkStructPath(val, path, colMeta)
}

func evalExcludedRefScalar(colIdx int, path []int, ectx *EvalContext) (record.Value, error) {
	var val record.Value
	var err error
	if ectx.Excluded != nil {
		val, err = ectx.Excluded.Col(colIdx)
	} else if exRow, ok := ectx.Row.(ExcludedRowView); ok {
		val, err = exRow.ExcludedCol(colIdx)
	} else {
		return record.Value{}, fmt.Errorf("%w: excluded reference requires excluded row", ErrInvalidArgument)
	}
	if err != nil {
		return record.Value{}, err
	}
	var colMeta *prql.Column
	if colIdx >= 0 && colIdx < len(ectx.Schema) {
		colMeta = &ectx.Schema[colIdx]
	}
	return walkStructPath(val, path, colMeta)
}

func walkStructPath(val record.Value, path []int, colMeta *prql.Column) (record.Value, error) {
	if val.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	for _, fid := range path {
		if val.IsNull() {
			return record.NullValue(), nil
		}
		if val.Type() != record.TypeStruct {
			return record.Value{}, fmt.Errorf(
				"%w: field access requires struct, got %s",
				record.ErrTypeMismatch,
				val.Type(),
			)
		}
		fields := val.StructFields()
		childIdx := resolveStructFieldIdx(fid, len(fields), colMeta)
		if childIdx < 0 || childIdx >= len(fields) {
			return record.Value{}, fmt.Errorf("%w: struct field ID %d out of bounds", ErrInvalidArgument, fid)
		}
		val = fields[childIdx]
		if val.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if colMeta != nil && childIdx < len(colMeta.Fields) {
			colMeta = &colMeta.Fields[childIdx]
		} else {
			colMeta = nil
		}
	}
	return val, nil
}

func evalRowRefScalar(ex *prql.RowRef, row RowView) (record.Value, error) {
	if row == nil {
		return record.Value{}, fmt.Errorf("%w: row reference %q requires row", ErrInvalidArgument, ex.Which)
	}
	n := len(ex.Names)
	if ex.Offset < 0 || ex.Offset+n > row.NumCols() {
		return record.Value{}, ErrRowOutOfBounds
	}
	fields := make([]record.Value, n)
	for i := range n {
		v, err := row.Col(ex.Offset + i)
		if err != nil {
			return record.Value{}, err
		}
		fields[i] = v
	}
	return record.StructValue(fields), nil
}

func evalBinaryScalar(
	node *evalNode,
	ex *prql.Binary,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	leftNode, rightNode := node.children[0], node.children[1]
	switch ex.Op {
	case token.TokenAnd:
		lv, err := evalScalarCompiled(leftNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		lt, err := valToTriBool(lv)
		if err != nil {
			return record.Value{}, err
		}
		if lt == valcmp.TriFalse {
			return record.BoolValue(false), nil
		}
		rv, err := evalScalarCompiled(rightNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		rt, err := valToTriBool(rv)
		if err != nil {
			return record.Value{}, err
		}
		return triBoolToValue(lt.And(rt)), nil
	case token.TokenOr:
		lv, err := evalScalarCompiled(leftNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		lt, err := valToTriBool(lv)
		if err != nil {
			return record.Value{}, err
		}
		if lt == valcmp.TriTrue {
			return record.BoolValue(true), nil
		}
		rv, err := evalScalarCompiled(rightNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		rt, err := valToTriBool(rv)
		if err != nil {
			return record.Value{}, err
		}
		return triBoolToValue(lt.Or(rt)), nil
	case token.TokenCoalesce:
		lv, err := evalScalarCompiled(leftNode, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if !lv.IsNull() {
			return lv, nil
		}
		return evalScalarCompiled(rightNode, ectx, rc)
	}

	lv, err := evalScalarCompiled(leftNode, ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	rv, err := evalScalarCompiled(rightNode, ectx, rc)
	if err != nil {
		return record.Value{}, err
	}

	switch ex.Op {
	case token.TokenPlus, token.TokenMinus, token.TokenStar,
		token.TokenSlash, token.TokenIntDiv, token.TokenPercent, token.TokenPow:
		return evalArithBinary(ex.Op, lv, rv)
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		opts := compareOptionsForExprs(ex.Left, ex.Right)
		return evalCompareBinary(ex.Op, lv, rv, opts, isDynamicComparePair(ex.Left, ex.Right))
	case token.TokenTilde:
		return evalMatchBinary(token.TokenTilde, lv, rv, rc)
	case token.TokenRegex:
		if node.hasPattern {
			return evalCompiledRegex(lv, rv, node.re, node.reErr)
		}
		return evalMatchBinary(token.TokenRegex, lv, rv, rc)
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported binary operator %s", ErrUnimplemented, ex.Op)
	}
}

func evalCompiledRegex(lv, rv record.Value, re *regexp.Regexp, reErr error) (record.Value, error) {
	if reErr != nil {
		return record.Value{}, reErr
	}
	if lv.IsToast() || rv.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if lv.IsNull() || rv.IsNull() {
		return record.NullValue(), nil
	}
	if lv.Type() != record.TypeText || rv.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: regex match requires text operands", record.ErrTypeMismatch)
	}
	if !utf8.ValidString(lv.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.BoolValue(re.MatchString(lv.Text())), nil
}

func exprEnumID(e prql.Expr) int {
	switch ex := e.(type) {
	case *prql.ColumnRef:
		return ex.EnumID
	case *prql.ExcludedRef:
		return ex.EnumID
	case *prql.Param:
		return ex.EnumID
	case *prql.EnumRef:
		return ex.EnumID
	default:
		return 0
	}
}

func compareOptionsForExprs(l, r prql.Expr) valcmp.CompareOptions {
	return valcmp.CompareOptions{
		LeftEnumID:  exprEnumID(l),
		RightEnumID: exprEnumID(r),
	}
}

func isDynamicCompareExpr(e prql.Expr) bool {
	switch ex := e.(type) {
	case *prql.Call:
		return ex.Func == "std.json.get" || ex.Type == prql.TypeUnknown
	case *prql.ColumnRef:
		return ex.Type == prql.TypeUnknown
	case *prql.ExcludedRef:
		return ex.Type == prql.TypeUnknown
	case *prql.Binary:
		return ex.Type == prql.TypeUnknown
	case *prql.Unary:
		return ex.Type == prql.TypeUnknown
	case *prql.Case:
		return ex.Type == prql.TypeUnknown
	default:
		return false
	}
}

func isDynamicComparePair(l, r prql.Expr) bool {
	return isDynamicCompareExpr(l) || isDynamicCompareExpr(r)
}

func evalFStringScalar(
	node *evalNode,
	ex *prql.FString,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	var b strings.Builder
	for i, part := range ex.Parts {
		if part.Expr == nil {
			b.WriteString(part.Text)
			continue
		}
		val, err := evalScalarCompiled(node.children[i], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if val.IsNull() {
			return record.NullValue(), nil
		}
		s, err := formatValueText(val)
		if err != nil {
			return record.Value{}, err
		}
		b.WriteString(s)
	}
	out := b.String()
	if !utf8.ValidString(out) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.TextValue(out), nil
}

func evalCallScalar(
	node *evalNode,
	ex *prql.Call,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if op, ok := stdBinaryOps[ex.Func]; ok {
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf(
				"%w: %s expects 2 arguments, got %d",
				ErrInvalidArgument,
				ex.Func,
				len(node.children),
			)
		}
		synth := &prql.Binary{
			Op:    op,
			Left:  ex.Args[0].Value,
			Right: ex.Args[1].Value,
			Type:  ex.Type,
		}
		synthNode := &evalNode{
			expr:       synth,
			children:   node.children,
			hasPattern: node.hasPattern,
			re:         node.re,
			reErr:      node.reErr,
		}
		return evalBinaryScalar(synthNode, synth, ectx, rc)
	}

	switch ex.Func {
	case "std.neg":
		return evalUnaryCall(node, token.TokenMinus, ectx, rc)
	case "std.not":
		return evalUnaryCall(node, token.TokenNot, ectx, rc)
	case "std.coalesce":
		return evalCoalesceCall(node, ectx, rc)
	case "std.in":
		return evalInCall(node, ectx, rc)
	case "std.as":
		return evalAsCall(node, ex, ectx, rc)
	case "std.prql.version":
		if len(node.children) != 0 {
			return record.Value{}, fmt.Errorf("%w: prql.version takes 0 arguments", ErrInvalidArgument)
		}
		return record.TextValue(PRQLVersion), nil
	case "std.date.now":
		if len(node.children) != 0 {
			return record.Value{}, fmt.Errorf("%w: date.now takes 0 arguments", ErrInvalidArgument)
		}
		if ectx.DisallowVolatile {
			return record.Value{}, fmt.Errorf("%w: date.now is volatile", ErrNonConstant)
		}
		now := ectx.Now
		if !ectx.HasNow && now.IsZero() {
			now = time.Now().UTC()
		}
		return record.TimestampValue(now.Unix(), uint32(now.Nanosecond()))
	case "std.math.pi":
		if len(node.children) != 0 {
			return record.Value{}, fmt.Errorf("%w: math.pi takes 0 arguments", ErrInvalidArgument)
		}
		return record.FloatValue(math.Pi), nil
	case "std.math.abs", "std.math.floor", "std.math.ceil",
		"std.math.round", "std.math.pow", "std.math.log":
		return evalMathSpecialCall(node, ex.Func, ectx, rc)
	case "std.text.length", "std.text.extract", "std.text.replace", "std.text.search":
		return evalTextSpecialCall(node, ex.Func, ectx, rc)
	case "std.date.trunc", "std.date.diff", "std.date.to_text":
		return evalDateCall(node, ex.Func, ectx, rc)
	case "std.json.get":
		return evalJSONGetCall(node, ectx, rc)
	}

	if fn, ok := mathUnaryFuncs[ex.Func]; ok {
		return evalMathUnaryCall(node, ex.Func, fn, ectx, rc)
	}
	if fn, ok := textUnaryFuncs[ex.Func]; ok {
		return evalTextUnaryCall(node, ex.Func, fn, ectx, rc)
	}
	if fn, ok := textPredFuncs[ex.Func]; ok {
		return evalTextPredCall(node, ex.Func, fn, ectx, rc)
	}
	return record.Value{}, fmt.Errorf("%w: scalar function %s", ErrUnimplemented, ex.Func)
}

func evalUnaryCall(node *evalNode, op token.Type, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) != 1 {
		return record.Value{}, fmt.Errorf("%w: unary function expects 1 argument", ErrInvalidArgument)
	}
	v, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	return evalUnaryScalar(op, v)
}

func evalCoalesceCall(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) < 2 {
		return record.Value{}, fmt.Errorf("%w: coalesce requires at least 2 arguments", ErrInvalidArgument)
	}
	for _, ch := range node.children {
		v, err := evalScalarCompiled(ch, ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if !v.IsNull() {
			return v, nil
		}
	}
	return record.NullValue(), nil
}

func evalInCall(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) != 2 {
		return record.Value{}, fmt.Errorf("%w: in expects 2 arguments, got %d", ErrInvalidArgument, len(node.children))
	}
	collNode := node.children[0]
	needle, err := evalScalarCompiled(node.children[1], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if needle.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}

	switch coll := collNode.expr.(type) {
	case *prql.Array:
		if node.inSet != nil {
			return node.inSet.evalScalar(exprEnumID(node.children[1].expr), needle)
		}
		if len(collNode.children) == 0 {
			return record.BoolValue(false), nil
		}
		acc := valcmp.TriFalse
		for _, itemNode := range collNode.children {
			iv, err := evalScalarCompiled(itemNode, ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			opts := compareOptionsForExprs(node.children[1].expr, itemNode.expr)
			eq, err := valcmp.Equal3VLWithOptions(needle, iv, opts)
			if err != nil {
				return record.Value{}, err
			}
			acc = acc.Or(eq)
			if acc == valcmp.TriTrue {
				return record.BoolValue(true), nil
			}
		}
		return triBoolToValue(acc), nil
	case *prql.Range:
		_ = coll
		acc := valcmp.TriTrue
		if collNode.children[0] != nil {
			sv, err := evalScalarCompiled(collNode.children[0], ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			opts := compareOptionsForExprs(node.children[1].expr, collNode.children[0].expr)
			tri, cmpRes, err := valcmp.Compare3VLWithOptions(needle, sv, opts)
			if err != nil {
				return record.Value{}, err
			}
			var cond valcmp.TriBool
			if tri == valcmp.TriUnknown {
				cond = valcmp.TriUnknown
			} else if cmpRes >= 0 {
				cond = valcmp.TriTrue
			} else {
				cond = valcmp.TriFalse
			}
			acc = acc.And(cond)
			if acc == valcmp.TriFalse {
				return record.BoolValue(false), nil
			}
		}
		if collNode.children[1] != nil {
			ev, err := evalScalarCompiled(collNode.children[1], ectx, rc)
			if err != nil {
				return record.Value{}, err
			}
			opts := compareOptionsForExprs(node.children[1].expr, collNode.children[1].expr)
			tri, cmpRes, err := valcmp.Compare3VLWithOptions(needle, ev, opts)
			if err != nil {
				return record.Value{}, err
			}
			var cond valcmp.TriBool
			if tri == valcmp.TriUnknown {
				cond = valcmp.TriUnknown
			} else if cmpRes <= 0 {
				cond = valcmp.TriTrue
			} else {
				cond = valcmp.TriFalse
			}
			acc = acc.And(cond)
		}
		if collNode.children[0] == nil && collNode.children[1] == nil && needle.IsNull() {
			return record.NullValue(), nil
		}
		return triBoolToValue(acc), nil
	default:
		return record.Value{}, fmt.Errorf(
			"%w: `in` collection must be array or range, got %T",
			record.ErrTypeMismatch,
			collNode.expr,
		)
	}
}

func evalAsCall(node *evalNode, ex *prql.Call, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	target, ok := resolveAsTargetType(ex)
	if !ok {
		return record.Value{}, fmt.Errorf("%w: invalid target type for `as`", ErrInvalidArgument)
	}
	var valNode *evalNode
	switch len(node.children) {
	case 1:
		valNode = node.children[0]
	case 2:
		valNode = node.children[1]
	default:
		return record.Value{}, fmt.Errorf(
			"%w: `as` expects 1 or 2 arguments, got %d",
			ErrInvalidArgument,
			len(node.children),
		)
	}
	v, err := evalScalarCompiled(valNode, ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	return castValue(v, target)
}

func evalMathUnaryCall(
	node *evalNode,
	fnName string,
	fn func(float64) float64,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if len(node.children) != 1 {
		return record.Value{}, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	v, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if v.IsNull() {
		return record.NullValue(), nil
	}
	_, f, _, err := asNumeric(v)
	if err != nil {
		return record.Value{}, err
	}
	return record.FloatValue(fn(f)), nil
}

func evalMathSpecialCall(node *evalNode, fnName string, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	switch fnName {
	case "std.math.abs":
		if len(node.children) != 1 {
			return record.Value{}, fmt.Errorf("%w: math.abs expects 1 argument", ErrInvalidArgument)
		}
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil || v.IsNull() {
			return v, err
		}
		switch v.Type() {
		case record.TypeInt:
			x := v.Int64()
			if x == math.MinInt64 {
				return record.Value{}, ErrOverflow
			}
			if x < 0 {
				x = -x
			}
			return record.IntValue(x), nil
		case record.TypeFloat:
			return record.FloatValue(math.Abs(v.Float64())), nil
		default:
			return record.Value{}, fmt.Errorf(
				"%w: math.abs requires numeric operand, got %s",
				record.ErrTypeMismatch,
				v.Type(),
			)
		}
	case "std.math.floor", "std.math.ceil":
		if len(node.children) != 1 {
			return record.Value{}, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
		}
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil || v.IsNull() {
			return v, err
		}
		switch v.Type() {
		case record.TypeInt:
			return v, nil
		case record.TypeFloat:
			f := math.Floor(v.Float64())
			if fnName == "std.math.ceil" {
				f = math.Ceil(v.Float64())
			}
			i, err := floatToInt64Checked(f)
			if err != nil {
				return record.Value{}, err
			}
			return record.IntValue(i), nil
		default:
			return record.Value{}, fmt.Errorf(
				"%w: %s requires numeric operand, got %s",
				record.ErrTypeMismatch,
				fnName,
				v.Type(),
			)
		}
	case "std.math.round":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: math.round expects 2 arguments", ErrInvalidArgument)
		}
		dVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		xVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if dVal.IsNull() || xVal.IsNull() {
			return record.NullValue(), nil
		}
		if dVal.Type() != record.TypeInt {
			return record.Value{}, fmt.Errorf(
				"%w: math.round digits must be int, got %s",
				record.ErrTypeMismatch,
				dVal.Type(),
			)
		}
		_, xf, _, err := asNumeric(xVal)
		if err != nil {
			return record.Value{}, err
		}
		return record.FloatValue(mathRound(dVal.Int64(), xf)), nil
	case "std.math.pow", "std.math.log":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: %s expects 2 arguments", ErrInvalidArgument, fnName)
		}
		aVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		bVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if aVal.IsNull() || bVal.IsNull() {
			return record.NullValue(), nil
		}
		_, af, _, err := asNumeric(aVal)
		if err != nil {
			return record.Value{}, err
		}
		_, bf, _, err := asNumeric(bVal)
		if err != nil {
			return record.Value{}, err
		}
		if fnName == "std.math.pow" {
			return record.FloatValue(math.Pow(bf, af)), nil
		}
		denom := math.Log(af)
		if denom == 0 {
			return record.Value{}, ErrDivisionByZero
		}
		return record.FloatValue(math.Log(bf) / denom), nil
	default:
		return record.Value{}, fmt.Errorf("%w: %s", ErrUnimplemented, fnName)
	}
}

func evalTextUnaryCall(
	node *evalNode,
	fnName string,
	fn func(string) string,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if len(node.children) != 1 {
		return record.Value{}, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	v, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if v.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if v.IsNull() {
		return v, nil
	}
	if v.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: %s requires text, got %s", record.ErrTypeMismatch, fnName, v.Type())
	}
	s := v.Text()
	if !utf8.ValidString(s) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.TextValue(fn(s)), nil
}

func evalTextPredCall(
	node *evalNode,
	fnName string,
	fn func(s, sub string) bool,
	ectx *EvalContext,
	rc *regexCache,
) (record.Value, error) {
	if len(node.children) != 2 {
		return record.Value{}, fmt.Errorf("%w: %s expects 2 arguments", ErrInvalidArgument, fnName)
	}
	subVal, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	strVal, err := evalScalarCompiled(node.children[1], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if subVal.IsToast() || strVal.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if subVal.IsNull() || strVal.IsNull() {
		return record.NullValue(), nil
	}
	if subVal.Type() != record.TypeText || strVal.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: %s requires text arguments", record.ErrTypeMismatch, fnName)
	}
	if !utf8.ValidString(subVal.Text()) || !utf8.ValidString(strVal.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return record.BoolValue(fn(strVal.Text(), subVal.Text())), nil
}

func evalTextSpecialCall(node *evalNode, fnName string, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	switch fnName {
	case "std.text.length":
		if len(node.children) != 1 {
			return record.Value{}, fmt.Errorf("%w: text.length expects 1 argument", ErrInvalidArgument)
		}
		v, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if v.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if v.IsNull() {
			return v, nil
		}
		if v.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf("%w: text.length requires text, got %s", record.ErrTypeMismatch, v.Type())
		}
		if !utf8.ValidString(v.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.IntValue(int64(utf8.RuneCountInString(v.Text()))), nil
	case "std.text.extract":
		if len(node.children) != 3 {
			return record.Value{}, fmt.Errorf("%w: text.extract expects 3 arguments", ErrInvalidArgument)
		}
		offVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		lenVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		sVal, err := evalScalarCompiled(node.children[2], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if offVal.IsToast() || lenVal.IsToast() || sVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if offVal.IsNull() || lenVal.IsNull() || sVal.IsNull() {
			return record.NullValue(), nil
		}
		if offVal.Type() != record.TypeInt || lenVal.Type() != record.TypeInt || sVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf("%w: text.extract requires (int, int, text)", record.ErrTypeMismatch)
		}
		if !utf8.ValidString(sVal.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		out, err := textExtract(offVal.Int64(), lenVal.Int64(), sVal.Text())
		if err != nil {
			return record.Value{}, err
		}
		return record.TextValue(out), nil
	case "std.text.replace":
		if len(node.children) != 3 {
			return record.Value{}, fmt.Errorf("%w: text.replace expects 3 arguments", ErrInvalidArgument)
		}
		beforeVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		afterVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		sVal, err := evalScalarCompiled(node.children[2], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if beforeVal.IsToast() || afterVal.IsToast() || sVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if beforeVal.IsNull() || afterVal.IsNull() || sVal.IsNull() {
			return record.NullValue(), nil
		}
		if beforeVal.Type() != record.TypeText || afterVal.Type() != record.TypeText || sVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf("%w: text.replace requires text arguments", record.ErrTypeMismatch)
		}
		if !utf8.ValidString(beforeVal.Text()) || !utf8.ValidString(afterVal.Text()) || !utf8.ValidString(sVal.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		return record.TextValue(strings.ReplaceAll(sVal.Text(), beforeVal.Text(), afterVal.Text())), nil
	case "std.text.search":
		return record.Value{}, fmt.Errorf(
			"%w: text.search is only valid inside a full-text `search` transform",
			ErrUnimplemented,
		)
	default:
		return record.Value{}, fmt.Errorf("%w: %s", ErrUnimplemented, fnName)
	}
}

func evalDateCall(node *evalNode, fnName string, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	switch fnName {
	case "std.date.trunc":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: date.trunc expects 2 arguments", ErrInvalidArgument)
		}
		uVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		tVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if uVal.IsToast() || tVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if uVal.IsNull() || tVal.IsNull() {
			return record.NullValue(), nil
		}
		if uVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: date.trunc unit must be text, got %s",
				record.ErrTypeMismatch,
				uVal.Type(),
			)
		}
		return dateTrunc(uVal.Text(), tVal)
	case "std.date.diff":
		if len(node.children) != 3 {
			return record.Value{}, fmt.Errorf("%w: date.diff expects 3 arguments", ErrInvalidArgument)
		}
		uVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		sVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		eVal, err := evalScalarCompiled(node.children[2], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if uVal.IsToast() || sVal.IsToast() || eVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if uVal.IsNull() || sVal.IsNull() || eVal.IsNull() {
			return record.NullValue(), nil
		}
		if uVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: date.diff unit must be text, got %s",
				record.ErrTypeMismatch,
				uVal.Type(),
			)
		}
		return dateDiff(uVal.Text(), sVal, eVal)
	case "std.date.to_text":
		if len(node.children) != 2 {
			return record.Value{}, fmt.Errorf("%w: date.to_text expects 2 arguments", ErrInvalidArgument)
		}
		fVal, err := evalScalarCompiled(node.children[0], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		tVal, err := evalScalarCompiled(node.children[1], ectx, rc)
		if err != nil {
			return record.Value{}, err
		}
		if fVal.IsToast() || tVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if fVal.IsNull() || tVal.IsNull() {
			return record.NullValue(), nil
		}
		if fVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: date.to_text format must be text, got %s",
				record.ErrTypeMismatch,
				fVal.Type(),
			)
		}
		return dateToText(fVal.Text(), tVal)
	default:
		return record.Value{}, fmt.Errorf("%w: %s", ErrUnimplemented, fnName)
	}
}

func evalJSONGetCall(node *evalNode, ectx *EvalContext, rc *regexCache) (record.Value, error) {
	if len(node.children) != 2 {
		return record.Value{}, fmt.Errorf("%w: json.get expects 2 arguments", ErrInvalidArgument)
	}
	pVal, err := evalScalarCompiled(node.children[0], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if vec, physRow, ok := directJSONChunkCol(node.children[1], ectx); ok {
		if pVal.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
		}
		if pVal.IsNull() || vec.IsNull(physRow) {
			return record.NullValue(), nil
		}
		if pVal.Type() != record.TypeText {
			return record.Value{}, fmt.Errorf(
				"%w: json.get path must be text, got %s",
				record.ErrTypeMismatch,
				pVal.Type(),
			)
		}
		if !utf8.ValidString(pVal.Text()) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		var rawElem []byte
		var gerr error
		if node.hasJSONPath {
			if node.jsonPathErr != nil {
				return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, node.jsonPathErr)
			}
			rawElem, gerr = jsonb.GetCompiledPath(vec.BytesAt(physRow), node.jsonPath)
		} else {
			rawElem, gerr = jsonb.GetPath(vec.BytesAt(physRow), pVal.Text())
		}
		if gerr != nil {
			return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, gerr)
		}
		if len(rawElem) == 0 {
			return record.NullValue(), nil
		}
		return jsonbElemToValue(rawElem)
	}

	dVal, err := evalScalarCompiled(node.children[1], ectx, rc)
	if err != nil {
		return record.Value{}, err
	}
	if pVal.IsToast() || dVal.IsToast() {
		return record.Value{}, fmt.Errorf("%w: TOAST value must be detoasted", record.ErrInvalidArgument)
	}
	if pVal.IsNull() || dVal.IsNull() {
		return record.NullValue(), nil
	}
	if pVal.Type() != record.TypeText {
		return record.Value{}, fmt.Errorf("%w: json.get path must be text, got %s", record.ErrTypeMismatch, pVal.Type())
	}
	if !utf8.ValidString(pVal.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	if node.hasJSONPath {
		return jsonGetCompiled(node.jsonPath, node.jsonPathErr, dVal)
	}
	return jsonGet(pVal.Text(), dVal)
}

func directJSONChunkCol(docNode *evalNode, ectx *EvalContext) (*Vector, int, bool) {
	if ectx == nil {
		return nil, 0, false
	}
	crv, ok := ectx.Row.(chunkRowView)
	if !ok {
		return nil, 0, false
	}
	docCol, ok := docNode.expr.(*prql.ColumnRef)
	if !ok || len(docCol.Path) != 0 || docCol.Index < 0 || docCol.Index >= len(crv.chunk.Cols) {
		return nil, 0, false
	}
	vec := crv.chunk.Cols[docCol.Index]
	if vec.Type() != record.TypeJSON {
		return nil, 0, false
	}
	return vec, crv.physRow, true
}

// ---------------------------------------------------------------------------
// Vectorized batch evaluation
// ---------------------------------------------------------------------------

type chunkRowView struct {
	chunk   *Chunk
	physRow int
}

func (r chunkRowView) NumCols() int { return len(r.chunk.Cols) }

func (r chunkRowView) Col(idx int) (record.Value, error) {
	if idx < 0 || idx >= len(r.chunk.Cols) {
		return record.Value{}, ErrRowOutOfBounds
	}
	return r.chunk.Cols[idx].GetValue(r.physRow), nil
}

func logicalCount(chunk *Chunk, sel []uint32) int {
	if sel != nil {
		return len(sel)
	}
	return chunk.Len
}

func physAt(sel []uint32, i int) int {
	if sel != nil {
		return int(sel[i])
	}
	return i
}

func newSafeVector(colType ColumnType, capRows int, mem *MemoryAccount) (*Vector, error) {
	ct := colType
	if !isStorableColumnType(ct) {
		ct = ColumnType{Type: record.TypeBool, Nullable: true}
	}
	return NewVectorWithMemory(ct, capRows, mem)
}

func evalBatchNode(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	n := logicalCount(chunk, sel)
	if n == 0 {
		return newSafeVector(node.outType, 0, mem)
	}
	if node.hasConst {
		return fillConstantVector(node.constVal, node.outType, n, mem)
	}

	switch ex := node.expr.(type) {
	case *prql.ColumnRef:
		return evalColumnRefBatch(ex.Index, ex.Path, chunk, sel, mem, ectx.Schema)
	case *prql.ExcludedRef:
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	case *prql.Param:
		val, err := coerceParamValue(ex, ectx.Params)
		if err != nil {
			return nil, err
		}
		return fillConstantVector(val, node.outType, n, mem)
	case *prql.RowRef:
		return evalRowRefBatch(ex, chunk, sel, mem)
	case *prql.Tuple:
		return evalTupleBatch(ctx, node, chunk, sel, mem, ectx, rc)
	case *prql.Unary:
		return evalUnaryBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *prql.IsNull:
		return evalIsNullBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *prql.Binary:
		return evalBinaryBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *prql.Case:
		return evalCaseBatch(ctx, node, chunk, sel, mem, ectx, rc)
	case *prql.FString:
		return evalFStringBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	case *prql.Call:
		return evalCallBatch(ctx, node, ex, chunk, sel, mem, ectx, rc)
	default:
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	}
}

func fillConstantVector(val record.Value, hint ColumnType, n int, mem *MemoryAccount) (*Vector, error) {
	ct := hint
	if !val.IsNull() {
		ct = columnTypeFromValue(val)
	}
	vec, err := newSafeVector(ct, n, mem)
	if err != nil {
		return nil, err
	}
	for range n {
		if err := vec.AppendValue(val); err != nil {
			vec.Close()
			return nil, err
		}
	}
	return vec, nil
}

func columnTypeFromValue(v record.Value) ColumnType {
	if v.IsNull() {
		return ColumnType{Type: record.TypeBool, Nullable: true}
	}
	if v.Type() == record.TypeStruct {
		fields := v.StructFields()
		sf := make([]ColumnType, len(fields))
		for i, f := range fields {
			sf[i] = columnTypeFromValue(f)
		}
		return ColumnType{Type: record.TypeStruct, Nullable: true, StructFields: sf}
	}
	return ColumnType{Type: v.Type(), Nullable: true}
}

func evalColumnRefBatch(
	colIdx int,
	path []int,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	schema []prql.Column,
) (*Vector, error) {
	if colIdx < 0 || colIdx >= len(chunk.Cols) {
		return nil, ErrRowOutOfBounds
	}
	src := chunk.Cols[colIdx]
	var colMeta *prql.Column
	if colIdx < len(schema) {
		colMeta = &schema[colIdx]
	}

	var parents []*Vector
	for _, fid := range path {
		if src.Type() != record.TypeStruct {
			return nil, fmt.Errorf("%w: field access requires struct, got %s", record.ErrTypeMismatch, src.Type())
		}
		parents = append(parents, src)
		childIdx := resolveStructFieldIdx(fid, len(src.children), colMeta)
		if childIdx < 0 || childIdx >= len(src.children) {
			return nil, fmt.Errorf("%w: struct field ID %d out of bounds", ErrInvalidArgument, fid)
		}
		src = src.Child(childIdx)
		if colMeta != nil && childIdx < len(colMeta.Fields) {
			colMeta = &colMeta.Fields[childIdx]
		} else {
			colMeta = nil
		}
	}

	n := logicalCount(chunk, sel)
	out, err := NewVectorWithMemory(src.ColumnType(), n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		phys := physAt(sel, i)
		parentNull := false
		for _, p := range parents {
			if p.IsNull(phys) {
				parentNull = true
				break
			}
		}
		if parentNull {
			err = out.AppendNull()
		} else {
			err = src.CopyRowTo(phys, out)
		}
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalRowRefBatch(ex *prql.RowRef, chunk *Chunk, sel []uint32, mem *MemoryAccount) (*Vector, error) {
	nCols := len(ex.Names)
	if ex.Offset < 0 || ex.Offset+nCols > len(chunk.Cols) || nCols == 0 {
		return nil, ErrRowOutOfBounds
	}
	fields := make([]ColumnType, nCols)
	for i := range nCols {
		fields[i] = chunk.Cols[ex.Offset+i].ColumnType()
	}
	n := logicalCount(chunk, sel)
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeStruct, StructFields: fields}, n, mem)
	if err != nil {
		return nil, err
	}
	rowBuf := make([]record.Value, nCols)
	for i := range n {
		phys := physAt(sel, i)
		for j := range nCols {
			rowBuf[j] = chunk.Cols[ex.Offset+j].GetValue(phys)
		}
		if err := out.AppendValue(record.StructValue(rowBuf)); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalTupleBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) == 0 {
		return nil, fmt.Errorf("%w: empty tuple has no struct fields", ErrInvalidArgument)
	}
	n := logicalCount(chunk, sel)
	childVecs := make([]*Vector, len(node.children))
	fieldTypes := make([]ColumnType, len(node.children))
	defer func() {
		for _, cv := range childVecs {
			cv.Close()
		}
	}()
	for i, ch := range node.children {
		cv, err := evalBatchNode(ctx, ch, chunk, sel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		childVecs[i] = cv
		fieldTypes[i] = cv.ColumnType()
	}
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeStruct, StructFields: fieldTypes}, n, mem)
	if err != nil {
		return nil, err
	}
	rowVals := make([]record.Value, len(childVecs))
	for i := range n {
		for j, cv := range childVecs {
			rowVals[j] = cv.GetValue(i)
		}
		if err := out.AppendValue(record.StructValue(rowVals)); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalUnaryBatch(
	ctx context.Context,
	node *evalNode,
	ex *prql.Unary,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	sub, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer sub.Close()
	n := sub.Len()
	if ex.Op == token.TokenPlus {
		if sub.Type() != record.TypeInt && sub.Type() != record.TypeFloat && !allNullVector(sub) {
			return nil, fmt.Errorf("%w: unary '+' requires numeric operand, got %s", record.ErrTypeMismatch, sub.Type())
		}
		out, err := NewVectorWithMemory(sub.ColumnType(), n, mem)
		if err != nil {
			return nil, err
		}
		for i := range n {
			if err := sub.CopyRowTo(i, out); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	if ex.Op == token.TokenNot && sub.Type() == record.TypeBool {
		out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		bools := sub.Bools()
		for i := range n {
			if sub.IsNull(i) {
				err = out.AppendNull()
			} else {
				err = out.AppendValue(record.BoolValue(!bools[i]))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	if ex.Op == token.TokenMinus && sub.Type() == record.TypeInt {
		out, err := NewVectorWithMemory(ColumnType{Type: record.TypeInt, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		ints := sub.Ints()
		for i := range n {
			if sub.IsNull(i) {
				err = out.AppendNull()
			} else {
				neg, nerr := negInt64(ints[i])
				if nerr != nil {
					out.Close()
					return nil, nerr
				}
				err = out.AppendValue(record.IntValue(neg))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	outType := sub.ColumnType()
	if ex.Op == token.TokenNot {
		outType = ColumnType{Type: record.TypeBool, Nullable: true}
	}
	out, err := newSafeVector(outType, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		val, err := evalUnaryScalar(ex.Op, sub.GetValue(i))
		if err != nil {
			out.Close()
			return nil, err
		}
		if err := out.AppendValue(val); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalIsNullBatch(
	ctx context.Context,
	node *evalNode,
	ex *prql.IsNull,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	sub, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer sub.Close()
	n := sub.Len()
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool}, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		v := sub.IsNull(i)
		if ex.Not {
			v = !v
		}
		if err := out.AppendValue(record.BoolValue(v)); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalBinaryBatch(
	ctx context.Context,
	node *evalNode,
	ex *prql.Binary,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	switch ex.Op {
	case token.TokenAnd:
		return evalLogicalAndBatch(ctx, node.children[0], node.children[1], chunk, sel, mem, ectx, rc)
	case token.TokenOr:
		return evalLogicalOrBatch(ctx, node.children[0], node.children[1], chunk, sel, mem, ectx, rc)
	case token.TokenCoalesce:
		return evalCoalesceBatch(ctx, node.children[0], node.children[1], chunk, sel, mem, ectx, rc)
	}

	// Dynamic JSON/TypeUnknown children may produce heterogeneous types per row.
	if node.children[0].outType.Type == record.TypeNull || node.children[1].outType.Type == record.TypeNull {
		if vec, handled, err := tryEvalJSONGetCompareBatch(ctx, node, ex, chunk, sel, mem, ectx); handled {
			return vec, err
		}
		if vec, handled, err := tryEvalColScalarBinaryBatch(ctx, node, ex.Op, chunk, sel, mem, ectx); handled {
			return vec, err
		}
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	}

	if vec, handled, err := tryEvalColScalarBinaryBatch(ctx, node, ex.Op, chunk, sel, mem, ectx); handled {
		return vec, err
	}

	lv, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer lv.Close()
	rv, err := evalBatchNode(ctx, node.children[1], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer rv.Close()

	n := lv.Len()
	switch ex.Op {
	case token.TokenPlus, token.TokenMinus, token.TokenStar,
		token.TokenSlash, token.TokenIntDiv, token.TokenPercent, token.TokenPow:
		return evalArithBatchVectors(ex.Op, lv, rv, n, mem)
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		opts := compareOptionsForExprs(ex.Left, ex.Right)
		return evalCompareBatchVectors(ex.Op, lv, rv, n, opts, isDynamicComparePair(ex.Left, ex.Right), mem)
	case token.TokenTilde, token.TokenRegex:
		return evalMatchBatchVectors(ex.Op, lv, rv, n, node.hasPattern, node.re, node.reErr, mem, rc)
	default:
		return nil, fmt.Errorf("%w: unsupported binary operator %s", ErrUnimplemented, ex.Op)
	}
}

func evalLogicalAndBatch(
	ctx context.Context,
	left, right *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	lv, err := evalBatchNode(ctx, left, chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer lv.Close()
	n := lv.Len()
	if lv.Type() != record.TypeBool && !allNullVector(lv) {
		return nil, fmt.Errorf("%w: '&&' requires bool, got %s", record.ErrTypeMismatch, lv.Type())
	}
	lBools := lv.Bools()

	needRightSel := make([]uint32, 0, n)
	needRightIdx := make([]int, 0, n)
	for i := range n {
		if lv.IsNull(i) || lBools[i] {
			needRightSel = append(needRightSel, uint32(physAt(sel, i)))
			needRightIdx = append(needRightIdx, i)
		}
	}

	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	if len(needRightSel) == 0 {
		for range n {
			if err := out.AppendValue(record.BoolValue(false)); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	rv, err := evalBatchNode(ctx, right, chunk, needRightSel, mem, ectx, rc)
	if err != nil {
		out.Close()
		return nil, err
	}
	defer rv.Close()
	if rv.Type() != record.TypeBool && !allNullVector(rv) {
		out.Close()
		return nil, fmt.Errorf("%w: '&&' requires bool, got %s", record.ErrTypeMismatch, rv.Type())
	}
	rBools := rv.Bools()

	rCursor := 0
	for i := range n {
		var res record.Value
		if rCursor < len(needRightIdx) && needRightIdx[rCursor] == i {
			rNull := rv.IsNull(rCursor)
			lNull := lv.IsNull(i)
			if !rNull && !rBools[rCursor] {
				res = record.BoolValue(false)
			} else if lNull || rNull {
				res = record.NullValue()
			} else {
				res = record.BoolValue(true)
			}
			rCursor++
		} else {
			res = record.BoolValue(false)
		}
		if err := out.AppendValue(res); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalLogicalOrBatch(
	ctx context.Context,
	left, right *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	lv, err := evalBatchNode(ctx, left, chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer lv.Close()
	n := lv.Len()
	if lv.Type() != record.TypeBool && !allNullVector(lv) {
		return nil, fmt.Errorf("%w: '||' requires bool, got %s", record.ErrTypeMismatch, lv.Type())
	}
	lBools := lv.Bools()

	needRightSel := make([]uint32, 0, n)
	needRightIdx := make([]int, 0, n)
	for i := range n {
		if lv.IsNull(i) || !lBools[i] {
			needRightSel = append(needRightSel, uint32(physAt(sel, i)))
			needRightIdx = append(needRightIdx, i)
		}
	}

	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	if len(needRightSel) == 0 {
		for range n {
			if err := out.AppendValue(record.BoolValue(true)); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	rv, err := evalBatchNode(ctx, right, chunk, needRightSel, mem, ectx, rc)
	if err != nil {
		out.Close()
		return nil, err
	}
	defer rv.Close()
	if rv.Type() != record.TypeBool && !allNullVector(rv) {
		out.Close()
		return nil, fmt.Errorf("%w: '||' requires bool, got %s", record.ErrTypeMismatch, rv.Type())
	}
	rBools := rv.Bools()

	rCursor := 0
	for i := range n {
		var res record.Value
		if rCursor < len(needRightIdx) && needRightIdx[rCursor] == i {
			rNull := rv.IsNull(rCursor)
			lNull := lv.IsNull(i)
			if !rNull && rBools[rCursor] {
				res = record.BoolValue(true)
			} else if lNull || rNull {
				res = record.NullValue()
			} else {
				res = record.BoolValue(false)
			}
			rCursor++
		} else {
			res = record.BoolValue(true)
		}
		if err := out.AppendValue(res); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCoalesceBatch(
	ctx context.Context,
	left, right *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if left.hasConst && left.constVal.IsNull() {
		return evalBatchNode(ctx, right, chunk, sel, mem, ectx, rc)
	}
	lv, err := evalBatchNode(ctx, left, chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	n := lv.Len()
	needRightSel := make([]uint32, 0)
	needRightIdx := make([]int, 0)
	for i := range n {
		if lv.IsNull(i) {
			needRightSel = append(needRightSel, uint32(physAt(sel, i)))
			needRightIdx = append(needRightIdx, i)
		}
	}
	if len(needRightSel) == 0 {
		return lv, nil
	}
	defer lv.Close()

	rv, err := evalBatchNode(ctx, right, chunk, needRightSel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer rv.Close()

	vals := make([]record.Value, n)
	rCursor := 0
	for i := range n {
		if rCursor < len(needRightIdx) && needRightIdx[rCursor] == i {
			vals[i] = rv.GetValue(rCursor)
			rCursor++
		} else {
			vals[i] = lv.GetValue(i)
		}
	}
	leftHint := left.outType
	if leftHint.Type == record.TypeNull {
		leftHint = rv.ColumnType()
	} else {
		leftHint = combineColumnTypes(lv.ColumnType(), rv.ColumnType())
	}
	return buildVectorFromValues(vals, leftHint, mem)
}

func evalArithBatchVectors(
	op token.Type,
	lv, rv *Vector,
	n int,
	mem *MemoryAccount,
) (*Vector, error) {
	if lv.Type() == record.TypeInt && rv.Type() == record.TypeInt &&
		op != token.TokenSlash && op != token.TokenPow {
		out, err := NewVectorWithMemory(ColumnType{Type: record.TypeInt, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		li, ri := lv.Ints(), rv.Ints()
		for i := range n {
			if lv.IsNull(i) || rv.IsNull(i) {
				err = out.AppendNull()
			} else {
				var res int64
				switch op {
				case token.TokenPlus:
					res, err = addInt64(li[i], ri[i])
				case token.TokenMinus:
					res, err = subInt64(li[i], ri[i])
				case token.TokenStar:
					res, err = mulInt64(li[i], ri[i])
				case token.TokenIntDiv:
					res, err = divInt64(li[i], ri[i])
				case token.TokenPercent:
					res, err = modInt64(li[i], ri[i])
				}
				if err != nil {
					out.Close()
					return nil, err
				}
				err = out.AppendValue(record.IntValue(res))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}
	if lv.Type() == record.TypeFloat && rv.Type() == record.TypeFloat && op != token.TokenIntDiv {
		out, err := NewVectorWithMemory(ColumnType{Type: record.TypeFloat, Nullable: true}, n, mem)
		if err != nil {
			return nil, err
		}
		lf, rf := lv.Floats(), rv.Floats()
		for i := range n {
			if lv.IsNull(i) || rv.IsNull(i) {
				err = out.AppendNull()
			} else {
				var res float64
				switch op {
				case token.TokenPlus:
					res = lf[i] + rf[i]
				case token.TokenMinus:
					res = lf[i] - rf[i]
				case token.TokenStar:
					res = lf[i] * rf[i]
				case token.TokenSlash:
					if rf[i] == 0 {
						out.Close()
						return nil, ErrDivisionByZero
					}
					res = lf[i] / rf[i]
				case token.TokenPercent:
					if rf[i] == 0 {
						out.Close()
						return nil, ErrDivisionByZero
					}
					res = math.Mod(lf[i], rf[i])
				case token.TokenPow:
					res = math.Pow(lf[i], rf[i])
				default:
					out.Close()
					return nil, fmt.Errorf("%w: unsupported arithmetic operator %s", ErrUnimplemented, op)
				}
				err = out.AppendValue(record.FloatValue(res))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	outType := combineColumnTypes(lv.ColumnType(), rv.ColumnType())
	switch op {
	case token.TokenSlash, token.TokenPow:
		outType = ColumnType{Type: record.TypeFloat, Nullable: true}
	case token.TokenIntDiv:
		outType = ColumnType{Type: record.TypeInt, Nullable: true}
	}
	out, err := newSafeVector(outType, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		val, aerr := evalArithBinary(op, lv.GetValue(i), rv.GetValue(i))
		if aerr != nil {
			out.Close()
			return nil, aerr
		}
		if err := out.AppendValue(val); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCompareBatchVectors(
	op token.Type,
	lv, rv *Vector,
	n int,
	opts valcmp.CompareOptions,
	dynamicCompare bool,
	mem *MemoryAccount,
) (*Vector, error) {
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	lt, rt := lv.Type(), rv.Type()
	enumMatch := lt == record.TypeEnum && rt == record.TypeEnum &&
		(opts.LeftEnumID == 0 || opts.RightEnumID == 0 || opts.LeftEnumID == opts.RightEnumID)
	if lt == rt && (lt != record.TypeEnum || enumMatch) {
		switch lt {
		case record.TypeInt, record.TypeDate, record.TypeTime, record.TypeEnum:
			li, ri := lv.Ints(), rv.Ints()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					err = out.AppendValue(record.BoolValue(cmpOrdered(op, li[i], ri[i])))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeFloat:
			lf, rf := lv.Floats(), rv.Floats()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					c := valcmp.CompareFloat64(lf[i], rf[i])
					err = out.AppendValue(record.BoolValue(cmpResultToBool(op, c)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeBool:
			lb, rb := lv.Bools(), rv.Bools()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					err = out.AppendValue(record.BoolValue(cmpBool(op, lb[i], rb[i])))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeTimestamp:
			ls, ln := lv.Ints(), lv.Nanos()
			rs, rn := rv.Ints(), rv.Nanos()
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					c := cmp.Or(cmp.Compare(ls[i], rs[i]), cmp.Compare(ln[i], rn[i]))
					err = out.AppendValue(record.BoolValue(cmpResultToBool(op, c)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		case record.TypeText, record.TypeBlob:
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					err = out.AppendValue(record.BoolValue(cmpBytes(op, lv.BytesAt(i), rv.BytesAt(i))))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
	}
	for i := range n {
		val, cerr := evalCompareBinary(op, lv.GetValue(i), rv.GetValue(i), opts, dynamicCompare)
		if cerr != nil {
			out.Close()
			return nil, cerr
		}
		if err := out.AppendValue(val); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func cmpBool(op token.Type, a, b bool) bool {
	var c int
	if a != b {
		if a {
			c = 1
		} else {
			c = -1
		}
	}
	return cmpResultToBool(op, c)
}

func cmpBytes(op token.Type, a, b []byte) bool {
	switch op {
	case token.TokenEq:
		return bytes.Equal(a, b)
	case token.TokenNeq:
		return !bytes.Equal(a, b)
	default:
		return cmpResultToBool(op, bytes.Compare(a, b))
	}
}

func cmpResultToBool(op token.Type, c int) bool {
	switch op {
	case token.TokenEq:
		return c == 0
	case token.TokenNeq:
		return c != 0
	case token.TokenLt:
		return c < 0
	case token.TokenLte:
		return c <= 0
	case token.TokenGt:
		return c > 0
	case token.TokenGte:
		return c >= 0
	default:
		return false
	}
}

func cmpOrdered[T ~int64](op token.Type, a, b T) bool {
	switch op {
	case token.TokenEq:
		return a == b
	case token.TokenNeq:
		return a != b
	case token.TokenLt:
		return a < b
	case token.TokenLte:
		return a <= b
	case token.TokenGt:
		return a > b
	case token.TokenGte:
		return a >= b
	default:
		return false
	}
}

func evalMatchBatchVectors(
	op token.Type,
	lv, rv *Vector,
	n int,
	hasPattern bool,
	re *regexp.Regexp,
	reErr error,
	mem *MemoryAccount,
	rc *regexCache,
) (*Vector, error) {
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	if lv.Type() == record.TypeText && rv.Type() == record.TypeText {
		if op == token.TokenTilde {
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					lb, rb := lv.BytesAt(i), rv.BytesAt(i)
					if !utf8.Valid(lb) || !utf8.Valid(rb) {
						out.Close()
						return nil, record.ErrInvalidUTF8
					}
					err = out.AppendValue(record.BoolValue(bytes.Contains(lb, rb)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
		if op == token.TokenRegex && hasPattern && reErr == nil {
			for i := range n {
				if lv.IsNull(i) || rv.IsNull(i) {
					err = out.AppendNull()
				} else {
					lb := lv.BytesAt(i)
					if !utf8.Valid(lb) {
						out.Close()
						return nil, record.ErrInvalidUTF8
					}
					err = out.AppendValue(record.BoolValue(re.Match(lb)))
				}
				if err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
	}
	for i := range n {
		var val record.Value
		if op == token.TokenRegex && hasPattern {
			val, err = evalCompiledRegex(lv.GetValue(i), rv.GetValue(i), re, reErr)
		} else {
			val, err = evalMatchBinary(op, lv.GetValue(i), rv.GetValue(i), rc)
		}
		if err != nil {
			out.Close()
			return nil, err
		}
		if err := out.AppendValue(val); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCaseBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	results := make([]record.Value, n)
	remSel := make([]uint32, n)
	remIdx := make([]int, n)
	for i := range n {
		remSel[i] = uint32(physAt(sel, i))
		remIdx[i] = i
	}
	var matchSel, nextSel []uint32
	var matchIdx, nextIdx []int

	for _, br := range node.branches {
		if len(remSel) == 0 {
			break
		}
		if br.cond.hasConst && !br.cond.constVal.IsToast() {
			if !br.cond.constVal.IsNull() && br.cond.constVal.Type() != record.TypeBool {
				return nil, fmt.Errorf(
					"%w: case condition must be bool, got %s",
					record.ErrTypeMismatch,
					br.cond.constVal.Type(),
				)
			}
			if br.cond.constVal.IsNull() || !br.cond.constVal.Bool() {
				continue
			}
			if br.val.hasConst && !br.val.constVal.IsToast() {
				cvVal := br.val.constVal
				for _, outPos := range remIdx {
					results[outPos] = cvVal
				}
			} else {
				vv, err := evalBatchNode(ctx, br.val, chunk, remSel, mem, ectx, rc)
				if err != nil {
					return nil, err
				}
				for j, outPos := range remIdx {
					results[outPos] = vv.GetValue(j)
				}
				vv.Close()
			}
			remIdx = remIdx[:0]
			break
		}

		cv, err := evalBatchNode(ctx, br.cond, chunk, remSel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		if cv.Type() != record.TypeBool && !allNullVector(cv) {
			cv.Close()
			return nil, fmt.Errorf("%w: case condition must be bool, got %s", record.ErrTypeMismatch, cv.Type())
		}
		cBools := cv.Bools()
		if cap(nextSel) < len(remSel) {
			nextSel = make([]uint32, 0, len(remSel))
			nextIdx = make([]int, 0, len(remSel))
		} else {
			nextSel = nextSel[:0]
			nextIdx = nextIdx[:0]
		}
		constValBranch := br.val.hasConst && !br.val.constVal.IsToast()
		var cvVal record.Value
		if constValBranch {
			cvVal = br.val.constVal
			for i := range remSel {
				if !cv.IsNull(i) && cBools[i] {
					results[remIdx[i]] = cvVal
				} else {
					nextSel = append(nextSel, remSel[i])
					nextIdx = append(nextIdx, remIdx[i])
				}
			}
			cv.Close()
		} else {
			if cap(matchSel) < len(remSel) {
				matchSel = make([]uint32, 0, len(remSel))
				matchIdx = make([]int, 0, len(remSel))
			} else {
				matchSel = matchSel[:0]
				matchIdx = matchIdx[:0]
			}
			for i := range remSel {
				if !cv.IsNull(i) && cBools[i] {
					matchSel = append(matchSel, remSel[i])
					matchIdx = append(matchIdx, remIdx[i])
				} else {
					nextSel = append(nextSel, remSel[i])
					nextIdx = append(nextIdx, remIdx[i])
				}
			}
			cv.Close()
			if len(matchSel) > 0 {
				vv, err := evalBatchNode(ctx, br.val, chunk, matchSel, mem, ectx, rc)
				if err != nil {
					return nil, err
				}
				for j, outPos := range matchIdx {
					results[outPos] = vv.GetValue(j)
				}
				vv.Close()
			}
		}
		remSel, nextSel = nextSel, remSel
		remIdx, nextIdx = nextIdx, remIdx
	}

	for _, outPos := range remIdx {
		results[outPos] = record.NullValue()
	}
	return buildVectorFromValues(results, node.outType, mem)
}

func evalFStringBatch(
	ctx context.Context,
	node *evalNode,
	ex *prql.FString,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	partVecs := make([]*Vector, len(ex.Parts))
	defer func() {
		for _, pv := range partVecs {
			pv.Close()
		}
	}()
	for i, part := range ex.Parts {
		if part.Expr == nil {
			continue
		}
		pv, err := evalBatchNode(ctx, node.children[i], chunk, sel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		partVecs[i] = pv
	}

	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeText, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for rowIdx := range n {
		if ctx != nil && rowIdx&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, err
			}
		}
		b.Reset()
		isNull := false
		for i, part := range ex.Parts {
			if part.Expr == nil {
				b.WriteString(part.Text)
				continue
			}
			pv := partVecs[i]
			if pv.IsNull(rowIdx) {
				isNull = true
				break
			}
			s, err := formatValueText(pv.GetValue(rowIdx))
			if err != nil {
				out.Close()
				return nil, err
			}
			b.WriteString(s)
		}
		if isNull {
			err = out.AppendNull()
		} else {
			str := b.String()
			if !utf8.ValidString(str) {
				out.Close()
				return nil, record.ErrInvalidUTF8
			}
			err = out.AppendValue(record.TextValue(str))
		}
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCallBatch(
	ctx context.Context,
	node *evalNode,
	ex *prql.Call,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if op, ok := stdBinaryOps[ex.Func]; ok {
		if len(node.children) != 2 {
			return nil, fmt.Errorf(
				"%w: %s expects 2 arguments, got %d",
				ErrInvalidArgument,
				ex.Func,
				len(node.children),
			)
		}
		synth := &prql.Binary{
			Op:    op,
			Left:  ex.Args[0].Value,
			Right: ex.Args[1].Value,
			Type:  ex.Type,
		}
		synthNode := &evalNode{
			expr:       synth,
			outType:    node.outType,
			children:   node.children,
			hasPattern: node.hasPattern,
			re:         node.re,
			reErr:      node.reErr,
		}
		return evalBinaryBatch(ctx, synthNode, synth, chunk, sel, mem, ectx, rc)
	}
	if ex.Func == "std.neg" || ex.Func == "std.not" {
		if len(node.children) != 1 {
			return nil, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, ex.Func)
		}
		op := token.TokenMinus
		if ex.Func == "std.not" {
			op = token.TokenNot
		}
		synth := &prql.Unary{Op: op, Expr: ex.Args[0].Value, Type: ex.Type}
		return evalUnaryBatch(
			ctx,
			&evalNode{expr: synth, outType: node.outType, children: node.children},
			synth,
			chunk,
			sel,
			mem,
			ectx,
			rc,
		)
	}
	if ex.Func == "std.coalesce" {
		return evalCoalesceCallBatch(ctx, node, chunk, sel, mem, ectx, rc)
	}
	if ex.Func == "std.date.now" {
		val, err := evalCallScalar(node, ex, ectx, rc)
		if err != nil {
			return nil, err
		}
		return fillConstantVector(val, ColumnType{Type: record.TypeTimestamp}, logicalCount(chunk, sel), mem)
	}
	if ex.Func == "std.math.pi" {
		if len(node.children) != 0 {
			return nil, fmt.Errorf("%w: math.pi takes 0 arguments", ErrInvalidArgument)
		}
		return fillConstantVector(
			record.FloatValue(math.Pi),
			ColumnType{Type: record.TypeFloat},
			logicalCount(chunk, sel),
			mem,
		)
	}
	if ex.Func == "std.prql.version" {
		if len(node.children) != 0 {
			return nil, fmt.Errorf("%w: prql.version takes 0 arguments", ErrInvalidArgument)
		}
		return fillConstantVector(
			record.TextValue(PRQLVersion),
			ColumnType{Type: record.TypeText},
			logicalCount(chunk, sel),
			mem,
		)
	}
	if fn, ok := mathUnaryFuncs[ex.Func]; ok {
		return evalMathUnaryBatch(ctx, node, ex.Func, fn, chunk, sel, mem, ectx, rc)
	}
	if fn, ok := textUnaryFuncs[ex.Func]; ok {
		return evalTextUnaryBatch(ctx, node, ex.Func, fn, chunk, sel, mem, ectx, rc)
	}
	if _, ok := textPredFuncs[ex.Func]; ok && len(node.children) == 2 {
		if vec, handled, err := evalTextPredBatch(ctx, node, ex.Func, chunk, sel, mem, ectx, rc); handled {
			return vec, err
		}
	}
	if ex.Func == "std.in" && node.inSet != nil && len(node.children) == 2 {
		return evalInCallBatch(ctx, node, chunk, sel, mem, ectx, rc)
	}
	if docVec, cp, ok := compiledJSONGetCol(node, chunk); ok {
		return evalJSONGetBatch(ctx, node, docVec, cp, chunk, sel, mem, ectx, rc)
	}
	return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
}

func directColVector(n *evalNode, chunk *Chunk) (*Vector, int, bool) {
	ref, ok := n.expr.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 || ref.Index < 0 || ref.Index >= len(chunk.Cols) {
		return nil, 0, false
	}
	return chunk.Cols[ref.Index], exprEnumID(ref), true
}

func resolveConstOrParam(n *evalNode, ectx *EvalContext) (record.Value, int, bool) {
	if n.hasConst {
		return n.constVal, exprEnumID(n.expr), true
	}
	if p, ok := n.expr.(*prql.Param); ok && ectx != nil {
		v, err := coerceParamValue(p, ectx.Params)
		if err != nil {
			return record.Value{}, 0, false
		}
		return v, exprEnumID(n.expr), true
	}
	return record.Value{}, 0, false
}

func textPredMatchBytes(fnName string, hay, needle []byte) bool {
	switch fnName {
	case "std.text.contains":
		return bytes.Contains(hay, needle)
	case "std.text.starts_with":
		return bytes.HasPrefix(hay, needle)
	case "std.text.ends_with":
		return bytes.HasSuffix(hay, needle)
	default:
		return false
	}
}

func compareBytesToString(b []byte, s string) int {
	n := min(len(b), len(s))
	for i := range n {
		if b[i] != s[i] {
			if b[i] < s[i] {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(b), len(s))
}

func matchColVecScalarRow(
	colVec *Vector,
	phys int,
	op token.Type,
	rhs record.Value,
) (bool, bool) {
	if colVec.IsNull(phys) || rhs.IsNull() {
		return false, false
	}
	switch colVec.Type() {
	case record.TypeInt, record.TypeDate, record.TypeTime:
		var rv int64
		switch colVec.Type() {
		case record.TypeInt:
			rv = rhs.Int64()
		case record.TypeDate:
			rv = int64(rhs.DateDays())
		case record.TypeTime:
			rv = rhs.TimeNanos()
		}
		return cmpOrdered(op, colVec.Ints()[phys], rv), true
	case record.TypeEnum:
		return cmpOrdered(op, colVec.Ints()[phys], int64(rhs.Enum())), true
	case record.TypeFloat:
		c := valcmp.CompareFloat64(colVec.Floats()[phys], rhs.Float64())
		return cmpResultToBool(op, c), true
	case record.TypeBool:
		return cmpBool(op, colVec.Bools()[phys], rhs.Bool()), true
	case record.TypeTimestamp:
		rs, rn := rhs.Timestamp()
		c := cmp.Or(cmp.Compare(colVec.Ints()[phys], rs), cmp.Compare(colVec.Nanos()[phys], rn))
		return cmpResultToBool(op, c), true
	case record.TypeText:
		b := colVec.BytesAt(phys)
		s := rhs.Text()
		switch op {
		case token.TokenEq:
			return string(b) == s, true
		case token.TokenNeq:
			return string(b) != s, true
		default:
			return cmpResultToBool(op, compareBytesToString(b, s)), true
		}
	case record.TypeBlob:
		return cmpBytes(op, colVec.BytesAt(phys), rhs.Bytes()), true
	default:
		return false, false
	}
}

func isScalarComparableForFastPath(colVec *Vector, colEnumID int, rhs record.Value, rhsEnumID int) bool {
	ct := colVec.Type()
	switch ct {
	case record.TypeInt, record.TypeFloat, record.TypeText, record.TypeBlob,
		record.TypeDate, record.TypeTime, record.TypeTimestamp, record.TypeBool:
		return rhs.IsNull() || (!rhs.IsToast() && rhs.Type() == ct)
	case record.TypeEnum:
		if rhs.IsNull() {
			return true
		}
		if rhs.IsToast() || rhs.Type() != record.TypeEnum {
			return false
		}
		return colEnumID == 0 || rhsEnumID == 0 || colEnumID == rhsEnumID
	default:
		return false
	}
}

func extractDirectColScalarCompare(
	node *evalNode,
	op token.Type,
	chunk *Chunk,
	ectx *EvalContext,
) (*Vector, token.Type, record.Value, bool) {
	if len(node.children) != 2 {
		return nil, 0, record.Value{}, false
	}
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		if colVec, colEnumID, ok := directColVector(node.children[0], chunk); ok {
			if rhs, rhsEnumID, rok := resolveConstOrParam(node.children[1], ectx); rok {
				if isScalarComparableForFastPath(colVec, colEnumID, rhs, rhsEnumID) {
					return colVec, op, rhs, true
				}
			}
		}
		if colVec, colEnumID, ok := directColVector(node.children[1], chunk); ok {
			if rhs, rhsEnumID, rok := resolveConstOrParam(node.children[0], ectx); rok {
				if isScalarComparableForFastPath(colVec, colEnumID, rhs, rhsEnumID) {
					return colVec, flipCompareToken(op), rhs, true
				}
			}
		}
	}
	return nil, 0, record.Value{}, false
}

func tryEvalColScalarBinaryBatch(
	ctx context.Context,
	node *evalNode,
	op token.Type,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
) (*Vector, bool, error) {
	colVec, normOp, rhs, ok := extractDirectColScalarCompare(node, op, chunk, ectx)
	if !ok {
		return nil, false, nil
	}
	n := logicalCount(chunk, sel)
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, true, err
	}
	if rhs.IsNull() {
		for i := range n {
			if ctx != nil && i&63 == 0 {
				if err := ctx.Err(); err != nil {
					out.Close()
					return nil, true, err
				}
			}
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, true, err
			}
		}
		return out, true, nil
	}
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		matched, valid := matchColVecScalarRow(colVec, phys, normOp, rhs)
		var aerr error
		if !valid {
			aerr = out.AppendNull()
		} else {
			aerr = out.AppendValue(record.BoolValue(matched))
		}
		if aerr != nil {
			out.Close()
			return nil, true, aerr
		}
	}
	return out, true, nil
}

func evalTextPredBatch(
	ctx context.Context,
	node *evalNode,
	fnName string,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, bool, error) {
	n := logicalCount(chunk, sel)
	if colVec, _, ok := directColVector(node.children[1], chunk); ok && colVec.Type() == record.TypeText {
		if subVal, _, rok := resolveConstOrParam(node.children[0], ectx); rok &&
			!subVal.IsToast() && !subVal.IsNull() &&
			subVal.Type() == record.TypeText && utf8.ValidString(subVal.Text()) {
			out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
			if err != nil {
				return nil, true, err
			}
			needleStr := subVal.Text()
			var stackBuf [64]byte
			var needleBytes []byte
			if len(needleStr) <= len(stackBuf) {
				needleBytes = stackBuf[:copy(stackBuf[:], needleStr)]
			} else {
				needleBytes = []byte(needleStr)
			}
			for i := range n {
				if ctx != nil && i&63 == 0 {
					if err := ctx.Err(); err != nil {
						out.Close()
						return nil, true, err
					}
				}
				phys := physAt(sel, i)
				if colVec.IsNull(phys) {
					if err := out.AppendNull(); err != nil {
						out.Close()
						return nil, true, err
					}
					continue
				}
				hb := colVec.BytesAt(phys)
				if !utf8.Valid(hb) {
					out.Close()
					return nil, true, record.ErrInvalidUTF8
				}
				if err := out.AppendValue(record.BoolValue(textPredMatchBytes(fnName, hb, needleBytes))); err != nil {
					out.Close()
					return nil, true, err
				}
			}
			return out, true, nil
		}
	}

	lv, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, true, err
	}
	defer lv.Close()
	rv, err := evalBatchNode(ctx, node.children[1], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, true, err
	}
	defer rv.Close()

	if lv.Type() != record.TypeText || rv.Type() != record.TypeText {
		return nil, false, nil
	}
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, true, err
	}
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, true, err
			}
		}
		if lv.IsNull(i) || rv.IsNull(i) {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, true, err
			}
			continue
		}
		lb, rb := lv.BytesAt(i), rv.BytesAt(i)
		if !utf8.Valid(lb) || !utf8.Valid(rb) {
			out.Close()
			return nil, true, record.ErrInvalidUTF8
		}
		if err := out.AppendValue(record.BoolValue(textPredMatchBytes(fnName, rb, lb))); err != nil {
			out.Close()
			return nil, true, err
		}
	}
	return out, true, nil
}

func isFusibleFilterNode(node *evalNode, chunk *Chunk, ectx *EvalContext) bool {
	if node == nil {
		return false
	}
	if node.hasConst {
		return !node.constVal.IsToast() && (node.constVal.IsNull() || node.constVal.Type() == record.TypeBool)
	}
	switch ex := node.expr.(type) {
	case *prql.IsNull:
		_, _, ok := directColVector(node.children[0], chunk)
		return ok
	case *prql.Binary:
		if ex.Op == token.TokenAnd {
			return len(node.children) == 2 &&
				isFusibleFilterNode(node.children[0], chunk, ectx) &&
				isFusibleFilterNode(node.children[1], chunk, ectx) &&
				(!fusibleFilterCanError(node.children[1]) || isNonNullFilterNode(node.children[0]))
		}
		if ex.Op == token.TokenTilde && len(node.children) == 2 {
			colVec, _, ok := directColVector(node.children[0], chunk)
			if !ok || colVec.Type() != record.TypeText {
				return false
			}
			subVal, _, rok := resolveConstOrParam(node.children[1], ectx)
			return rok && !subVal.IsToast() && !subVal.IsNull() &&
				subVal.Type() == record.TypeText && utf8.ValidString(subVal.Text())
		}
		_, _, _, ok := extractDirectColScalarCompare(node, ex.Op, chunk, ectx)
		return ok
	case *prql.Call:
		if ex.Func == "std.and" && len(node.children) == 2 {
			return isFusibleFilterNode(node.children[0], chunk, ectx) &&
				isFusibleFilterNode(node.children[1], chunk, ectx) &&
				(!fusibleFilterCanError(node.children[1]) || isNonNullFilterNode(node.children[0]))
		}
		if op, ok := stdBinaryOps[ex.Func]; ok && len(node.children) == 2 {
			_, _, _, cmpOK := extractDirectColScalarCompare(node, op, chunk, ectx)
			return cmpOK
		}
		if _, ok := textPredFuncs[ex.Func]; ok && len(node.children) == 2 {
			colVec, _, cok := directColVector(node.children[1], chunk)
			if !cok || colVec.Type() != record.TypeText {
				return false
			}
			subVal, _, rok := resolveConstOrParam(node.children[0], ectx)
			return rok && !subVal.IsToast() && !subVal.IsNull() &&
				subVal.Type() == record.TypeText && utf8.ValidString(subVal.Text())
		}
		if ex.Func == "std.in" && node.inSet != nil && len(node.children) == 2 {
			colVec, enumID, ok := directColVector(node.children[1], chunk)
			if !ok {
				return false
			}
			set := node.inSet
			if set.kind == inSetEmpty || set.kind == inSetAllNull {
				return true
			}
			return set.checkCompatibleType(colVec.Type(), enumID) == nil
		}
	}
	return false
}

func fusibleFilterCanError(node *evalNode) bool {
	if node == nil || node.hasConst {
		return false
	}
	switch ex := node.expr.(type) {
	case *prql.Binary:
		if ex.Op == token.TokenAnd && len(node.children) == 2 {
			return fusibleFilterCanError(node.children[0]) || fusibleFilterCanError(node.children[1])
		}
		return ex.Op == token.TokenTilde
	case *prql.Call:
		if ex.Func == "std.and" && len(node.children) == 2 {
			return fusibleFilterCanError(node.children[0]) || fusibleFilterCanError(node.children[1])
		}
		_, ok := textPredFuncs[ex.Func]
		return ok
	}
	return false
}

func isNonNullFilterNode(node *evalNode) bool {
	if node == nil {
		return false
	}
	if node.hasConst {
		return !node.constVal.IsToast() && !node.constVal.IsNull() && node.constVal.Type() == record.TypeBool
	}
	switch ex := node.expr.(type) {
	case *prql.IsNull:
		return true
	case *prql.Binary:
		return ex.Op == token.TokenAnd && len(node.children) == 2 &&
			isNonNullFilterNode(node.children[0]) && isNonNullFilterNode(node.children[1])
	case *prql.Call:
		return ex.Func == "std.and" && len(node.children) == 2 &&
			isNonNullFilterNode(node.children[0]) && isNonNullFilterNode(node.children[1])
	}
	return false
}

func tryEvalFilterNode(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
	ectx *EvalContext,
) ([]uint32, bool, error) {
	if !isFusibleFilterNode(node, chunk, ectx) {
		return nil, false, nil
	}
	n := logicalCount(chunk, sel)
	out := dstSel[:0]

	if node.hasConst {
		if node.constVal.IsNull() || !node.constVal.Bool() {
			return out, true, nil
		}
		for i := range n {
			out = append(out, uint32(physAt(sel, i)))
		}
		return out, true, nil
	}

	switch ex := node.expr.(type) {
	case *prql.IsNull:
		colVec, _, _ := directColVector(node.children[0], chunk)
		for i := range n {
			if ctx != nil && i&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
			}
			phys := physAt(sel, i)
			v := colVec.IsNull(phys)
			if ex.Not {
				v = !v
			}
			if v {
				out = append(out, uint32(phys))
			}
		}
		return out, true, nil
	case *prql.Binary:
		if ex.Op == token.TokenAnd {
			leftOut, _, err := tryEvalFilterNode(ctx, node.children[0], chunk, sel, out, ectx)
			if err != nil {
				return nil, true, err
			}
			if len(leftOut) == 0 {
				return leftOut, true, nil
			}
			return tryEvalFilterNode(ctx, node.children[1], chunk, leftOut, leftOut[:0], ectx)
		}
		if ex.Op == token.TokenTilde {
			colVec, _, _ := directColVector(node.children[0], chunk)
			subVal, _, _ := resolveConstOrParam(node.children[1], ectx)
			return filterTextBytesPred(ctx, colVec, chunk, sel, out, "std.text.contains", subVal.Text())
		}
		return filterColScalarCompare(ctx, node, ex.Op, chunk, sel, out, ectx)
	case *prql.Call:
		if ex.Func == "std.and" {
			leftOut, _, err := tryEvalFilterNode(ctx, node.children[0], chunk, sel, out, ectx)
			if err != nil {
				return nil, true, err
			}
			if len(leftOut) == 0 {
				return leftOut, true, nil
			}
			return tryEvalFilterNode(ctx, node.children[1], chunk, leftOut, leftOut[:0], ectx)
		}
		if op, ok := stdBinaryOps[ex.Func]; ok {
			return filterColScalarCompare(ctx, node, op, chunk, sel, out, ectx)
		}
		if _, ok := textPredFuncs[ex.Func]; ok {
			colVec, _, _ := directColVector(node.children[1], chunk)
			subVal, _, _ := resolveConstOrParam(node.children[0], ectx)
			return filterTextBytesPred(ctx, colVec, chunk, sel, out, ex.Func, subVal.Text())
		}
		if ex.Func == "std.in" {
			return filterCompiledInSet(ctx, node.inSet, node.children[1], chunk, sel, out)
		}
	}
	return nil, false, nil
}

func filterColScalarCompare(
	ctx context.Context,
	node *evalNode,
	op token.Type,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
	ectx *EvalContext,
) ([]uint32, bool, error) {
	colVec, normOp, rhs, ok := extractDirectColScalarCompare(node, op, chunk, ectx)
	if !ok {
		return nil, false, nil
	}
	out := dstSel[:0]
	if rhs.IsNull() {
		return out, true, nil
	}
	n := logicalCount(chunk, sel)
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		if matched, valid := matchColVecScalarRow(colVec, phys, normOp, rhs); valid && matched {
			out = append(out, uint32(phys))
		}
	}
	return out, true, nil
}

func filterTextBytesPred(
	ctx context.Context,
	colVec *Vector,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
	fnName string,
	needleStr string,
) ([]uint32, bool, error) {
	var stackBuf [64]byte
	var needleBytes []byte
	if len(needleStr) <= len(stackBuf) {
		needleBytes = stackBuf[:copy(stackBuf[:], needleStr)]
	} else {
		needleBytes = []byte(needleStr)
	}
	out := dstSel[:0]
	n := logicalCount(chunk, sel)
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		if colVec.IsNull(phys) {
			continue
		}
		hb := colVec.BytesAt(phys)
		if !utf8.Valid(hb) {
			return nil, true, record.ErrInvalidUTF8
		}
		if textPredMatchBytes(fnName, hb, needleBytes) {
			out = append(out, uint32(phys))
		}
	}
	return out, true, nil
}

func filterCompiledInSet(
	ctx context.Context,
	set *compiledInSet,
	needleNode *evalNode,
	chunk *Chunk,
	sel []uint32,
	dstSel []uint32,
) ([]uint32, bool, error) {
	colVec, _, _ := directColVector(needleNode, chunk)
	out := dstSel[:0]
	if set.kind == inSetEmpty || set.kind == inSetAllNull {
		return out, true, nil
	}
	n := logicalCount(chunk, sel)
	nt := colVec.Type()
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		if colVec.IsNull(phys) {
			continue
		}
		var hit bool
		switch set.kind {
		case inSetBool:
			if colVec.bools[phys] {
				hit = set.hasTrue
			} else {
				hit = set.hasFalse
			}
		case inSetNumeric:
			if nt == record.TypeInt {
				_, hit = set.intSet[colVec.ints[phys]]
			} else {
				hit = set.containsFloat(colVec.floats[phys])
			}
		case inSetText, inSetBlob:
			_, hit = set.textSet[string(colVec.BytesAt(phys))]
		case inSetDate:
			_, hit = set.dateSet[int32(colVec.ints[phys])]
		case inSetTime:
			_, hit = set.intSet[colVec.ints[phys]]
		case inSetTimestamp:
			_, hit = set.tsSet[tsKey{sec: colVec.ints[phys], nsec: colVec.nanos[phys]}]
		case inSetUUID:
			var u [16]byte
			start := phys * 16
			copy(u[:], colVec.data[start:start+16])
			_, hit = set.uuidSet[u]
		case inSetEnum:
			_, hit = set.enumSet[int16(colVec.ints[phys])]
		}
		if hit {
			out = append(out, uint32(phys))
		}
	}
	return out, true, nil
}

func compiledJSONGetCol(node *evalNode, chunk *Chunk) (*Vector, jsonb.CompiledPath, bool) {
	ex, ok := node.expr.(*prql.Call)
	if !ok || ex.Func != "std.json.get" || len(node.children) != 2 || !node.hasJSONPath || node.jsonPathErr != nil {
		return nil, jsonb.CompiledPath{}, false
	}
	docCol, ok := node.children[1].expr.(*prql.ColumnRef)
	if !ok || len(docCol.Path) != 0 || docCol.Index < 0 || docCol.Index >= len(chunk.Cols) {
		return nil, jsonb.CompiledPath{}, false
	}
	docVec := chunk.Cols[docCol.Index]
	if docVec.Type() != record.TypeJSON {
		return nil, jsonb.CompiledPath{}, false
	}
	return docVec, node.jsonPath, true
}

func allocTypedNullableVector(typ record.Type, capRows, nullPrefix int, mem *MemoryAccount) (*Vector, error) {
	out, err := NewVectorWithMemory(ColumnType{Type: typ, Nullable: true}, capRows, mem)
	if err != nil {
		return nil, err
	}
	for range nullPrefix {
		if err := out.AppendNull(); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func widenIntVectorToFloat(src *Vector, capRows int, mem *MemoryAccount) (*Vector, error) {
	dst, err := NewVectorWithMemory(ColumnType{Type: record.TypeFloat, Nullable: true}, capRows, mem)
	if err != nil {
		return nil, err
	}
	n := src.Len()
	ints := src.Ints()
	for i := range n {
		var aerr error
		if src.IsNull(i) {
			aerr = dst.AppendNull()
		} else {
			aerr = dst.AppendValue(record.FloatValue(float64(ints[i])))
		}
		if aerr != nil {
			dst.Close()
			return nil, aerr
		}
	}
	return dst, nil
}

func evalJSONGetBatch(
	ctx context.Context,
	node *evalNode,
	docVec *Vector,
	cp jsonb.CompiledPath,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	var out *Vector
	outKind := record.TypeNull
	nullPrefix := 0

	appendNull := func() error {
		if out == nil {
			nullPrefix++
			return nil
		}
		return out.AppendNull()
	}

	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, err
			}
		}
		phys := physAt(sel, i)
		if docVec.IsNull(phys) {
			if err := appendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}
		rawElem, err := jsonb.GetCompiledPath(docVec.BytesAt(phys), cp)
		if err != nil {
			out.Close()
			return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		if len(rawElem) == 0 || jsonb.Type(rawElem[0]) == jsonb.TypeNull {
			if err := appendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}

		switch jsonb.Type(rawElem[0]) {
		case jsonb.TypeTrue, jsonb.TypeFalse:
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeBool, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeBool
			} else if outKind != record.TypeBool {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.AppendValue(record.BoolValue(jsonb.Type(rawElem[0]) == jsonb.TypeTrue)); err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeInt64:
			iv, err := decodeJSONBInt64(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeInt, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeInt
			}
			switch outKind {
			case record.TypeInt:
				err = out.AppendValue(record.IntValue(iv))
			case record.TypeFloat:
				err = out.AppendValue(record.FloatValue(float64(iv)))
			default:
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeNumber:
			f, err := decodeJSONBFloat64(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeFloat, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeFloat
			} else if outKind == record.TypeInt {
				widened, werr := widenIntVectorToFloat(out, n, mem)
				out.Close()
				if werr != nil {
					return nil, werr
				}
				out = widened
				outKind = record.TypeFloat
			} else if outKind != record.TypeFloat {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.AppendValue(record.FloatValue(f)); err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeString:
			sBytes, err := decodeJSONBStringBytes(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeText, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeText
			} else if outKind != record.TypeText {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.appendRawVarBytes(sBytes); err != nil {
				out.Close()
				return nil, err
			}
		case jsonb.TypeArray, jsonb.TypeObject:
			jv, err := record.JSONBValue(rawElem)
			if err != nil {
				out.Close()
				return nil, err
			}
			if out == nil {
				out, err = allocTypedNullableVector(record.TypeJSON, n, nullPrefix, mem)
				if err != nil {
					return nil, err
				}
				outKind = record.TypeJSON
			} else if outKind != record.TypeJSON {
				out.Close()
				return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
			}
			if err := out.AppendValue(jv); err != nil {
				out.Close()
				return nil, err
			}
		default:
			out.Close()
			return nil, record.ErrInvalidJSONB
		}
	}

	if out == nil {
		return allocTypedNullableVector(record.TypeBool, n, n, mem)
	}
	return out, nil
}

func tryEvalJSONGetCompareBatch(
	ctx context.Context,
	node *evalNode,
	ex *prql.Binary,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
) (*Vector, bool, error) {
	switch ex.Op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
	default:
		return nil, false, nil
	}

	op := ex.Op
	var docVec *Vector
	var cp jsonb.CompiledPath
	var other *evalNode
	if v, c, ok := compiledJSONGetCol(node.children[0], chunk); ok {
		docVec, cp, other = v, c, node.children[1]
	} else if v, c, ok := compiledJSONGetCol(node.children[1], chunk); ok {
		docVec, cp, other = v, c, node.children[0]
		op = flipCompareToken(op)
	} else {
		return nil, false, nil
	}

	rhsVal, ok := resolveJSONCompareRHS(other, ectx)
	if !ok {
		return nil, false, nil
	}

	if rhsVal.IsToast() {
		return nil, false, nil
	}
	if !rhsVal.IsNull() {
		switch rhsVal.Type() {
		case record.TypeText, record.TypeInt, record.TypeFloat, record.TypeBool:
		default:
			return nil, false, nil
		}
	}

	n := logicalCount(chunk, sel)
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, true, err
	}

	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, true, err
			}
		}
		phys := physAt(sel, i)
		if docVec.IsNull(phys) {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, true, err
			}
			continue
		}
		rawElem, err := jsonb.GetCompiledPath(docVec.BytesAt(phys), cp)
		if err != nil {
			out.Close()
			return nil, true, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		tri, err := compareJSONBElemToScalar(op, rawElem, rhsVal)
		if err != nil {
			out.Close()
			return nil, true, err
		}
		var aerr error
		if tri == valcmp.TriUnknown {
			aerr = out.AppendNull()
		} else {
			aerr = out.AppendValue(record.BoolValue(tri == valcmp.TriTrue))
		}
		if aerr != nil {
			out.Close()
			return nil, true, aerr
		}
	}
	return out, true, nil
}

func resolveJSONCompareRHS(other *evalNode, ectx *EvalContext) (record.Value, bool) {
	if other.hasConst {
		return other.constVal, true
	}
	if p, ok := other.expr.(*prql.Param); ok {
		// Fall back to rowwise evaluation on param error so left-operand errors keep exact precedence.
		v, err := coerceParamValue(p, ectx.Params)
		if err != nil {
			return record.Value{}, false
		}
		return v, true
	}
	return record.Value{}, false
}

func flipCompareToken(op token.Type) token.Type {
	switch op {
	case token.TokenLt:
		return token.TokenGt
	case token.TokenLte:
		return token.TokenGte
	case token.TokenGt:
		return token.TokenLt
	case token.TokenGte:
		return token.TokenLte
	default:
		return op
	}
}

func boolToTriBool(b bool) valcmp.TriBool {
	if b {
		return valcmp.TriTrue
	}
	return valcmp.TriFalse
}

func cmpResultToTriBool(op token.Type, c int) valcmp.TriBool {
	switch op {
	case token.TokenEq:
		return boolToTriBool(c == 0)
	case token.TokenNeq:
		return boolToTriBool(c != 0)
	case token.TokenLt:
		return boolToTriBool(c < 0)
	case token.TokenLte:
		return boolToTriBool(c <= 0)
	case token.TokenGt:
		return boolToTriBool(c > 0)
	case token.TokenGte:
		return boolToTriBool(c >= 0)
	default:
		return valcmp.TriUnknown
	}
}

func dynamicCrossTypeTri(op token.Type) valcmp.TriBool {
	switch op {
	case token.TokenEq:
		return valcmp.TriFalse
	case token.TokenNeq:
		return valcmp.TriTrue
	default:
		return valcmp.TriUnknown
	}
}

func compareJSONBElemToScalar(op token.Type, rawElem []byte, rhs record.Value) (valcmp.TriBool, error) {
	if len(rawElem) == 0 || jsonb.Type(rawElem[0]) == jsonb.TypeNull {
		return valcmp.TriUnknown, nil
	}
	switch jsonb.Type(rawElem[0]) {
	case jsonb.TypeTrue, jsonb.TypeFalse:
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		if rhs.Type() != record.TypeBool {
			return dynamicCrossTypeTri(op), nil
		}
		b := jsonb.Type(rawElem[0]) == jsonb.TypeTrue
		rb := rhs.Bool()
		var c int
		if b != rb {
			if b {
				c = 1
			} else {
				c = -1
			}
		}
		return cmpResultToTriBool(op, c), nil
	case jsonb.TypeInt64:
		iv, err := decodeJSONBInt64(rawElem)
		if err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		switch rhs.Type() {
		case record.TypeInt:
			return cmpResultToTriBool(op, cmp.Compare(iv, rhs.Int64())), nil
		case record.TypeFloat:
			return compareScalarTriViaValcmp(op, record.IntValue(iv), rhs)
		default:
			return dynamicCrossTypeTri(op), nil
		}
	case jsonb.TypeNumber:
		f, err := decodeJSONBFloat64(rawElem)
		if err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		switch rhs.Type() {
		case record.TypeInt, record.TypeFloat:
			return compareScalarTriViaValcmp(op, record.FloatValue(f), rhs)
		default:
			return dynamicCrossTypeTri(op), nil
		}
	case jsonb.TypeString:
		sBytes, err := decodeJSONBStringBytes(rawElem)
		if err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		if rhs.Type() != record.TypeText {
			return dynamicCrossTypeTri(op), nil
		}
		rhsText := rhs.Text()
		switch op {
		case token.TokenEq:
			return boolToTriBool(string(sBytes) == rhsText), nil
		case token.TokenNeq:
			return boolToTriBool(string(sBytes) != rhsText), nil
		default:
			return cmpResultToTriBool(op, strings.Compare(string(sBytes), rhsText)), nil
		}
	case jsonb.TypeArray, jsonb.TypeObject:
		if _, err := record.JSONBValue(rawElem); err != nil {
			return valcmp.TriUnknown, err
		}
		if rhs.IsNull() {
			return valcmp.TriUnknown, nil
		}
		return dynamicCrossTypeTri(op), nil
	default:
		return valcmp.TriUnknown, record.ErrInvalidJSONB
	}
}

func compareScalarTriViaValcmp(op token.Type, lhs, rhs record.Value) (valcmp.TriBool, error) {
	res, err := evalCompareBinary(op, lhs, rhs, valcmp.CompareOptions{}, true)
	if err != nil {
		return valcmp.TriUnknown, err
	}
	if res.IsNull() {
		return valcmp.TriUnknown, nil
	}
	return boolToTriBool(res.Bool()), nil
}

func compileInSet(collNode *evalNode) *compiledInSet {
	if _, ok := collNode.expr.(*prql.Array); !ok {
		return nil
	}
	if len(collNode.children) == 0 {
		return &compiledInSet{kind: inSetEmpty}
	}

	var kind inSetKind
	hasNull := false
	enumID := 0
	hasNonNull := false
	set := &compiledInSet{}

	for _, itemNode := range collNode.children {
		if !itemNode.hasConst || itemNode.constVal.IsToast() {
			return nil
		}
		v := itemNode.constVal
		if v.IsNull() {
			hasNull = true
			continue
		}

		var itemKind inSetKind
		switch v.Type() {
		case record.TypeBool:
			itemKind = inSetBool
		case record.TypeInt, record.TypeFloat:
			itemKind = inSetNumeric
		case record.TypeText:
			itemKind = inSetText
		case record.TypeBlob:
			itemKind = inSetBlob
		case record.TypeDate:
			itemKind = inSetDate
		case record.TypeTime:
			itemKind = inSetTime
		case record.TypeTimestamp:
			itemKind = inSetTimestamp
		case record.TypeUUID:
			itemKind = inSetUUID
		case record.TypeEnum:
			itemKind = inSetEnum
		default:
			return nil
		}

		if !hasNonNull {
			kind = itemKind
			enumID = exprEnumID(itemNode.expr)
			hasNonNull = true
			set.kind = kind
			set.enumID = enumID
		} else {
			if itemKind != kind {
				return nil
			}
			if kind == inSetEnum && exprEnumID(itemNode.expr) != enumID {
				return nil
			}
		}

		switch v.Type() {
		case record.TypeBool:
			if v.Bool() {
				set.hasTrue = true
			} else {
				set.hasFalse = true
			}
		case record.TypeInt:
			if set.intSet == nil {
				set.intSet = make(map[int64]struct{}, len(collNode.children))
			}
			set.intSet[v.Int64()] = struct{}{}
		case record.TypeFloat:
			f := v.Float64()
			if exact, ok := valcmp.FloatAsExactInt64(f); ok {
				if set.intSet == nil {
					set.intSet = make(map[int64]struct{}, len(collNode.children))
				}
				set.intSet[exact] = struct{}{}
			} else {
				if set.floatSet == nil {
					set.floatSet = make(map[uint64]struct{}, len(collNode.children))
				}
				var bits uint64
				if math.IsNaN(f) {
					bits = record.CanonicalNaNBits
				} else {
					bits = math.Float64bits(f)
				}
				set.floatSet[bits] = struct{}{}
			}
		case record.TypeText:
			if set.textSet == nil {
				set.textSet = make(map[string]struct{}, len(collNode.children))
			}
			set.textSet[v.Text()] = struct{}{}
		case record.TypeBlob:
			if set.textSet == nil {
				set.textSet = make(map[string]struct{}, len(collNode.children))
			}
			set.textSet[string(v.Bytes())] = struct{}{}
		case record.TypeDate:
			if set.dateSet == nil {
				set.dateSet = make(map[int32]struct{}, len(collNode.children))
			}
			set.dateSet[v.DateDays()] = struct{}{}
		case record.TypeTime:
			if set.intSet == nil {
				set.intSet = make(map[int64]struct{}, len(collNode.children))
			}
			set.intSet[v.TimeNanos()] = struct{}{}
		case record.TypeTimestamp:
			if set.tsSet == nil {
				set.tsSet = make(map[tsKey]struct{}, len(collNode.children))
			}
			sec, nsec := v.Timestamp()
			set.tsSet[tsKey{sec: sec, nsec: nsec}] = struct{}{}
		case record.TypeUUID:
			if set.uuidSet == nil {
				set.uuidSet = make(map[[16]byte]struct{}, len(collNode.children))
			}
			set.uuidSet[v.UUID()] = struct{}{}
		case record.TypeEnum:
			if set.enumSet == nil {
				set.enumSet = make(map[int16]struct{}, len(collNode.children))
			}
			set.enumSet[v.Enum()] = struct{}{}
		}
	}

	if !hasNonNull {
		return &compiledInSet{kind: inSetAllNull, hasNull: true}
	}
	set.hasNull = hasNull
	return set
}

func (s *compiledInSet) result(hit bool) record.Value {
	if hit {
		return record.BoolValue(true)
	}
	if s.hasNull {
		return record.NullValue()
	}
	return record.BoolValue(false)
}

func (s *compiledInSet) containsFloat(f float64) bool {
	if exact, ok := valcmp.FloatAsExactInt64(f); ok {
		_, hit := s.intSet[exact]
		return hit
	}
	var bits uint64
	if math.IsNaN(f) {
		bits = record.CanonicalNaNBits
	} else {
		bits = math.Float64bits(f)
	}
	_, hit := s.floatSet[bits]
	return hit
}

func (s *compiledInSet) checkCompatibleType(nt record.Type, needleEnumID int) error {
	switch s.kind {
	case inSetEmpty, inSetAllNull:
		return nil
	case inSetBool:
		if nt == record.TypeBool {
			return nil
		}
	case inSetNumeric:
		if nt == record.TypeInt || nt == record.TypeFloat {
			return nil
		}
	case inSetText:
		if nt == record.TypeText {
			return nil
		}
	case inSetBlob:
		if nt == record.TypeBlob {
			return nil
		}
	case inSetDate:
		if nt == record.TypeDate {
			return nil
		}
	case inSetTime:
		if nt == record.TypeTime {
			return nil
		}
	case inSetTimestamp:
		if nt == record.TypeTimestamp {
			return nil
		}
	case inSetUUID:
		if nt == record.TypeUUID {
			return nil
		}
	case inSetEnum:
		if nt == record.TypeEnum {
			if needleEnumID != 0 && s.enumID != 0 && needleEnumID != s.enumID {
				return fmt.Errorf("%w: enum ID %d != %d", record.ErrTypeMismatch, needleEnumID, s.enumID)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: cannot compare %s in std.in", record.ErrTypeMismatch, nt)
}

func (s *compiledInSet) evalScalar(needleEnumID int, needle record.Value) (record.Value, error) {
	if s.kind == inSetEmpty {
		return record.BoolValue(false), nil
	}
	if s.kind == inSetAllNull || needle.IsNull() {
		return record.NullValue(), nil
	}
	if err := s.checkCompatibleType(needle.Type(), needleEnumID); err != nil {
		return record.Value{}, err
	}
	var hit bool
	switch s.kind {
	case inSetBool:
		if needle.Bool() {
			hit = s.hasTrue
		} else {
			hit = s.hasFalse
		}
	case inSetNumeric:
		if needle.Type() == record.TypeInt {
			_, hit = s.intSet[needle.Int64()]
		} else {
			hit = s.containsFloat(needle.Float64())
		}
	case inSetText:
		_, hit = s.textSet[needle.Text()]
	case inSetBlob:
		_, hit = s.textSet[string(needle.Bytes())]
	case inSetDate:
		_, hit = s.dateSet[needle.DateDays()]
	case inSetTime:
		_, hit = s.intSet[needle.TimeNanos()]
	case inSetTimestamp:
		sec, nsec := needle.Timestamp()
		_, hit = s.tsSet[tsKey{sec: sec, nsec: nsec}]
	case inSetUUID:
		_, hit = s.uuidSet[needle.UUID()]
	case inSetEnum:
		_, hit = s.enumSet[needle.Enum()]
	}
	return s.result(hit), nil
}

func evalInCallBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	set := node.inSet
	needleNode := node.children[1]
	n := logicalCount(chunk, sel)
	if n == 0 {
		return NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, 0, mem)
	}

	var nv *Vector
	directCol := false
	if ref, ok := needleNode.expr.(*prql.ColumnRef); ok && len(ref.Path) == 0 {
		if ref.Index < 0 || ref.Index >= len(chunk.Cols) {
			return nil, ErrRowOutOfBounds
		}
		nv = chunk.Cols[ref.Index]
		directCol = true
	} else if needleNode.outType.Type == record.TypeNull {
		return evalBatchRowwise(ctx, node, chunk, sel, mem, ectx, rc)
	} else {
		var err error
		nv, err = evalBatchNode(ctx, needleNode, chunk, sel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		defer nv.Close()
	}

	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeBool, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}

	if set.kind == inSetEmpty {
		for range n {
			if err := out.AppendValue(record.BoolValue(false)); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	if set.kind == inSetAllNull {
		for range n {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	nt := nv.Type()
	needleEnumID := exprEnumID(needleNode.expr)
	if typeErr := set.checkCompatibleType(nt, needleEnumID); typeErr != nil {
		for i := range n {
			rowIdx := i
			if directCol {
				rowIdx = physAt(sel, i)
			}
			if !nv.IsNull(rowIdx) {
				out.Close()
				return nil, typeErr
			}
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				out.Close()
				return nil, err
			}
		}
		rowIdx := i
		if directCol {
			rowIdx = physAt(sel, i)
		}
		if nv.IsNull(rowIdx) {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}
		var hit bool
		switch set.kind {
		case inSetBool:
			if nv.bools[rowIdx] {
				hit = set.hasTrue
			} else {
				hit = set.hasFalse
			}
		case inSetNumeric:
			if nt == record.TypeInt {
				_, hit = set.intSet[nv.ints[rowIdx]]
			} else {
				hit = set.containsFloat(nv.floats[rowIdx])
			}
		case inSetText, inSetBlob:
			_, hit = set.textSet[string(nv.BytesAt(rowIdx))]
		case inSetDate:
			_, hit = set.dateSet[int32(nv.ints[rowIdx])]
		case inSetTime:
			_, hit = set.intSet[nv.ints[rowIdx]]
		case inSetTimestamp:
			_, hit = set.tsSet[tsKey{sec: nv.ints[rowIdx], nsec: nv.nanos[rowIdx]}]
		case inSetUUID:
			var u [16]byte
			start := rowIdx * 16
			copy(u[:], nv.data[start:start+16])
			_, hit = set.uuidSet[u]
		case inSetEnum:
			_, hit = set.enumSet[int16(nv.ints[rowIdx])]
		}
		if hit {
			err = out.AppendValue(record.BoolValue(true))
		} else if set.hasNull {
			err = out.AppendNull()
		} else {
			err = out.AppendValue(record.BoolValue(false))
		}
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalCoalesceCallBatch(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) < 2 {
		return nil, fmt.Errorf("%w: coalesce requires at least 2 arguments", ErrInvalidArgument)
	}
	n := logicalCount(chunk, sel)
	results := make([]record.Value, n)
	remSel := make([]uint32, n)
	remIdx := make([]int, n)
	for i := range n {
		remSel[i] = uint32(physAt(sel, i))
		remIdx[i] = i
	}
	outHint := node.outType
	for _, ch := range node.children {
		if len(remSel) == 0 {
			break
		}
		if ch.hasConst && ch.constVal.IsNull() {
			continue
		}
		cv, err := evalBatchNode(ctx, ch, chunk, remSel, mem, ectx, rc)
		if err != nil {
			return nil, err
		}
		if ch.outType.Type != record.TypeNull {
			outHint = combineColumnTypes(outHint, cv.ColumnType())
		}
		nextSel := make([]uint32, 0)
		nextIdx := make([]int, 0)
		for i := range remSel {
			if cv.IsNull(i) {
				nextSel = append(nextSel, remSel[i])
				nextIdx = append(nextIdx, remIdx[i])
			} else {
				results[remIdx[i]] = cv.GetValue(i)
			}
		}
		cv.Close()
		remSel = nextSel
		remIdx = nextIdx
	}
	for _, pos := range remIdx {
		results[pos] = record.NullValue()
	}
	return buildVectorFromValues(results, outHint, mem)
}

func evalMathUnaryBatch(
	ctx context.Context,
	node *evalNode,
	fnName string,
	fn func(float64) float64,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) != 1 {
		return nil, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	arg, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer arg.Close()
	n := arg.Len()
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeFloat, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	switch arg.Type() {
	case record.TypeFloat:
		flts := arg.Floats()
		for i := range n {
			if arg.IsNull(i) {
				err = out.AppendNull()
			} else {
				err = out.AppendValue(record.FloatValue(fn(flts[i])))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
	case record.TypeInt:
		ints := arg.Ints()
		for i := range n {
			if arg.IsNull(i) {
				err = out.AppendNull()
			} else {
				err = out.AppendValue(record.FloatValue(fn(float64(ints[i]))))
			}
			if err != nil {
				out.Close()
				return nil, err
			}
		}
	default:
		if allNullVector(arg) {
			for range n {
				if err := out.AppendNull(); err != nil {
					out.Close()
					return nil, err
				}
			}
			return out, nil
		}
		out.Close()
		return nil, fmt.Errorf("%w: %s requires numeric operand, got %s", record.ErrTypeMismatch, fnName, arg.Type())
	}
	return out, nil
}

func evalTextUnaryBatch(
	ctx context.Context,
	node *evalNode,
	fnName string,
	fn func(string) string,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	if len(node.children) != 1 {
		return nil, fmt.Errorf("%w: %s expects 1 argument", ErrInvalidArgument, fnName)
	}
	arg, err := evalBatchNode(ctx, node.children[0], chunk, sel, mem, ectx, rc)
	if err != nil {
		return nil, err
	}
	defer arg.Close()
	n := arg.Len()
	if arg.Type() != record.TypeText && !allNullVector(arg) {
		return nil, fmt.Errorf("%w: %s requires text, got %s", record.ErrTypeMismatch, fnName, arg.Type())
	}
	out, err := NewVectorWithMemory(ColumnType{Type: record.TypeText, Nullable: true}, n, mem)
	if err != nil {
		return nil, err
	}
	for i := range n {
		if arg.IsNull(i) {
			err = out.AppendNull()
		} else {
			s := string(arg.BytesAt(i))
			if !utf8.ValidString(s) {
				out.Close()
				return nil, record.ErrInvalidUTF8
			}
			err = out.AppendValue(record.TextValue(fn(s)))
		}
		if err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func evalBatchRowwise(
	ctx context.Context,
	node *evalNode,
	chunk *Chunk,
	sel []uint32,
	mem *MemoryAccount,
	ectx *EvalContext,
	rc *regexCache,
) (*Vector, error) {
	n := logicalCount(chunk, sel)
	vals := make([]record.Value, n)
	rowCtx := *ectx
	for i := range n {
		if ctx != nil && i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		rowCtx.Row = chunkRowView{chunk: chunk, physRow: physAt(sel, i)}
		v, err := evalScalarCompiled(node, &rowCtx, rc)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	return buildVectorFromValues(vals, node.outType, mem)
}

type unifiedTypeNode struct {
	known  bool
	typ    record.Type
	enumID int
	fields []unifiedTypeNode
}

func (u *unifiedTypeNode) mergeValue(v record.Value) (hetero bool) {
	if v.IsNull() {
		return false
	}
	vt := v.Type()
	if vt == record.TypeStruct {
		vFields := v.StructFields()
		if len(vFields) == 0 {
			return true
		}
		if !u.known {
			u.known = true
			u.typ = record.TypeStruct
			u.fields = make([]unifiedTypeNode, len(vFields))
			for i, fv := range vFields {
				if u.fields[i].mergeValue(fv) {
					return true
				}
			}
			return false
		}
		if u.typ != record.TypeStruct || len(u.fields) != len(vFields) {
			return true
		}
		for i, fv := range vFields {
			if u.fields[i].mergeValue(fv) {
				return true
			}
		}
		return false
	}
	if !u.known {
		u.known = true
		u.typ = vt
		return false
	}
	if u.typ == vt {
		return false
	}
	if (u.typ == record.TypeInt && vt == record.TypeFloat) ||
		(u.typ == record.TypeFloat && vt == record.TypeInt) {
		u.typ = record.TypeFloat
		return false
	}
	return true
}

func (u *unifiedTypeNode) toColumnType(hint ColumnType) (ColumnType, bool) {
	if !u.known {
		if isStorableColumnType(hint) {
			hint.Nullable = true
			return hint, true
		}
		return ColumnType{Type: record.TypeBool, Nullable: true}, true
	}
	if u.typ == record.TypeStruct {
		if len(u.fields) == 0 {
			return ColumnType{}, false
		}
		sf := make([]ColumnType, len(u.fields))
		for i := range u.fields {
			var fHint ColumnType
			if i < len(hint.StructFields) {
				fHint = hint.StructFields[i]
			}
			ct, ok := u.fields[i].toColumnType(fHint)
			if !ok {
				return ColumnType{}, false
			}
			sf[i] = ct
		}
		return ColumnType{Type: record.TypeStruct, Nullable: true, StructFields: sf}, true
	}
	enumID := u.enumID
	if enumID == 0 && hint.Type == u.typ {
		enumID = hint.EnumID
	}
	return ColumnType{Type: u.typ, Nullable: true, EnumID: enumID}, true
}

func widenValueToColumnType(v record.Value, target ColumnType) record.Value {
	if v.IsNull() {
		return v
	}
	if target.Type == record.TypeFloat && v.Type() == record.TypeInt {
		return record.FloatValue(float64(v.Int64()))
	}
	if target.Type == record.TypeStruct && v.Type() == record.TypeStruct {
		fields := v.StructFields()
		changed := false
		for i := range fields {
			w := widenValueToColumnType(fields[i], target.StructFields[i])
			if w.Type() != fields[i].Type() {
				changed = true
				fields[i] = w
			}
		}
		if changed {
			return record.StructValue(fields)
		}
	}
	return v
}

func buildVectorFromValues(vals []record.Value, hint ColumnType, mem *MemoryAccount) (*Vector, error) {
	var root unifiedTypeNode
	hetero := slices.ContainsFunc(vals, root.mergeValue)
	var target ColumnType
	if !hetero {
		var ok bool
		target, ok = root.toColumnType(hint)
		if !ok {
			hetero = true
		}
	}
	if hetero {
		out, err := NewVectorWithMemory(ColumnType{Type: record.TypeJSON, Nullable: true}, len(vals), mem)
		if err != nil {
			return nil, err
		}
		for _, v := range vals {
			if v.IsNull() {
				if err := out.AppendNull(); err != nil {
					out.Close()
					return nil, err
				}
				continue
			}
			raw, err := valueToJSONBBytes(v)
			if err != nil {
				out.Close()
				return nil, err
			}
			jv, err := record.JSONBValue(raw)
			if err != nil {
				out.Close()
				return nil, err
			}
			if err := out.AppendValue(jv); err != nil {
				out.Close()
				return nil, err
			}
		}
		return out, nil
	}

	target.Nullable = true
	out, err := NewVectorWithMemory(target, len(vals), mem)
	if err != nil {
		return nil, err
	}
	for _, v := range vals {
		if v.IsNull() {
			if err := out.AppendNull(); err != nil {
				out.Close()
				return nil, err
			}
			continue
		}
		w := widenValueToColumnType(v, target)
		if err := out.AppendValue(w); err != nil {
			out.Close()
			return nil, err
		}
	}
	return out, nil
}

func allNullVector(v *Vector) bool {
	if v == nil || v.Len() == 0 {
		return true
	}
	if v.allValid {
		return false
	}
	for i := range v.Len() {
		if !v.IsNull(i) {
			return false
		}
	}
	return true
}
