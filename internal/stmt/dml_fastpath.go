package stmt

import (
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

type singleKeyTupleSource struct {
	view        table.View
	rowIDs      []page.RowID
	stackIDs    [4]page.RowID
	colIdx      int
	keyVal      any
	project     []bool
	cursor      int
	decodeBuf   []any
	overflowBuf []byte
	tuple       exec.Tuple
}

func (s *singleKeyTupleSource) Next(ctx context.Context) (*exec.Tuple, error) {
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
		if s.colIdx >= len(row) || row[s.colIdx] == nil || !exec.ValuesEqual(row[s.colIdx], s.keyVal) {
			continue
		}
		s.tuple.RowID = rowID
		s.tuple.Values = row
		return &s.tuple, nil
	}
	return nil, io.EOF
}

func (s *singleKeyTupleSource) Close() error {
	s.rowIDs = nil
	s.decodeBuf = nil
	s.overflowBuf = nil
	return nil
}

// trySingleKeySource attempts to satisfy a single-filter equality DML pipeline
// directly via a single-column non-text index lookup, bypassing exec.BuildPlan.
// Returns (source, keyColIdx, true, nil) on match, or (nil, 0, false, nil) to
// fall back to full planning.
func trySingleKeySource(
	ctx context.Context,
	view table.View,
	p *prql.Pipeline,
	params []any,
	buildProject func(keyColIdx, width int) []bool,
) (*singleKeyTupleSource, bool, error) {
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
	bin, ok := ft.Predicate.(*prql.Binary)
	if !ok || bin.Op != token.TokenEq {
		return nil, false, nil
	}

	var ref *prql.ColumnRef
	var rhs prql.Expr
	switch {
	case isSimpleColRef(bin.Left):
		ref = bin.Left.(*prql.ColumnRef)
		rhs = bin.Right
	case isSimpleColRef(bin.Right):
		ref = bin.Right.(*prql.ColumnRef)
		rhs = bin.Left
	default:
		return nil, false, nil
	}
	if exprHasColumnOrRowRef(rhs) {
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

	rawVal, evalOK := evalConstantExpr(rhs, params)
	if !evalOK {
		return nil, false, nil
	}
	if rawVal == nil {
		return &singleKeyTupleSource{view: view, colIdx: ref.Index}, true, nil
	}

	keyVal, exactType := normalizeExactScalarKey(cm.TypeID, rawVal)
	if !exactType {
		return nil, false, nil
	}

	var keyBuf [64]byte
	key, encoded, encOK := encodeIndexKeyConstant(keyBuf[:0], cm.KeyMeta(), keyVal)
	if !encOK || !encoded {
		return nil, false, nil
	}

	src := &singleKeyTupleSource{
		view:    view,
		colIdx:  ref.Index,
		keyVal:  keyVal,
		project: buildProject(ref.Index, len(metas)),
	}
	rowIDs, err := tree.LookupRangeInto(src.stackIDs[:0], key, key, true, true)
	if err != nil {
		return nil, false, err
	}
	if ov, hasOv := view.(table.IndexOverlay); hasOv {
		staged, serr := ov.StagedIndexCandidates(idxMeta.Name, key, key, true, true)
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
