package stmt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

type tupleSource interface {
	Next(ctx context.Context) (*exec.Tuple, error)
	Close() error
}

type indexedDMLSource struct {
	view        table.View
	rowIDs      []page.RowID
	stackIDs    [64]page.RowID
	colIdx      int
	isRange     bool
	loVal       any
	hiVal       any
	loIncl      bool
	hiIncl      bool
	project     []bool
	cursor      int
	decodeBuf   []any
	overflowBuf []byte
	tuple       exec.Tuple
}

func (s *indexedDMLSource) matchesKey(val any) bool {
	if val == nil {
		return false
	}
	if !s.isRange {
		return exec.ValuesEqual(val, s.loVal)
	}
	cmpLo := exec.CompareValues(val, s.loVal)
	if s.loIncl {
		if cmpLo < 0 {
			return false
		}
	} else if cmpLo <= 0 {
		return false
	}
	cmpHi := exec.CompareValues(val, s.hiVal)
	if s.hiIncl {
		return cmpHi <= 0
	}
	return cmpHi < 0
}

func (s *indexedDMLSource) Next(ctx context.Context) (*exec.Tuple, error) {
	for s.cursor < len(s.rowIDs) {
		if err := exec.CheckContext(ctx); err != nil {
			return nil, err
		}
		rowID := s.rowIDs[s.cursor]
		s.cursor++
		row, overBuf, err := table.RowAtProjectedIntoBuf(
			s.view, s.decodeBuf, s.overflowBuf, rowID, s.project,
		)
		s.overflowBuf = overBuf
		if err != nil {
			if errors.Is(err, page.ErrSlotDeleted) || errors.Is(err, page.ErrInvalidSlotIndex) {
				continue
			}
			return nil, err
		}
		s.decodeBuf = row
		if s.colIdx >= len(row) || !s.matchesKey(row[s.colIdx]) {
			continue
		}
		s.tuple.RowID = rowID
		s.tuple.Values = row
		return &s.tuple, nil
	}
	return nil, io.EOF
}

func (s *indexedDMLSource) Close() error {
	s.rowIDs = nil
	s.decodeBuf = nil
	s.overflowBuf = nil
	return nil
}

// tryIndexedDMLSource attempts to satisfy a single-filter equality or
// two-sided bounded-range DML pipeline directly via a single-column non-text
// index lookup, bypassing exec.BuildPlan.
func tryIndexedDMLSource(
	ctx context.Context,
	view table.View,
	p *prql.Pipeline,
	params []any,
	buildProject func(keyColIdx, width int) []bool,
) (*indexedDMLSource, bool, error) {
	if err := exec.CheckContext(ctx); err != nil {
		return nil, false, err
	}
	if p == nil || p.Relation != nil || p.Subquery != nil || len(p.Transforms) != 1 {
		return nil, false, nil
	}
	ft, ok := p.Transforms[0].(*prql.Filter)
	if !ok || ft.Predicate == nil {
		return nil, false, nil
	}

	ref, isRange, loOp, loExpr, hiOp, hiExpr, ok := parseIndexedDMLPredicate(ft.Predicate)
	if !ok {
		return nil, false, nil
	}

	metas := view.ColumnMeta()
	if ref.Index < 0 || ref.Index >= len(metas) {
		return nil, false, nil
	}
	cm := metas[ref.Index]
	if !strings.EqualFold(cm.Name, ref.Name) || len(cm.CompositeFields) > 0 || len(cm.EnumValues) > 0 {
		return nil, false, nil
	}

	idxMeta, found := exec.FindMatchingIndex(view, cm.Name)
	if !found || len(idxMeta.Columns) != 1 || idxMeta.IsText {
		return nil, false, nil
	}
	tree := view.IndexTree(idxMeta.Name)
	if tree == nil {
		return nil, false, nil
	}

	rawLo, loOK := evalConstantExpr(loExpr, params)
	if !loOK {
		return nil, false, nil
	}
	var rawHi any
	if isRange {
		var hiOK bool
		rawHi, hiOK = evalConstantExpr(hiExpr, params)
		if !hiOK {
			return nil, false, nil
		}
	}
	if rawLo == nil || (isRange && rawHi == nil) {
		return &indexedDMLSource{view: view, colIdx: ref.Index}, true, nil
	}

	loVal, exactLo := normalizeExactScalarKey(cm.TypeID, rawLo)
	if !exactLo {
		return nil, false, nil
	}
	hiVal := loVal
	if isRange {
		var exactHi bool
		hiVal, exactHi = normalizeExactScalarKey(cm.TypeID, rawHi)
		if !exactHi {
			return nil, false, nil
		}
	}

	var loBuf [64]byte
	loKey, loEnc, loEncOK := encodeIndexKeyConstant(loBuf[:0], cm.KeyMeta(), loVal)
	if !loEncOK || !loEnc {
		return nil, false, nil
	}
	hiKey := loKey
	loIncl, hiIncl := true, true
	if isRange {
		var hiBuf [64]byte
		var hiEnc, hiEncOK bool
		hiKey, hiEnc, hiEncOK = encodeIndexKeyConstant(hiBuf[:0], cm.KeyMeta(), hiVal)
		if !hiEncOK || !hiEnc {
			return nil, false, nil
		}
		loIncl = loOp == token.TokenGte
		hiIncl = hiOp == token.TokenLte
		c := bytes.Compare(loKey, hiKey)
		if c > 0 || (c == 0 && (!loIncl || !hiIncl)) {
			return &indexedDMLSource{view: view, colIdx: ref.Index}, true, nil
		}
	}

	src := &indexedDMLSource{
		view:    view,
		colIdx:  ref.Index,
		isRange: isRange,
		loVal:   loVal,
		hiVal:   hiVal,
		loIncl:  loIncl,
		hiIncl:  hiIncl,
		project: buildProject(ref.Index, len(metas)),
	}
	rowIDs, err := tree.LookupRangeInto(src.stackIDs[:0], loKey, hiKey, loIncl, hiIncl)
	if err != nil {
		return nil, false, err
	}
	if ov, hasOv := view.(table.IndexOverlay); hasOv {
		staged, serr := ov.StagedIndexCandidates(idxMeta.Name, loKey, hiKey, loIncl, hiIncl)
		if serr != nil {
			return nil, false, serr
		}
		if len(staged) > 0 {
			rowIDs = appendUniqueRowIDs(rowIDs, staged)
		}
	}
	src.rowIDs = rowIDs
	return src, true, nil
}

func parseIndexedDMLPredicate(
	pred prql.Expr,
) (
	ref *prql.ColumnRef,
	isRange bool,
	loOp token.Type,
	loExpr prql.Expr,
	hiOp token.Type,
	hiExpr prql.Expr,
	ok bool,
) {
	bin, isBin := pred.(*prql.Binary)
	if !isBin {
		return nil, false, 0, nil, 0, nil, false
	}
	if bin.Op == token.TokenEq {
		r, _, rhs, matched := extractNormalizedColCmp(bin)
		if !matched || exprHasColumnOrRowRef(rhs) {
			return nil, false, 0, nil, 0, nil, false
		}
		return r, false, token.TokenEq, rhs, 0, nil, true
	}
	if bin.Op != token.TokenAnd {
		return nil, false, 0, nil, 0, nil, false
	}
	leftBin, lOK := bin.Left.(*prql.Binary)
	rightBin, rOK := bin.Right.(*prql.Binary)
	if !lOK || !rOK {
		return nil, false, 0, nil, 0, nil, false
	}
	ref1, op1, rhs1, ok1 := extractNormalizedColCmp(leftBin)
	ref2, op2, rhs2, ok2 := extractNormalizedColCmp(rightBin)
	if !ok1 || !ok2 || !strings.EqualFold(ref1.Name, ref2.Name) {
		return nil, false, 0, nil, 0, nil, false
	}
	if exprHasColumnOrRowRef(rhs1) || exprHasColumnOrRowRef(rhs2) {
		return nil, false, 0, nil, 0, nil, false
	}
	isLo1 := op1 == token.TokenGt || op1 == token.TokenGte
	isHi1 := op1 == token.TokenLt || op1 == token.TokenLte
	isLo2 := op2 == token.TokenGt || op2 == token.TokenGte
	isHi2 := op2 == token.TokenLt || op2 == token.TokenLte
	switch {
	case isLo1 && isHi2:
		return ref1, true, op1, rhs1, op2, rhs2, true
	case isHi1 && isLo2:
		return ref1, true, op2, rhs2, op1, rhs1, true
	default:
		return nil, false, 0, nil, 0, nil, false
	}
}

func extractNormalizedColCmp(bin *prql.Binary) (*prql.ColumnRef, token.Type, prql.Expr, bool) {
	if isSimpleColRef(bin.Left) {
		return bin.Left.(*prql.ColumnRef), bin.Op, bin.Right, true
	}
	if isSimpleColRef(bin.Right) {
		ref := bin.Right.(*prql.ColumnRef)
		switch bin.Op {
		case token.TokenEq:
			return ref, token.TokenEq, bin.Left, true
		case token.TokenLt:
			return ref, token.TokenGt, bin.Left, true
		case token.TokenLte:
			return ref, token.TokenGte, bin.Left, true
		case token.TokenGt:
			return ref, token.TokenLt, bin.Left, true
		case token.TokenGte:
			return ref, token.TokenLte, bin.Left, true
		}
	}
	return nil, 0, nil, false
}

func isSimpleColRef(e prql.Expr) bool {
	ref, ok := e.(*prql.ColumnRef)
	return ok && len(ref.Path) == 0
}

func exprHasColumnOrRowRef(e prql.Expr) bool {
	switch ex := e.(type) {
	case nil:
		return false
	case *prql.ColumnRef, *prql.RowRef:
		return true
	case *prql.Unary:
		return exprHasColumnOrRowRef(ex.Expr)
	case *prql.Binary:
		return exprHasColumnOrRowRef(ex.Left) || exprHasColumnOrRowRef(ex.Right)
	case *prql.Call:
		for _, a := range ex.Args {
			if exprHasColumnOrRowRef(a.Value) {
				return true
			}
		}
		return false
	case *prql.Tuple:
		for _, f := range ex.Fields {
			if exprHasColumnOrRowRef(f.Value) {
				return true
			}
		}
		return false
	case *prql.Array:
		return slices.ContainsFunc(ex.Items, exprHasColumnOrRowRef)
	case *prql.Case:
		for _, b := range ex.Branches {
			if exprHasColumnOrRowRef(b.Condition) || exprHasColumnOrRowRef(b.Value) {
				return true
			}
		}
		return false
	case *prql.Literal, *prql.Param:
		return false
	default:
		// Conservatively assume unknown expression nodes may inspect row state.
		return true
	}
}

func markExprColumnRefs(e prql.Expr, project []bool) bool {
	switch ex := e.(type) {
	case nil:
		return true
	case *prql.ColumnRef:
		if ex.Index < 0 || ex.Index >= len(project) {
			return false
		}
		project[ex.Index] = true
		return true
	case *prql.RowRef:
		return false
	case *prql.Unary:
		return markExprColumnRefs(ex.Expr, project)
	case *prql.Binary:
		return markExprColumnRefs(ex.Left, project) && markExprColumnRefs(ex.Right, project)
	case *prql.Call:
		for _, a := range ex.Args {
			if !markExprColumnRefs(a.Value, project) {
				return false
			}
		}
		return true
	case *prql.Tuple:
		for _, f := range ex.Fields {
			if !markExprColumnRefs(f.Value, project) {
				return false
			}
		}
		return true
	case *prql.Array:
		for _, el := range ex.Items {
			if !markExprColumnRefs(el, project) {
				return false
			}
		}
		return true
	case *prql.Case:
		for _, b := range ex.Branches {
			if !markExprColumnRefs(b.Condition, project) || !markExprColumnRefs(b.Value, project) {
				return false
			}
		}
		return true
	case *prql.Literal, *prql.Param:
		return true
	default:
		return false
	}
}

func normalizeExactScalarKey(typeID encoding.TypeID, v any) (any, bool) {
	switch typeID {
	case encoding.TypeInt:
		switch n := v.(type) {
		case int64:
			return n, true
		case int:
			return int64(n), true
		case int32:
			return int64(n), true
		case int16:
			return int64(n), true
		case int8:
			return int64(n), true
		default:
			return nil, false
		}
	case encoding.TypeVarchar:
		s, ok := v.(string)
		return s, ok
	case encoding.TypeBoolean:
		b, ok := v.(bool)
		return b, ok
	case encoding.TypeDouble:
		f, ok := v.(float64)
		return f, ok
	case encoding.TypeUUID:
		u, ok := v.(encoding.UUID)
		return u, ok
	default:
		return nil, false
	}
}

func evalConstantExpr(e prql.Expr, params []any) (any, bool) {
	v, err := exec.Eval(e, &exec.EvalContext{Params: params})
	return v, err == nil
}

func encodeIndexKeyConstant(dst []byte, meta index.KeyMeta, v any) ([]byte, bool, bool) {
	key, ok, err := index.EncodeIndexKeyInto(dst, meta, v)
	return key, ok, err == nil
}

func appendUniqueRowIDs(base, extra []page.RowID) []page.RowID {
	if len(base)+len(extra) <= 16 {
		for _, id := range extra {
			if !slices.Contains(base, id) {
				base = append(base, id)
			}
		}
		return base
	}
	seen := make(map[page.RowID]struct{}, len(base)+len(extra))
	for _, id := range base {
		seen[id] = struct{}{}
	}
	for _, id := range extra {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		base = append(base, id)
	}
	return base
}
