package exec

import (
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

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
	bestUnique := false
	for i, c := range conjuncts {
		op, score, ok := indexableConjunct(source, c, view, params, project)
		if ok && score < bestScore {
			bestOp, bestScore, bestIdx = op, score, i
			if scan, isScan := op.(*IndexScanOperator); isScan && scan.Op == token.TokenEq {
				if idxMeta, found := FindMatchingIndex(
					view,
					scan.Ref.Name,
				); found &&
					idxMeta.KeyUnique(view.ColumnMeta()) {
					bestUnique = true
				}
			}
		}
	}
	if compOp, compAbsorbed, compUnique, compOK := matchCompositeEqRange(
		source,
		conjuncts,
		view,
		params,
		project,
	); compOK {
		if bestOp == nil || bestScore > 0 || !bestUnique || compUnique {
			return compOp, recombineAndExcluding(conjuncts, compAbsorbed), true, nil
		}
	}
	if bestOp == nil {
		return nil, nil, false, nil
	}
	secondIdx := pairBoundedIndexScan(bestOp, conjuncts, bestIdx, params)
	return bestOp, recombineAndWithout2(conjuncts, bestIdx, secondIdx), true, nil
}

// matchCompositeEqRange recognizes conjunctions matching a contiguous leading
// equality prefix (c_0 == v_0 && ... && c_{k-1} == v_{k-1}) of a composite index,
// optionally paired with one or two-sided range bounds on the next column c_k.
func matchCompositeEqRange(
	source string,
	conjuncts []prql.Expr,
	view table.View,
	params []any,
	project []bool,
) (op Operator, absorbed []int, isUnique, ok bool) {
	if view == nil || len(conjuncts) < 2 {
		return nil, nil, false, false
	}
	metas := view.ColumnMeta()
	var (
		bestScan     *IndexScanOperator
		bestAbsorbed []int
		bestEqCols   int
		bestIdxWidth int
		bestUnique   bool
	)
	for _, idx := range view.Indexes() {
		if idx.IsText || len(idx.Columns) < 2 {
			continue
		}
		var (
			prefixRefs  []*prql.ColumnRef
			prefixExprs []prql.Expr
			prefixVals  []any
			consumed    []int
		)
		used := make([]bool, len(conjuncts))
		for _, colName := range idx.Columns {
			matched := false
			for ci, c := range conjuncts {
				if used[ci] {
					continue
				}
				bin, isBin := c.(*prql.Binary)
				if !isBin {
					continue
				}
				ref, cmpOp, rhs, cok := extractIndexComparison(bin)
				if !cok || cmpOp != token.TokenEq || len(ref.Path) > 0 || !strings.EqualFold(ref.Name, colName) {
					continue
				}
				val, err := Eval(rhs, &EvalContext{Params: params})
				if err != nil || val == nil {
					continue
				}
				prefixRefs = append(prefixRefs, ref)
				prefixExprs = append(prefixExprs, rhs)
				prefixVals = append(prefixVals, val)
				consumed = append(consumed, ci)
				used[ci] = true
				matched = true
				break
			}
			if !matched {
				break
			}
		}
		eqCols := len(prefixRefs)
		if eqCols == 0 {
			continue
		}

		// Optionally fold range predicates on the next index column immediately after the eq prefix.
		var (
			rangeRef             *prql.ColumnRef
			rangeOp, upperOp     token.Type
			rangeVal, upperVal   any
			rangeExpr, upperExpr prql.Expr
			lowerIdx, upperIdx   = -1, -1
		)
		if eqCols < len(idx.Columns) {
			nextCol := idx.Columns[eqCols]
			for ci, c := range conjuncts {
				if used[ci] {
					continue
				}
				bin, isBin := c.(*prql.Binary)
				if !isBin {
					continue
				}
				ref, cmpOp, rhs, cok := extractIndexComparison(bin)
				if !cok || len(ref.Path) > 0 || !strings.EqualFold(ref.Name, nextCol) {
					continue
				}
				if isLowerRangeOp(cmpOp) && lowerIdx < 0 {
					val, err := Eval(rhs, &EvalContext{Params: params})
					if err != nil || val == nil {
						continue
					}
					rangeRef, rangeOp, rangeVal, rangeExpr = ref, cmpOp, val, rhs
					lowerIdx = ci
				} else if isUpperRangeOp(cmpOp) && upperIdx < 0 {
					val, err := Eval(rhs, &EvalContext{Params: params})
					if err != nil || val == nil {
						continue
					}
					if rangeRef == nil {
						rangeRef = ref
					}
					upperOp, upperVal, upperExpr = cmpOp, val, rhs
					upperIdx = ci
				}
			}
			if lowerIdx >= 0 {
				consumed = append(consumed, lowerIdx)
			}
			if upperIdx >= 0 {
				consumed = append(consumed, upperIdx)
				if lowerIdx < 0 {
					// Single upper-only range uses Op/Target* (UpperOp remains 0).
					rangeOp, rangeVal, rangeExpr = upperOp, upperVal, upperExpr
					upperOp, upperVal, upperExpr = 0, nil, nil
				}
			}
		}

		if len(consumed) < 2 {
			continue
		}
		uniq := eqCols == len(idx.Columns) && idx.KeyUnique(metas)
		better := bestScan == nil ||
			len(consumed) > len(bestAbsorbed) ||
			(len(consumed) == len(bestAbsorbed) && eqCols > bestEqCols) ||
			(len(consumed) == len(bestAbsorbed) && eqCols == bestEqCols && len(idx.Columns) < bestIdxWidth)
		if !better {
			continue
		}
		scan := &IndexScanOperator{
			TableName:   source,
			IndexName:   idx.Name,
			Ref:         rangeRef,
			Op:          rangeOp,
			TargetVal:   rangeVal,
			TargetExpr:  rangeExpr,
			UpperOp:     upperOp,
			UpperVal:    upperVal,
			UpperExpr:   upperExpr,
			PrefixRefs:  prefixRefs,
			PrefixExprs: prefixExprs,
			PrefixVals:  prefixVals,
			Params:      params,
			Project:     project,
			table:       view,
		}
		bestScan = scan
		bestAbsorbed = consumed
		bestEqCols = eqCols
		bestIdxWidth = len(idx.Columns)
		bestUnique = uniq
	}
	if bestScan == nil {
		return nil, nil, false, false
	}
	return bestScan, bestAbsorbed, bestUnique, true
}

func recombineAndExcluding(conjuncts []prql.Expr, excluded []int) prql.Expr {
	skip := make(map[int]bool, len(excluded))
	for _, idx := range excluded {
		skip[idx] = true
	}
	var pred prql.Expr
	for i, c := range conjuncts {
		if skip[i] {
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

func isLowerRangeOp(op token.Type) bool {
	return op == token.TokenGt || op == token.TokenGte
}

func isUpperRangeOp(op token.Type) bool {
	return op == token.TokenLt || op == token.TokenLte
}

// pairBoundedIndexScan looks for a complementary opposite-sided range conjunct
// on the same column when op is a single-sided IndexScanOperator range. If
// found, it normalizes op so Target* holds the lower bound and Upper* holds
// the upper bound, returning the paired conjunct's index (or -1).
func pairBoundedIndexScan(op Operator, conjuncts []prql.Expr, skipIdx int, params []any) int {
	scan, ok := op.(*IndexScanOperator)
	if !ok || scan.TextPrefix != nil {
		return -1
	}
	wantUpper := isLowerRangeOp(scan.Op)
	wantLower := isUpperRangeOp(scan.Op)
	if !wantUpper && !wantLower {
		return -1
	}
	for i, c := range conjuncts {
		if i == skipIdx {
			continue
		}
		bin, ok := c.(*prql.Binary)
		if !ok {
			continue
		}
		ref2, op2, rhs2, ok := extractIndexComparison(bin)
		if !ok || !strings.EqualFold(ref2.Name, scan.Ref.Name) || !slices.Equal(ref2.Path, scan.Ref.Path) {
			continue
		}
		if wantUpper && !isUpperRangeOp(op2) {
			continue
		}
		if wantLower && !isLowerRangeOp(op2) {
			continue
		}
		val2, err := Eval(rhs2, &EvalContext{Params: params})
		if err != nil || val2 == nil {
			continue
		}
		if wantUpper {
			scan.UpperOp, scan.UpperVal, scan.UpperExpr = op2, val2, rhs2
		} else {
			scan.UpperOp, scan.UpperVal, scan.UpperExpr = scan.Op, scan.TargetVal, scan.TargetExpr
			scan.Op, scan.TargetVal, scan.TargetExpr = op2, val2, rhs2
		}
		return i
	}
	return -1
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
		return indexableCall(source, call, view, params, project)
	}
	bin, ok := e.(*prql.Binary)
	if !ok {
		return nil, 0, false
	}
	if bin.Op == token.TokenOr {
		return textSearchDisjunction(source, bin, view, params, project)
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
	scanOp.TargetExpr = rhs
	scanOp.Params = params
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
func indexableCall(
	source string,
	call *prql.Call,
	view table.View,
	params []any,
	project []bool,
) (Operator, int, bool) {
	if call.Func == "std.text.search" {
		return textSearchCall(source, call, view, params, project)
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
	op.Project = project
	op.TextPrefix = &prefix
	return op, 1, true
}

// textSearchCall recognizes a `text.search "needle"` predicate: it matches a row
// when any text column contains the needle. The planner resolves it through a
// text index that covers every text column of the relation; otherwise the
// operator scans. The needle must be a constant (or bound parameter).
func textSearchCall(
	source string,
	call *prql.Call,
	view table.View,
	params []any,
	project []bool,
) (Operator, int, bool) {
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
	op.Project = project
	return op, 1, true
}

// textSearchDisjunction recognizes a `c1 ~ n or c2 ~ n or …` disjunction whose
// disjuncts all test the same constant needle against a column, and collapses it
// into one cross-column text search when a full-text index covers every column.
// A disjunction with any other shape, a differing needle, or no covering index
// is left to the filter's scan.
func textSearchDisjunction(
	source string,
	e prql.Expr,
	view table.View,
	params []any,
	project []bool,
) (Operator, int, bool) {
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
	op.Project = project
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
func recombineAndWithout2(conjuncts []prql.Expr, skip1, skip2 int) prql.Expr {
	var pred prql.Expr
	for i, c := range conjuncts {
		if i == skip1 || i == skip2 {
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
// colDep identifies one base or joined relation column that an expression reads.
type colDep struct {
	source string
	index  int
}

// frameCol is one position in the pipeline's working frame during projection
// analysis, recording its output name and the relation columns it depends on.
type frameCol struct {
	name string
	deps []colDep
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
// The analysis tracks transitive column dependencies through each frame
// position: `select` and `derive` attach source dependencies to their output
// columns instead of eagerly marking inputs, so dead intermediate derivations
// dropped by a downstream `select` prune away as well.
func scanProjections(p *prql.Pipeline, schema []string) planProjections {
	return scanProjectionsWithMeta(p, schema, nil, false)
}

func scanProjectionsWithMeta(
	p *prql.Pipeline,
	schema []string,
	metas []table.ColumnMeta,
	rowIDOnly bool,
) planProjections {
	if p.Source == "" || len(schema) == 0 {
		return planProjections{}
	}
	frame := make([]frameCol, len(schema))
	for i, name := range schema {
		frame[i] = frameCol{name: name, deps: []colDep{{source: p.Source, index: i}}}
	}
	used := map[string][]bool{p.Source: make([]bool, len(schema))}
	mark := func(source string, index int) {
		cols, known := used[source]
		if known && index >= 0 && index < len(cols) {
			cols[index] = true
		}
	}
	markDeps := func(deps []colDep) {
		for _, d := range deps {
			mark(d.source, d.index)
		}
	}
	// A `text.search` call reads every text column of the relation implicitly;
	// mark all text columns when column metadata is known, else bail to a full scan.
	bail := false
	markTextCols := func() {
		if len(metas) != len(schema) {
			bail = true
			return
		}
		cols := used[p.Source]
		for i, m := range metas {
			if m.TypeID == encoding.TypeVarchar {
				cols[i] = true
			}
		}
	}
	// markExpr marks every relation column an expression depends on, resolving
	// references transitively through the current frame.
	markExpr := func(e prql.Expr) {
		collectRefs(e, func(idx int) {
			if idx >= 0 && idx < len(frame) {
				markDeps(frame[idx].deps)
			}
		})
		if containsTextSearch(e) {
			markTextCols()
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
				name := ""
				if i < len(tr.Names) {
					name = tr.Names[i]
				}
				var textBail bool
				deps := exprDeps(f, frame, &textBail)
				if textBail {
					markTextCols()
				}
				next[i] = frameCol{name: name, deps: deps}
			}
			frame = next
		case *prql.Derive:
			for _, a := range tr.Assignments {
				var textBail bool
				deps := exprDeps(a.Value, frame, &textBail)
				if textBail {
					markTextCols()
				}
				frame = bindFrame(frame, a.Name, deps)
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

	// Every column that survives to the output frame must have its inputs decoded
	// unless the caller only inspects RowIDs.
	if !rowIDOnly {
		for _, fc := range frame {
			markDeps(fc.deps)
		}
	}

	inners := make(map[string][]bool, len(joined))
	for _, name := range joined {
		inners[name] = used[name]
	}
	return planProjections{base: used[p.Source], inners: inners}
}

// innerFrameCols returns the frame positions a join appends: one per joined
// relation column, tagged with the joined relation's name and the column's index
// within it, in the resolver's prefixed order.
func innerFrameCols(tr *prql.Join) []frameCol {
	out := make([]frameCol, len(tr.Columns))
	for i, c := range tr.Columns {
		out[i] = frameCol{name: c.Name, deps: []colDep{{source: tr.Table, index: i}}}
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
		keys = append(keys, frameCol{name: k.Name})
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

// exprDeps collects the deduplicated relation column dependencies read by e
// against frame, setting *bail when a `text.search` call appears.
func exprDeps(e prql.Expr, frame []frameCol, bail *bool) []colDep {
	var deps []colDep
	collectRefs(e, func(idx int) {
		if idx < 0 || idx >= len(frame) {
			return
		}
		for _, d := range frame[idx].deps {
			if !slices.Contains(deps, d) {
				deps = append(deps, d)
			}
		}
	})
	if containsTextSearch(e) {
		*bail = true
	}
	return deps
}

// bindFrame re-binds the frame position named name to deps, or appends it,
// mirroring the planner's name-based derive binding.
func bindFrame(frame []frameCol, name string, deps []colDep) []frameCol {
	for i := range frame {
		if strings.EqualFold(frame[i].name, name) {
			frame[i] = frameCol{name: name, deps: deps}
			return frame
		}
	}
	return append(frame, frameCol{name: name, deps: deps})
}

// computedFrame returns the frame columns an aggregate or window appends: one
// computed position per assignment.
func computedFrame(assigns []prql.Assignment) []frameCol {
	out := make([]frameCol, len(assigns))
	for i, a := range assigns {
		out[i] = frameCol{name: a.Name}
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

// rowCountOperator returns a RowCountOperator or JoinCountOperator when an
// ungrouped aggregate computes pure row counts (`count` / `count this` /
// `count_distinct` on unique non-null columns for tables, or `count` / `count
// this` over an IndexJoinOperator / cross NestedLoopJoinOperator).
func rowCountOperator(child Operator, assigns []prql.Assignment) (Operator, bool) {
	if scan, ok := child.(*TableScanOperator); ok && scan.table != nil {
		names := make([]string, len(assigns))
		for i, a := range assigns {
			if !isRowCountExpr(scan.table, a.Value) {
				return nil, false
			}
			names[i] = a.Name
		}
		return NewRowCountOperator(scan.TableName, scan.table, names), true
	}
	names := make([]string, len(assigns))
	for i, a := range assigns {
		if !isPureRowCountExpr(a.Value) {
			return nil, false
		}
		names[i] = a.Name
	}
	switch j := child.(type) {
	case *IndexJoinOperator:
		if j.residual == nil && (j.Side == "inner" || j.Side == "left") {
			return &JoinCountOperator{Names: names, indexJoin: j}, true
		}
	case *NestedLoopJoinOperator:
		if j.On == nil && j.Side == "inner" {
			if innerScan, ok := j.Inner.(*TableScanOperator); ok && innerScan.table != nil {
				return &JoinCountOperator{Names: names, crossJoin: j}, true
			}
		}
	}
	return nil, false
}

// isPureRowCountExpr reports whether e is an ungrouped `count` or `count this`.
func isPureRowCountExpr(e prql.Expr) bool {
	call, ok := e.(*prql.Call)
	if !ok || call.Func != "std.count" {
		return false
	}
	switch len(call.Args) {
	case 0:
		return true
	case 1:
		_, isRow := call.Args[0].Value.(*prql.RowRef)
		return isRow
	default:
		return false
	}
}

// isRowCountExpr reports whether the expression evaluates to the number of rows:
// `count` with no argument or `count this` (a whole-row reference, which is
// never null), or `count_distinct c` where c is a unique, non-null column (so
// every row contributes a distinct value). A `count expr` counts only the rows
// where expr is non-null, and a `count_distinct` over a non-unique or nullable
// column is not the row count, so neither qualifies.
func isRowCountExpr(view table.View, e prql.Expr) bool {
	if isPureRowCountExpr(e) {
		return true
	}
	call, ok := e.(*prql.Call)
	if !ok || call.Func != "std.count_distinct" || len(call.Args) != 1 {
		return false
	}
	ref, ok := call.Args[0].Value.(*prql.ColumnRef)
	if !ok || len(ref.Path) != 0 {
		return false
	}
	return uniqueNonNullColumn(view, ref.Name)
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

// matchRawScanFilter extracts the most selective single-column conjunct from
// pred that can be evaluated directly on raw V3 row bytes inside TableScanOperator.
func matchRawScanFilter(pred prql.Expr, view table.View, params []any) *encoding.RawFilterSpec {
	meta := view.ColumnMeta()
	for _, cm := range meta {
		if len(cm.CompositeFields) > 0 {
			return nil
		}
	}
	var best *encoding.RawFilterSpec
	bestScore := 10
	for _, c := range flattenAnd(pred) {
		spec, score := rawFilterConjunct(c, meta, params)
		if spec != nil && score < bestScore {
			best = spec
			bestScore = score
			if bestScore == 0 {
				break
			}
		}
	}
	return best
}

func rawFilterConjunct(e prql.Expr, meta []table.ColumnMeta, params []any) (*encoding.RawFilterSpec, int) {
	if call, ok := e.(*prql.Call); ok {
		if call.Func == "std.in" {
			return rawInFilterConjunct(call, meta)
		}
		var rawOp encoding.RawFilterOp
		var score int
		switch call.Func {
		case "std.text.contains":
			rawOp, score = encoding.RawOpContainsExact, 2
		case "std.text.starts_with":
			rawOp, score = encoding.RawOpStartsWith, 1
		case "std.text.ends_with":
			rawOp, score = encoding.RawOpEndsWith, 2
		default:
			return nil, 0
		}
		if len(call.Args) != 2 {
			return nil, 0
		}
		ref, ok := call.Args[1].Value.(*prql.ColumnRef)
		colIdx, cm, valid := rawFilterColumn(ref, meta)
		if !ok || !valid || cm.TypeID != encoding.TypeVarchar {
			return nil, 0
		}
		val, err := Eval(call.Args[0].Value, &EvalContext{Params: params})
		if err != nil {
			return nil, 0
		}
		s, ok := val.(string)
		if !ok {
			return nil, 0
		}
		return &encoding.RawFilterSpec{
			ColIdx:   colIdx,
			Op:       rawOp,
			BytesVal: []byte(s),
		}, score
	}

	bin, ok := e.(*prql.Binary)
	if !ok {
		return nil, 0
	}
	ref, op, rhs, ok := extractIndexComparison(bin)
	if !ok {
		return nil, 0
	}
	colIdx, cm, valid := rawFilterColumn(ref, meta)
	if !valid {
		return nil, 0
	}
	val, err := Eval(rhs, &EvalContext{Params: params})
	if err != nil || val == nil {
		return nil, 0
	}

	switch cm.TypeID {
	case encoding.TypeVarchar:
		s, ok := val.(string)
		if !ok {
			return nil, 0
		}
		switch op {
		case token.TokenEq:
			return &encoding.RawFilterSpec{
				ColIdx: colIdx,
				Op:     encoding.RawOpEqString,
				StrVal: s,
			}, 0
		case token.TokenTilde:
			lower := strings.ToLower(s)
			return &encoding.RawFilterSpec{
				ColIdx:    colIdx,
				Op:        encoding.RawOpContainsFold,
				StrVal:    lower,
				ASCIIOnly: isASCII(lower),
			}, 2
		}

	case encoding.TypeInt:
		n, ok := val.(int64)
		if !ok {
			return nil, 0
		}
		rawOp := rawIntFilterOp(op)
		if rawOp == encoding.RawOpNone {
			return nil, 0
		}
		score := 3
		if rawOp == encoding.RawOpEqInt64 {
			score = 0
		}
		return &encoding.RawFilterSpec{
			ColIdx: colIdx,
			Op:     rawOp,
			IntVal: n,
		}, score
	}
	return nil, 0
}

func rawFilterColumn(ref *prql.ColumnRef, meta []table.ColumnMeta) (int, table.ColumnMeta, bool) {
	if ref == nil || len(ref.Path) != 0 {
		return 0, table.ColumnMeta{}, false
	}
	if ref.Index < 0 || ref.Index >= len(meta) {
		return 0, table.ColumnMeta{}, false
	}
	cm := meta[ref.Index]
	if !strings.EqualFold(cm.Name, ref.Name) {
		return 0, table.ColumnMeta{}, false
	}
	return ref.Index, cm, true
}

func rawIntFilterOp(op token.Type) encoding.RawFilterOp {
	switch op {
	case token.TokenEq:
		return encoding.RawOpEqInt64
	case token.TokenGt:
		return encoding.RawOpGtInt64
	case token.TokenGte:
		return encoding.RawOpGteInt64
	case token.TokenLt:
		return encoding.RawOpLtInt64
	case token.TokenLte:
		return encoding.RawOpLteInt64
	default:
		return encoding.RawOpNone
	}
}

func isLiteralConstExpr(e prql.Expr) bool {
	switch n := e.(type) {
	case *prql.Literal:
		return true
	case *prql.Unary:
		_, ok := n.Expr.(*prql.Literal)
		return ok
	default:
		return false
	}
}

func rawInFilterConjunct(call *prql.Call, meta []table.ColumnMeta) (*encoding.RawFilterSpec, int) {
	if len(call.Args) != 2 {
		return nil, 0
	}
	ref, ok := call.Args[1].Value.(*prql.ColumnRef)
	if !ok {
		return nil, 0
	}
	colIdx, cm, valid := rawFilterColumn(ref, meta)
	if !valid || (cm.TypeID != encoding.TypeVarchar && cm.TypeID != encoding.TypeInt) {
		return nil, 0
	}
	arr, ok := call.Args[0].Value.(*prql.Array)
	if !ok {
		return nil, 0
	}

	const listCap = 8
	var evalCtx EvalContext
	if cm.TypeID == encoding.TypeVarchar {
		if len(arr.Items) <= listCap {
			list := make([][]byte, 0, len(arr.Items))
			for _, item := range arr.Items {
				if !isLiteralConstExpr(item) {
					return nil, 0
				}
				v, err := Eval(item, &evalCtx)
				s, isStr := v.(string)
				if err != nil || !isStr {
					return nil, 0
				}
				list = append(list, []byte(s))
			}
			return &encoding.RawFilterSpec{
				ColIdx:    colIdx,
				Op:        encoding.RawOpInStrings,
				BytesList: list,
			}, 2
		}
		set := make(map[string]struct{}, len(arr.Items))
		for _, item := range arr.Items {
			if !isLiteralConstExpr(item) {
				return nil, 0
			}
			v, err := Eval(item, &evalCtx)
			s, isStr := v.(string)
			if err != nil || !isStr {
				return nil, 0
			}
			set[s] = struct{}{}
		}
		return &encoding.RawFilterSpec{
			ColIdx: colIdx,
			Op:     encoding.RawOpInStrings,
			StrSet: set,
		}, 2
	}

	if len(arr.Items) <= listCap {
		list := make([]int64, 0, len(arr.Items))
		for _, item := range arr.Items {
			if !isLiteralConstExpr(item) {
				return nil, 0
			}
			v, err := Eval(item, &evalCtx)
			n, isInt := v.(int64)
			if err != nil || !isInt {
				return nil, 0
			}
			list = append(list, n)
		}
		return &encoding.RawFilterSpec{
			ColIdx:  colIdx,
			Op:      encoding.RawOpInInt64s,
			IntList: list,
		}, 2
	}
	set := make(map[int64]struct{}, len(arr.Items))
	for _, item := range arr.Items {
		if !isLiteralConstExpr(item) {
			return nil, 0
		}
		v, err := Eval(item, &evalCtx)
		n, isInt := v.(int64)
		if err != nil || !isInt {
			return nil, 0
		}
		set[n] = struct{}{}
	}
	return &encoding.RawFilterSpec{
		ColIdx: colIdx,
		Op:     encoding.RawOpInInt64s,
		IntSet: set,
	}, 2
}
