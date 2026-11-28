package exec

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// BuildPlan constructs a Volcano physical operator tree from a resolved IR
// pipeline. Name resolution has already happened in sema, so the planner only
// maps resolved transforms onto operators.
func BuildPlan(p *prql.Pipeline, provider table.Provider, params []any) (Operator, error) {
	return BuildPlanWithSessions(p, provider, params, nil)
}

// BuildPlanWithSessions builds p's operator tree, wiring sessions — the query's
// shared read-session set — into every operator that reads a table, so those
// operators take one read lock per table for the whole query instead of locking
// per read (see table.SessionSet). A nil set leaves every operator locking as
// before.
func BuildPlanWithSessions(
	p *prql.Pipeline,
	provider table.Provider,
	params []any,
	sessions *table.SessionSet,
) (Operator, error) {
	if p == nil {
		return nil, errors.New("cannot build plan from nil pipeline")
	}
	if provider == nil {
		return nil, errors.New("cannot build plan without table provider")
	}

	var currentOp Operator
	var view table.View
	var projections planProjections
	switch {
	case p.Relation != nil:
		currentOp = NewValuesOperator(p.Relation.Columns, p.Relation.Rows, params)
	case p.Subquery != nil:
		inner, err := BuildPlanWithSessions(p.Subquery, provider, params, sessions)
		if err != nil {
			return nil, err
		}
		currentOp = NewMaterializeOperator(inner)
	default:
		v, err := provider.GetTable(p.Source)
		if err != nil {
			return nil, err
		}
		view = v
		projections = scanProjections(p, view.Schema())
		scan := NewTableScanOperator(p.Source, view)
		scan.Project = projections.base
		scan.Sessions = sessions
		currentOp = scan
	}

	// Rules-based optimization: check for index scan candidates in leading filters.
	// Stop at any barrier that changes row membership or frame bindings (take,
	// derive, select, join, group, aggregate, window, setop); only filters and
	// sorts commute safely with pushing a base-table predicate to the scan.
	var indexOp Operator
	matchedFilterIdx := -1
	var residualPred prql.Expr

	for idx, transform := range p.Transforms {
		if view == nil {
			break // relation literals have no indexes
		}
		ft, ok := transform.(*prql.Filter)
		if !ok {
			if _, isSort := transform.(*prql.Sort); isSort {
				continue
			}
			break
		}
		pushed, residual, found, err := matchIndexConjunct(
			p.Source, ft.Predicate, view, params, projections.base,
		)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		indexOp = pushed
		matchedFilterIdx = idx
		residualPred = residual
		break
	}

	if indexOp != nil {
		currentOp = indexOp
		applySessions(indexOp, sessions)
	}

	consumed := make(map[int]bool)
	for idx, transform := range p.Transforms {
		if consumed[idx] {
			continue
		}
		switch t := transform.(type) {
		case *prql.Filter:
			if t.Predicate == nil {
				return nil, errors.New("filter transform missing predicate")
			}
			// The pushed conjunct is applied by the index scan; the residual
			// conjuncts remain as a filter on top of it.
			if idx == matchedFilterIdx && indexOp != nil {
				if residualPred != nil {
					currentOp = NewFilterOperator(currentOp, residualPred, params)
				}
				continue
			}
			pred := t.Predicate
			if idx != matchedFilterIdx && view != nil {
				var err error
				pred, err = rewriteEnumLiterals(t.Predicate, view.ColumnMeta())
				if err != nil {
					return nil, err
				}
			}
			currentOp = NewFilterOperator(currentOp, pred, params)

		case *prql.Select:
			if len(t.Fields) == 0 {
				return nil, errors.New("select transform requires at least one field")
			}
			currentOp = NewProjectOperator(currentOp, t.Fields, t.Names, params)

		case *prql.Derive:
			if len(t.Assignments) == 0 {
				return nil, errors.New("derive transform requires at least one assignment")
			}
			// Derive is a sequence of let-bindings over the frame: each
			// assignment re-binds an existing column at its position or appends
			// a new one at the end. An assignment may reference columns bound by
			// earlier assignments of the same derive; those references index the
			// extended frame, which does not exist until the earlier bindings
			// materialize — so bindings group into stages, each a projection
			// over the previous stage's output.
			currentOp = buildDeriveOperators(currentOp, t.Assignments, params)

		case *prql.Sort:
			if len(t.Fields) == 0 {
				return nil, errors.New("sort transform requires at least one field")
			}
			sortOp := NewSortOperator(currentOp, t.Fields)
			sortOp.Params = params
			currentOp = sortOp

		case *prql.Take:
			limit, offset, err := takeBounds(t, params)
			if err != nil {
				return nil, err
			}
			currentOp = NewLimitOperator(currentOp, limit, offset)

		case *prql.Join:
			if t.On == nil {
				return nil, errors.New("join transform missing a condition")
			}
			// T5.4: reorder a run of consecutive inner joins when a cheaper
			// left-deep order exists. The reordered tree projects its frame back to
			// the written column order, so the transforms after the run are
			// unaffected; the run's transforms are marked consumed.
			if t.Relation == nil && isInnerJoinSide(t.Side) {
				reordered, runLen, ok, err := reorderInnerJoinRun(
					currentOp, p.Transforms[idx:], provider, projections, sessions, params,
				)
				if err != nil {
					return nil, err
				}
				if ok {
					currentOp = reordered
					for j := idx; j < idx+runLen; j++ {
						consumed[j] = true
					}
					break
				}
			}
			// T5.6: push a run of filters that reference only the outer side below
			// the join, so the join's outer estimate is the filtered one and its
			// strategy sharpens. An outer column keeps its frame position in
			// [outer..., inner...], so the predicate's indices are unchanged by the
			// move. The matched index-scan filter is left to its own handling.
			if canPushOuterFilter(t.Side) {
				outerWidth := len(currentOp.Schema())
				for j := idx + 1; j < len(p.Transforms); j++ {
					if j == matchedFilterIdx {
						break
					}
					ft, ok := p.Transforms[j].(*prql.Filter)
					if !ok || ft.Predicate == nil || !refsOnlyOuter(ft.Predicate, outerWidth) {
						break
					}
					pred := ft.Predicate
					if view != nil {
						var err error
						pred, err = rewriteEnumLiterals(pred, view.ColumnMeta())
						if err != nil {
							return nil, err
						}
					}
					currentOp = NewFilterOperator(currentOp, pred, params)
					consumed[j] = true
				}
			}
			var innerOp Operator
			if t.Relation != nil {
				subOp, err := BuildPlanWithSessions(t.Relation, provider, params, sessions)
				if err != nil {
					return nil, err
				}
				innerOp = subOp
			} else {
				innerView, err := provider.GetTable(t.Table)
				if err != nil {
					return nil, err
				}
				innerScan := NewTableScanOperator(t.Table, innerView)
				innerScan.Project = projections.innerProjection(t.Table)
				innerScan.Sessions = sessions
				innerOp = innerScan
			}
			prefix := t.Table
			if t.Alias != "" {
				prefix = t.Alias
			}
			joinOp, err := buildJoinOperator(
				currentOp,
				innerOp,
				prefix,
				t.On,
				t.Side,
				params,
			)
			if err != nil {
				return nil, err
			}
			applySessions(joinOp, sessions)
			currentOp = joinOp

		case *prql.Aggregate:
			if len(t.Assignments) == 0 {
				return nil, errors.New("aggregate transform requires at least one assignment")
			}
			if op, ok := rowCountOperator(currentOp, t.Assignments); ok {
				applySessions(op, sessions)
				currentOp = op
				break
			}
			aggOp, err := NewHashAggregateOperator(currentOp, nil, t.Assignments, params)
			if err != nil {
				return nil, err
			}
			currentOp = aggOp

		case *prql.Group:
			switch body := t.Body.(type) {
			case *prql.Aggregate:
				if len(body.Assignments) == 0 {
					return nil, errors.New("aggregate transform requires at least one assignment")
				}
				aggOp, err := NewHashAggregateOperator(currentOp, t.Keys, body.Assignments, params)
				if err != nil {
					return nil, err
				}
				currentOp = aggOp

			case *prql.Take:
				// `group <keys> (take N)` retains the first N rows of each
				// partition; the take bounds are evaluated here so a
				// parameterized bound is checked once it is bound.
				limit, offset, err := takeBounds(body, params)
				if err != nil {
					return nil, err
				}
				currentOp = NewGroupTakeOperator(currentOp, t.Keys, limit, offset, params)

			case *prql.Window:
				// `group <keys> (derive { … })` computes the window per
				// partition, preserving input row order.
				if len(body.Assignments) == 0 {
					return nil, errors.New("window transform requires at least one assignment")
				}
				win, err := NewWindowOperator(
					currentOp, t.Keys, body.Assignments, body.Order, body.Frame, params,
				)
				if err != nil {
					return nil, err
				}
				currentOp = win

			default:
				return nil, fmt.Errorf("unsupported group body %T", t.Body)
			}

		case *prql.Window:
			if len(t.Assignments) == 0 {
				return nil, errors.New("window transform requires at least one assignment")
			}
			win, err := NewWindowOperator(currentOp, nil, t.Assignments, t.Order, t.Frame, params)
			if err != nil {
				return nil, err
			}
			currentOp = win

		case *prql.SetOp:
			right, err := BuildPlanWithSessions(t.Relation, provider, params, sessions)
			if err != nil {
				return nil, err
			}
			switch t.Kind {
			case "append":
				if t.ByName {
					currentOp, right = alignByName(currentOp, right)
				}
				currentOp = NewAppendOperator(currentOp, right)
			case "remove":
				currentOp = NewSetOpOperator(currentOp, right, false)
			case "intersect":
				currentOp = NewSetOpOperator(currentOp, right, true)
			default:
				return nil, fmt.Errorf("unsupported set operation %q", t.Kind)
			}

		default:
			return nil, fmt.Errorf("unsupported transform type %T", transform)
		}
	}

	return currentOp, nil
}

// applySessions wires a query's read-session set into an operator that reads a
// table, so the operator shares that table's one read lock. Operators that read
// only through children (filters, projections, joins that stream) are left as
// they are; their children are wired where they are built.
func applySessions(op Operator, sessions *table.SessionSet) {
	if op == nil || sessions == nil {
		return
	}
	switch o := op.(type) {
	case *TableScanOperator:
		o.Sessions = sessions
	case *IndexScanOperator:
		o.Sessions = sessions
	case *TextScanOperator:
		o.Sessions = sessions
	case *TextSearchOperator:
		o.Sessions = sessions
	case *RowCountOperator:
		o.Sessions = sessions
	case *IndexJoinOperator:
		o.Sessions = sessions
	}
}

// canPushOuterFilter reports whether a filter on the outer side of a join may be
// pushed below it. The outer is the preserved side of an inner or left join, so
// removing outer rows before the join cannot change the result; a right or full
// join preserves the inner, so an outer-side filter must stay above it.
func canPushOuterFilter(side string) bool {
	switch strings.ToLower(side) {
	case "", "inner", "left":
		return true
	default:
		return false
	}
}

// refsOnlyOuter reports whether every column reference in pred names an outer
// column of a join whose outer side is outerWidth columns wide. Predicates that
// inspect the whole tuple (such as `text.search`) cannot be pushed below a join.
func refsOnlyOuter(pred prql.Expr, outerWidth int) bool {
	if exprHasTextSearch(pred) {
		return false
	}
	only := true
	collectRefs(pred, func(idx int) {
		if idx < 0 || idx >= outerWidth {
			only = false
		}
	})
	return only
}

func exprHasTextSearch(e prql.Expr) bool {
	found := false
	walkCalls(e, func(c *prql.Call) {
		if c.Func == "text.search" || c.Func == "std.text.search" {
			found = true
		}
	})
	return found
}

// takeBounds evaluates a take transform's bounds into a limit and offset. A
// negative limit means unbounded. The bounds are validated here rather than at
// resolve time so that a parameterized bound is checked once it is bound.
func takeBounds(t *prql.Take, params []any) (limit, offset int64, err error) {
	if t.Start != nil {
		start, err := evalTakeBound(t.Start, params)
		if err != nil {
			return 0, 0, err
		}
		if start < 1 {
			return 0, 0, fmt.Errorf("take range start must be >= 1, got %d", start)
		}
		offset = start - 1
	}
	if t.End == nil {
		return -1, offset, nil // unbounded
	}
	end, err := evalTakeBound(t.End, params)
	if err != nil {
		return 0, 0, err
	}
	if t.Start == nil {
		if end < 0 {
			return 0, 0, fmt.Errorf("take count must be non-negative, got %d", end)
		}
		return end, offset, nil
	}
	start := offset + 1
	if end < start {
		return 0, 0, fmt.Errorf("take range end %d is before start %d", end, start)
	}
	return end - start + 1, offset, nil
}

// evalTakeBound evaluates a take bound expression to an integer.
func evalTakeBound(expr prql.Expr, params []any) (int64, error) {
	v, err := Eval(expr, &EvalContext{Params: params})
	if err != nil {
		return 0, err
	}
	n, ok := toInt64(v)
	if !ok {
		return 0, fmt.Errorf("take bound must be an integer, got %T", v)
	}
	return n, nil
}

// enumComparisonOps are the predicates whose operands can be rewritten from a
// string literal to the declared enum member value.
var enumComparisonOps = map[token.Type]bool{
	token.TokenEq:  true,
	token.TokenNeq: true,
	token.TokenLt:  true,
	token.TokenGt:  true,
	token.TokenLte: true,
	token.TokenGte: true,
}

// rewriteEnumLiterals rewrites string literals that appear in comparisons
// against the source's enum columns into enum references carrying the
// declared member value. Rows store declared values, so a bare string literal
// in a predicate would compare type-incompatible values and match nothing.
// The rewrite is plan-local: it allocates new expression nodes and never
// mutates the cached, shared IR pipeline. A label that is not a declared member
// is an error (a typo should not silently match nothing), and composition
// operators recurse so conjunctions and disjunctions rewrite too.
func rewriteEnumLiterals(e prql.Expr, metas []table.ColumnMeta) (prql.Expr, error) {
	bin, ok := e.(*prql.Binary)
	if !ok {
		return e, nil
	}
	if enumComparisonOps[bin.Op] {
		left, err := enumLiteralSide(bin.Left, bin.Right, metas)
		if err != nil {
			return nil, err
		}
		right, err := enumLiteralSide(bin.Right, bin.Left, metas)
		if err != nil {
			return nil, err
		}
		return &prql.Binary{Op: bin.Op, Left: left, Right: right}, nil
	}
	// Compositions: rewrite the nested comparisons.
	left, err := rewriteEnumLiterals(bin.Left, metas)
	if err != nil {
		return nil, err
	}
	right, err := rewriteEnumLiterals(bin.Right, metas)
	if err != nil {
		return nil, err
	}
	return &prql.Binary{Op: bin.Op, Left: left, Right: right}, nil
}

// enumLiteralSide rewrites one side of a comparison when the OTHER side is an
// enum column and this side is a declared label. A label that is not a declared
// member is an error.
func enumLiteralSide(side, other prql.Expr, metas []table.ColumnMeta) (prql.Expr, error) {
	lit, ok := side.(*prql.Literal)
	if !ok {
		return side, nil
	}
	ref, ok := other.(*prql.ColumnRef)
	if !ok || ref.Index < 0 || ref.Index >= len(metas) {
		return side, nil
	}
	meta := metas[ref.Index]
	if meta.Name != ref.Name || len(meta.EnumMemberValues) == 0 {
		return side, nil
	}
	label, ok := lit.Value.(string)
	if !ok {
		return side, nil
	}
	memberValue, found := meta.EnumValueOf(label)
	if !found {
		return nil, fmt.Errorf(
			"%w: %q is not a member of enum column %q",
			ErrInvalidEnumLabel, label, meta.Name,
		)
	}
	return &prql.EnumRef{
		EnumID: int(meta.TypeID),
		Member: label,
		Value:  memberValue,
		Type:   prql.TypeEnum,
	}, nil
}

// matchIndexConjunct finds the best indexable conjunct of a filter predicate
// and returns its index scan operator plus the residual predicate (nil when
// the filter is fully pushed). The predicate is enum-rewritten plan-locally
// before matching, then flattened into conjuncts; a disjunction is atomic and
// never indexable. Among indexable conjuncts, equality is preferred over a
// range; ties keep the first.
func matchIndexConjunct(
	source string,
	predicate prql.Expr,
	view table.View,
	params []any,
	project []bool,
) (Operator, prql.Expr, bool, error) {
	rewritten, err := rewriteEnumLiterals(predicate, view.ColumnMeta())
	if err != nil {
		return nil, nil, false, err
	}
	conjuncts := flattenAnd(rewritten)
	bestOp := Operator(nil)
	bestScore := 2
	bestIdx := -1
	for i, c := range conjuncts {
		op, score, ok := indexableConjunct(source, c, view, params, project)
		if ok && score < bestScore {
			bestOp, bestScore, bestIdx = op, score, i
		}
	}
	if bestOp == nil {
		return nil, nil, false, nil
	}
	return bestOp, recombineAndWithout(conjuncts, bestIdx), true, nil
}

// indexableConjunct reports whether one conjunct can resolve through an
// index: a comparison whose left side is a column with a matching index and
// whose right side evaluates to a target value. Equality scores 0, a range 1.
func indexableConjunct(
	source string,
	e prql.Expr,
	view table.View,
	params []any,
	project []bool,
) (Operator, int, bool) {
	if call, ok := e.(*prql.Call); ok {
		return indexableCall(source, call, view, params)
	}
	bin, ok := e.(*prql.Binary)
	if !ok {
		return nil, 0, false
	}
	if bin.Op == token.TokenOr {
		return textSearchDisjunction(source, bin, view, params)
	}
	ref, op, rhs, ok := extractIndexComparison(bin)
	if !ok {
		return nil, 0, false
	}
	if op == token.TokenTilde {
		return textIndexConjunct(source, ref, rhs, view, params)
	}
	switch op {
	case token.TokenEq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
	default:
		return nil, 0, false
	}
	idxMeta, found := FindMatchingIndex(view, ref.Name)
	if !found {
		return nil, 0, false
	}
	targetVal, err := Eval(rhs, &EvalContext{Params: params})
	if err != nil || targetVal == nil {
		return nil, 0, false
	}
	score := 1
	if op == token.TokenEq {
		score = 0
	}
	scanOp := NewIndexScanOperator(source, idxMeta.Name, ref, op, targetVal, view)
	scanOp.Project = project
	return scanOp, score, true
}

// extractIndexComparison normalizes `col op expr` and flipped `expr op col`
// into (col, normalizedOp, expr).
func extractIndexComparison(bin *prql.Binary) (*prql.ColumnRef, token.Type, prql.Expr, bool) {
	if ref, ok := bin.Left.(*prql.ColumnRef); ok {
		return ref, bin.Op, bin.Right, true
	}
	if ref, ok := bin.Right.(*prql.ColumnRef); ok {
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

// textIndexConjunct recognizes a `col ~ "needle"` predicate whose column has a
// full-text index and whose needle is a constant (or bound parameter) of at
// least 3 bytes. A shorter needle, a missing index, or a non-constant needle is
// not indexable and falls back to the filter's own scan.
func textIndexConjunct(
	source string,
	ref *prql.ColumnRef,
	needleExpr prql.Expr,
	view table.View,
	params []any,
) (Operator, int, bool) {
	idxMeta, ordinal, found := FindTextIndex(view, ref.Name)
	if !found {
		return nil, 0, false
	}
	val, err := Eval(needleExpr, &EvalContext{Params: params})
	if err != nil {
		return nil, 0, false
	}
	needle, ok := val.(string)
	if !ok || len(needle) < 3 {
		return nil, 0, false
	}
	op := NewTextScanOperator(source, idxMeta.Name, ref, strings.ToLower(needle), ordinal, view)
	return op, 1, true
}

// indexableCall recognizes a `text.starts_with(prefix, col)` predicate whose
// column is a plain text column with a single-column index, producing a text
// prefix scan. The prefix must be a non-empty constant (or a bound parameter).
func indexableCall(source string, call *prql.Call, view table.View, params []any) (Operator, int, bool) {
	if call.Func == "std.text.search" {
		return textSearchCall(source, call, view, params)
	}
	if call.Func != "std.text.starts_with" || len(call.Args) != 2 {
		return nil, 0, false
	}
	// PRQL orders the arguments pattern-first, column-last.
	ref, ok := call.Args[1].Value.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 {
		return nil, 0, false
	}
	if ref.Index < 0 || ref.Index >= len(view.ColumnMeta()) {
		return nil, 0, false
	}
	if view.ColumnMeta()[ref.Index].TypeID != encoding.TypeVarchar {
		return nil, 0, false
	}
	idxMeta, found := FindMatchingIndex(view, ref.Name)
	if !found || len(idxMeta.Columns) != 1 {
		return nil, 0, false
	}
	prefixVal, err := Eval(call.Args[0].Value, &EvalContext{Params: params})
	if err != nil {
		return nil, 0, false
	}
	prefix, ok := prefixVal.(string)
	if !ok || prefix == "" {
		return nil, 0, false
	}
	op := NewIndexScanOperator(source, idxMeta.Name, ref, token.TokenEq, nil, view)
	op.TextPrefix = &prefix
	return op, 1, true
}

// textSearchCall recognizes a `text.search "needle"` predicate: it matches a row
// when any text column contains the needle. The planner resolves it through a
// text index that covers every text column of the relation; otherwise the
// operator scans. The needle must be a constant (or bound parameter).
func textSearchCall(source string, call *prql.Call, view table.View, params []any) (Operator, int, bool) {
	if len(call.Args) != 1 {
		return nil, 0, false
	}
	val, err := Eval(call.Args[0].Value, &EvalContext{Params: params})
	if err != nil {
		return nil, 0, false
	}
	needle, ok := val.(string)
	if !ok {
		return nil, 0, false
	}
	cols := textColumnNames(view)
	op := NewTextSearchOperator(source, coveringTextIndexFor(view, cols), cols, strings.ToLower(needle), view)
	return op, 1, true
}

// textSearchDisjunction recognizes a `c1 ~ n or c2 ~ n or …` disjunction whose
// disjuncts all test the same constant needle against a column, and collapses it
// into one cross-column text search when a full-text index covers every column.
// A disjunction with any other shape, a differing needle, or no covering index
// is left to the filter's scan.
func textSearchDisjunction(source string, e prql.Expr, view table.View, params []any) (Operator, int, bool) {
	disjuncts := flattenOr(e)
	if len(disjuncts) < 2 {
		return nil, 0, false
	}
	cols := make([]string, 0, len(disjuncts))
	needle := ""
	for i, d := range disjuncts {
		bin, ok := d.(*prql.Binary)
		if !ok || bin.Op != token.TokenTilde {
			return nil, 0, false
		}
		ref, ok := bin.Left.(*prql.ColumnRef)
		if !ok || len(ref.Path) != 0 {
			return nil, 0, false
		}
		val, err := Eval(bin.Right, &EvalContext{Params: params})
		if err != nil {
			return nil, 0, false
		}
		s, ok := val.(string)
		if !ok {
			return nil, 0, false
		}
		if i == 0 {
			needle = strings.ToLower(s)
		} else if strings.ToLower(s) != needle {
			return nil, 0, false
		}
		cols = append(cols, ref.Name)
	}
	indexName := coveringTextIndexFor(view, cols)
	if indexName == "" {
		return nil, 0, false
	}
	op := NewTextSearchOperator(source, indexName, cols, needle, view)
	return op, 1, true
}

// coveringTextIndexFor returns the name of a full-text index that indexes every
// column in cols, or "" when none does. A partial index cannot serve the search:
// it would miss the uncovered columns.
func coveringTextIndexFor(view table.View, cols []string) string {
	if len(cols) == 0 {
		return ""
	}
	for _, idx := range view.Indexes() {
		if idx.IsText && coversColumns(idx.Columns, cols) {
			return idx.Name
		}
	}
	return ""
}

// textColumnNames returns the names of the relation's top-level text columns.
func textColumnNames(view table.View) []string {
	var names []string
	for _, cm := range view.ColumnMeta() {
		if cm.TypeID == encoding.TypeVarchar {
			names = append(names, cm.Name)
		}
	}
	return names
}

// coversColumns reports whether cols contains every name in want
// (case-insensitively).
func coversColumns(cols, want []string) bool {
	for _, w := range want {
		found := false
		for _, c := range cols {
			if strings.EqualFold(c, w) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// flattenAnd splits a conjunction chain into its conjuncts; any other
// expression is a single conjunct, so a disjunction stays atomic.
func flattenAnd(e prql.Expr) []prql.Expr {
	if bin, ok := e.(*prql.Binary); ok && bin.Op == token.TokenAnd {
		return append(flattenAnd(bin.Left), flattenAnd(bin.Right)...)
	}
	return []prql.Expr{e}
}

// flattenOr splits a disjunction chain into its disjuncts; any other expression
// is a single disjunct.
func flattenOr(e prql.Expr) []prql.Expr {
	if bin, ok := e.(*prql.Binary); ok && bin.Op == token.TokenOr {
		return append(flattenOr(bin.Left), flattenOr(bin.Right)...)
	}
	return []prql.Expr{e}
}

// recombineAndWithout rebuilds a conjunction from the conjuncts except the
// one at skip, preserving order; nil when every conjunct was pushed.
func recombineAndWithout(conjuncts []prql.Expr, skip int) prql.Expr {
	var pred prql.Expr
	for i, c := range conjuncts {
		if i == skip {
			continue
		}
		if pred == nil {
			pred = c
			continue
		}
		pred = &prql.Binary{Op: token.TokenAnd, Left: pred, Right: c}
	}
	return pred
}

// buildDeriveOperators lowers one derive's assignments into a chain of
// projections, staging the bindings so that a binding reading an earlier
// binding of the same derive evaluates against materialized columns: an
// assignment joins the current stage only when every column it references
// exists in the stage's input frame.
func buildDeriveOperators(child Operator, assigns []prql.Assignment, params []any) Operator {
	// frame tracks the names of the frame the current stage reads; flushing a
	// stage applies its bindings to the frame the next stage reads.
	frame := append([]string(nil), child.Schema()...)
	var stages [][]prql.Assignment
	cur := []prql.Assignment{}
	written := make(map[int]struct{})
	stageWidth := len(frame)
	flush := func() {
		if len(cur) == 0 {
			return
		}
		stages = append(stages, cur)
		for _, a := range cur {
			idx := -1
			for i, col := range frame {
				if strings.EqualFold(col, a.Name) {
					idx = i
					break
				}
			}
			if idx >= 0 {
				frame[idx] = a.Name
			} else {
				frame = append(frame, a.Name)
			}
		}
		cur = nil
		clear(written)
		stageWidth = len(frame)
	}
	targetPos := func(name string) int {
		for i, col := range frame {
			if strings.EqualFold(col, name) {
				return i
			}
		}
		for i, a := range cur {
			if strings.EqualFold(a.Name, name) {
				// Already appended earlier in this stage.
				_ = i
				return -2
			}
		}
		return stageWidth
	}
	for _, a := range assigns {
		if len(cur) > 0 {
			needsFlush := false
			collectRefs(a.Value, func(idx int) {
				if idx >= len(frame) {
					needsFlush = true
				}
				if _, hit := written[idx]; hit {
					needsFlush = true
				}
			})
			pos := targetPos(a.Name)
			if pos == -2 {
				needsFlush = true
			} else if _, hit := written[pos]; hit {
				needsFlush = true
			}
			if needsFlush {
				flush()
			}
		}
		pos := targetPos(a.Name)
		if pos == stageWidth {
			stageWidth++
		}
		written[pos] = struct{}{}
		cur = append(cur, a)
	}
	flush()

	op := child
	for _, stage := range stages {
		projections, names := deriveStageProjections(op.Schema(), stage)
		op = NewProjectOperator(op, projections, names, params)
	}
	return op
}

// deriveStageProjections builds one stage's projection list: the input frame
// passed through, with re-bound positions overwritten by their assignment
// values and new names appended at the end.
func deriveStageProjections(schema []string, stage []prql.Assignment) ([]prql.Expr, []string) {
	posByName := make(map[string]int, len(schema)+len(stage))
	projections := make([]prql.Expr, 0, len(schema)+len(stage))
	names := make([]string, 0, len(schema)+len(stage))
	for i, col := range schema {
		projections = append(projections, &prql.ColumnRef{Index: i, Name: col, Type: prql.TypeUnknown})
		names = append(names, col)
		posByName[strings.ToLower(col)] = i
	}
	for _, a := range stage {
		if pos, ok := posByName[strings.ToLower(a.Name)]; ok {
			projections[pos] = a.Value
			names[pos] = a.Name
			continue
		}
		posByName[strings.ToLower(a.Name)] = len(projections)
		projections = append(projections, a.Value)
		names = append(names, a.Name)
	}
	return projections, names
}

// frameCol is one position of the pipeline frame during projection analysis: the
// column's name and the relation column it reads — the source relation's name and
// the column's index within that relation's schema. A computed value (not a
// pass-through of a relation column) carries a negative index.
type frameCol struct {
	name   string
	source string
	index  int
}

// planProjections is the column projection a pipeline reads per relation: base is
// the source table's projection and inners maps each joined relation's name to its
// projection. A nil slice means "decode every column".
type planProjections struct {
	base   []bool
	inners map[string][]bool
}

// innerProjection returns the projection for the joined relation named name, or
// nil for "decode every column".
func (pp planProjections) innerProjection(name string) []bool {
	return pp.inners[name]
}

// scanProjections returns the set of columns each relation's scan must decode, so
// a scan decodes only the columns the pipeline reads and leaves the rest nil. base
// is the source table's projection and inners holds one projection per joined
// relation. A nil projection — meaning "decode everything" — is returned when the
// analysis cannot prove a narrower set safe: no source table (a relation literal),
// a set operation (which introduces rows from another relation), or a
// `text.search` (which reads every text column implicitly).
//
// The analysis tracks the pipeline frame as a lineage: each position records the
// relation column it reads — the relation's name and the column's index within it
// — or a negative index for a computed value. A join appends the joined relation's
// columns to the frame, in the resolver's prefixed order and tagged with the
// joined relation's name, so the join condition and the transforms after it
// resolve against the same frame the executor sees. A column is projected when an
// expression reads it or when it survives to the output frame. The lineage is
// conservative — a value it cannot trace to a single relation column is treated as
// computed — so a projection is always a superset of the columns actually read. A
// self-join (a relation joined to itself) keys both sides under one name, so both
// read the union; that is a superset, hence still safe.
func scanProjections(p *prql.Pipeline, schema []string) planProjections {
	if p.Source == "" || len(schema) == 0 {
		return planProjections{}
	}
	frame := make([]frameCol, len(schema))
	for i, name := range schema {
		frame[i] = frameCol{name: name, source: p.Source, index: i}
	}
	used := map[string][]bool{p.Source: make([]bool, len(schema))}
	mark := func(source string, index int) {
		cols, known := used[source]
		if known && index >= 0 && index < len(cols) {
			cols[index] = true
		}
	}
	// A `text.search` call reads every text column of the relation implicitly,
	// so the projection cannot account for its reads; fall back to a full scan.
	bail := false
	// markExpr marks the relation columns an expression reads, resolving each
	// reference through the current frame.
	markExpr := func(e prql.Expr) {
		collectRefs(e, func(idx int) {
			if idx >= 0 && idx < len(frame) {
				fc := frame[idx]
				mark(fc.source, fc.index)
			}
		})
		if containsTextSearch(e) {
			bail = true
		}
	}

	var joined []string
	for _, t := range p.Transforms {
		switch tr := t.(type) {
		case *prql.SetOp:
			return planProjections{}
		case *prql.Join:
			if _, seen := used[tr.Table]; !seen {
				used[tr.Table] = make([]bool, len(tr.Columns))
			}
			// The condition is resolved against the outer columns followed by the
			// joined relation's columns, so extend the frame before marking it.
			frame = append(frame, innerFrameCols(tr)...)
			markExpr(tr.On)
			joined = append(joined, tr.Table)
		case *prql.Filter:
			markExpr(tr.Predicate)
		case *prql.Select:
			next := make([]frameCol, len(tr.Fields))
			for i, f := range tr.Fields {
				markExpr(f)
				src, idx := lineage(f, frame)
				name := ""
				if i < len(tr.Names) {
					name = tr.Names[i]
				}
				next[i] = frameCol{name: name, source: src, index: idx}
			}
			frame = next
		case *prql.Derive:
			for _, a := range tr.Assignments {
				markExpr(a.Value)
				src, idx := lineage(a.Value, frame)
				frame = bindFrame(frame, a.Name, src, idx)
			}
		case *prql.Sort:
			for _, f := range tr.Fields {
				markExpr(f.Expr)
			}
		case *prql.Take:
			markExpr(tr.Start)
			markExpr(tr.End)
		case *prql.Aggregate:
			for _, a := range tr.Assignments {
				markExpr(a.Value)
			}
			frame = computedFrame(tr.Assignments)
		case *prql.Group:
			frame = groupFrame(tr, frame, markExpr)
		case *prql.Window:
			for _, a := range tr.Assignments {
				markExpr(a.Value)
			}
			for _, f := range tr.Order {
				markExpr(f.Expr)
			}
			frame = append(frame, computedFrame(tr.Assignments)...)
		}
	}
	if bail {
		return planProjections{}
	}

	// Every column that survives to the output frame must be decoded.
	for _, fc := range frame {
		mark(fc.source, fc.index)
	}

	inners := make(map[string][]bool, len(joined))
	for _, name := range joined {
		inners[name] = used[name]
	}
	return planProjections{base: used[p.Source], inners: inners}
}

// innerFrameCols returns the frame positions a join appends: one per joined
// relation column, tagged with the joined relation's name and the column's index
// within it, in the resolver's prefixed order. used[tr.Table] is sized by the same
// columns, so a marked index is a valid column of the joined relation.
func innerFrameCols(tr *prql.Join) []frameCol {
	out := make([]frameCol, len(tr.Columns))
	for i, c := range tr.Columns {
		out[i] = frameCol{name: c.Name, source: tr.Table, index: i}
	}
	return out
}

// groupFrame marks a group's key and body expressions and returns the frame the
// group produces: an aggregate or window body replaces the frame with the keys
// followed by the body's assignments, while a take body keeps the input frame.
func groupFrame(g *prql.Group, frame []frameCol, markExpr func(prql.Expr)) []frameCol {
	keys := make([]frameCol, 0, len(g.Keys))
	for _, k := range g.Keys {
		markExpr(k.Value)
		src, idx := lineage(k.Value, frame)
		keys = append(keys, frameCol{name: k.Name, source: src, index: idx})
	}
	switch body := g.Body.(type) {
	case *prql.Aggregate:
		for _, a := range body.Assignments {
			markExpr(a.Value)
		}
		return append(keys, computedFrame(body.Assignments)...)
	case *prql.Window:
		for _, a := range body.Assignments {
			markExpr(a.Value)
		}
		for _, f := range body.Order {
			markExpr(f.Expr)
		}
		// A grouped window keeps the input frame and appends its assignments
		// (WindowOperator's schema is the child's columns plus the assignments).
		return append(frame, computedFrame(body.Assignments)...)
	case *prql.Take:
		markExpr(body.Start)
		markExpr(body.End)
		// `group <keys> (take N)` retains the first N rows of each partition,
		// preserving the input frame.
		return frame
	default:
		return frame
	}
}

// containsTextSearch reports whether the expression contains a `text.search`
// call, which reads every text column of the relation implicitly.
func containsTextSearch(e prql.Expr) bool {
	found := false
	walkCalls(e, func(c *prql.Call) {
		if c.Func == "std.text.search" {
			found = true
		}
	})
	return found
}

// walkCalls visits every function call in the expression.
func walkCalls(e prql.Expr, visit func(*prql.Call)) {
	switch ex := e.(type) {
	case nil:
		return
	case *prql.Call:
		visit(ex)
		for _, a := range ex.Args {
			walkCalls(a.Value, visit)
		}
	case *prql.Unary:
		walkCalls(ex.Expr, visit)
	case *prql.Binary:
		walkCalls(ex.Left, visit)
		walkCalls(ex.Right, visit)
	case *prql.IsNull:
		walkCalls(ex.Expr, visit)
	case *prql.FString:
		for _, part := range ex.Parts {
			walkCalls(part.Expr, visit)
		}
	case *prql.Array:
		for _, item := range ex.Items {
			walkCalls(item, visit)
		}
	case *prql.Tuple:
		for _, f := range ex.Fields {
			walkCalls(f.Value, visit)
		}
	case *prql.Range:
		walkCalls(ex.Start, visit)
		walkCalls(ex.End, visit)
	case *prql.Case:
		for _, b := range ex.Branches {
			walkCalls(b.Condition, visit)
			walkCalls(b.Value, visit)
		}
	}
}

// lineage returns the relation column a projection expression reads — the
// relation's name and the column's index within it — or ("", -1) when the
// expression is not a bare column reference.
func lineage(e prql.Expr, frame []frameCol) (string, int) {
	ref, ok := e.(*prql.ColumnRef)
	if !ok || ref.Index < 0 || ref.Index >= len(frame) {
		return "", -1
	}
	fc := frame[ref.Index]
	return fc.source, fc.index
}

// bindFrame re-binds the frame position named name to the relation column
// (source, index), or appends it, mirroring the planner's name-based derive
// binding.
func bindFrame(frame []frameCol, name, source string, index int) []frameCol {
	for i := range frame {
		if strings.EqualFold(frame[i].name, name) {
			frame[i] = frameCol{name: name, source: source, index: index}
			return frame
		}
	}
	return append(frame, frameCol{name: name, source: source, index: index})
}

// computedFrame returns the frame columns an aggregate or window appends: one
// computed position per assignment.
func computedFrame(assigns []prql.Assignment) []frameCol {
	out := make([]frameCol, len(assigns))
	for i, a := range assigns {
		out[i] = frameCol{name: a.Name, index: -1}
	}
	return out
}

// collectRefs visits every column reference in the expression, reporting each
// reference's frame index. A whole-row reference reports the contiguous run of
// positions it names.
func collectRefs(e prql.Expr, visit func(int)) {
	switch ex := e.(type) {
	case nil:
		return
	case *prql.ColumnRef:
		visit(ex.Index)
	case *prql.RowRef:
		for i := range ex.Names {
			visit(ex.Offset + i)
		}
	case *prql.Unary:
		collectRefs(ex.Expr, visit)
	case *prql.Binary:
		collectRefs(ex.Left, visit)
		collectRefs(ex.Right, visit)
	case *prql.IsNull:
		collectRefs(ex.Expr, visit)
	case *prql.Call:
		for _, a := range ex.Args {
			collectRefs(a.Value, visit)
		}
	case *prql.FString:
		for _, part := range ex.Parts {
			collectRefs(part.Expr, visit)
		}
	case *prql.Array:
		for _, item := range ex.Items {
			collectRefs(item, visit)
		}
	case *prql.Tuple:
		for _, f := range ex.Fields {
			collectRefs(f.Value, visit)
		}
	case *prql.Range:
		collectRefs(ex.Start, visit)
		collectRefs(ex.End, visit)
	case *prql.Case:
		for _, b := range ex.Branches {
			collectRefs(b.Condition, visit)
			collectRefs(b.Value, visit)
		}
	}
}

// rowCountOperator returns a RowCountOperator when the aggregate is an ungrouped
// count of every row over a bare table scan: the count is the view's live-row
// count, so the scan need not materialize a row. It reports false for any other
// aggregate, leaving the hash aggregate to run.
func rowCountOperator(child Operator, assigns []prql.Assignment) (Operator, bool) {
	scan, ok := child.(*TableScanOperator)
	if !ok || scan.table == nil {
		return nil, false
	}
	names := make([]string, len(assigns))
	for i, a := range assigns {
		if !isRowCountExpr(scan.table, a.Value) {
			return nil, false
		}
		names[i] = a.Name
	}
	return NewRowCountOperator(scan.TableName, scan.table, names), true
}

// isRowCountExpr reports whether the expression evaluates to the number of rows:
// `count` with no argument or `count this` (a whole-row reference, which is
// never null), or `count_distinct c` where c is a unique, non-null column (so
// every row contributes a distinct value). A `count expr` counts only the rows
// where expr is non-null, and a `count_distinct` over a non-unique or nullable
// column is not the row count, so neither qualifies.
func isRowCountExpr(view table.View, e prql.Expr) bool {
	call, ok := e.(*prql.Call)
	if !ok {
		return false
	}
	switch call.Func {
	case "std.count":
		switch len(call.Args) {
		case 0:
			return true
		case 1:
			_, isRow := call.Args[0].Value.(*prql.RowRef)
			return isRow
		default:
			return false
		}
	case "std.count_distinct":
		if len(call.Args) != 1 {
			return false
		}
		ref, ok := call.Args[0].Value.(*prql.ColumnRef)
		if !ok || len(ref.Path) != 0 {
			return false
		}
		return uniqueNonNullColumn(view, ref.Name)
	default:
		return false
	}
}

// uniqueNonNullColumn reports whether the named column holds a distinct,
// non-null value in every row: it is the sole primary-key column or the sole
// column of a unique index, and it is not nullable. Then `count_distinct` over
// it equals the row count.
func uniqueNonNullColumn(view table.View, column string) bool {
	schema := view.Schema()
	metas := view.ColumnMeta()
	idx := -1
	for i, name := range schema {
		if strings.EqualFold(name, column) {
			idx = i
			break
		}
	}
	if idx < 0 || idx >= len(metas) || metas[idx].IsNullable {
		return false
	}
	// A single-column primary key. A composite primary key is unique only as a
	// whole, so one of its columns is not.
	if metas[idx].IsPrimary {
		n := 0
		for i := range metas {
			if metas[i].IsPrimary {
				n++
			}
		}
		if n == 1 {
			return true
		}
	}
	// A single-column unique index.
	for _, im := range view.Indexes() {
		if im.IsUnique && !im.IsText && len(im.Columns) == 1 && strings.EqualFold(im.Columns[0], column) {
			return true
		}
	}
	return false
}
