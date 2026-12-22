package plan

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/fts"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

// FTSScoreColumn is the synthetic ProjectedCols sentinel requesting the BM25F score column.
const FTSScoreColumn uint16 = math.MaxUint16 - 1

// LogicalFTSSearch executes an indexed full-text search over Table using TextIndex.
type LogicalFTSSearch struct {
	Table         *catalog.TableDef
	TextIndex     *catalog.TextIndexDef
	Alias         string
	Query         ir.Expr
	AllowedFields []bool
	Weights       []float64
	Mode          string
	ScoreColIdx   int
	Columns       []ir.Column
	ProjectedCols []uint16
}

func (n *LogicalFTSSearch) Schema() []ir.Column     { return n.Columns }
func (n *LogicalFTSSearch) Children() []LogicalNode { return nil }
func (*LogicalFTSSearch) logicalNode()              {}

// PhysicalFTSSearch executes a full-text BM25F / Block-Max WAND search over TextIndex
// and fetches projected columns from Table.
type PhysicalFTSSearch struct {
	Table         *catalog.TableDef
	TextIndex     *catalog.TextIndexDef
	Alias         string
	Query         ir.Expr
	AllowedFields []bool
	Weights       []float64
	Mode          string
	TopK          int
	ScoreColIdx   int
	Columns       []ir.Column
	ProjectedCols []uint16
}

func (n *PhysicalFTSSearch) Schema() []ir.Column      { return n.Columns }
func (n *PhysicalFTSSearch) Children() []PhysicalNode { return nil }
func (*PhysicalFTSSearch) physicalNode()              {}
func (n *PhysicalFTSSearch) Explain() string {
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"FTSSearch(%s via %s, cols=[%s]",
		tableNameOrEmpty(n.Table),
		textIndexNameOrEmpty(n.TextIndex),
		joinColNames(n.Columns),
	)
	if n.Mode != "" {
		fmt.Fprintf(&b, ", mode=%s", n.Mode)
	}
	if n.TopK > 0 {
		fmt.Fprintf(&b, ", top_k=%d", n.TopK)
	}
	b.WriteByte(')')
	return b.String()
}

// PhysicalTrigramScan pre-filters candidate RowKeys via a tokenizer:trigram index
// and fetches projected base table rows for exact residual filter verification.
type PhysicalTrigramScan struct {
	Table         *catalog.TableDef
	TextIndex     *catalog.TextIndexDef
	Alias         string
	Trigrams      []string
	PatternExpr   ir.Expr
	IsRegex       bool
	Columns       []ir.Column
	ProjectedCols []uint16
}

func (n *PhysicalTrigramScan) Schema() []ir.Column      { return n.Columns }
func (n *PhysicalTrigramScan) Children() []PhysicalNode { return nil }
func (*PhysicalTrigramScan) physicalNode()              {}
func (n *PhysicalTrigramScan) Explain() string {
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"TrigramScan(%s via %s, cols=[%s]",
		tableNameOrEmpty(n.Table),
		textIndexNameOrEmpty(n.TextIndex),
		joinColNames(n.Columns),
	)
	if len(n.Trigrams) > 0 {
		fmt.Fprintf(&b, ", trigrams=[%s]", strings.Join(n.Trigrams, ", "))
	} else if n.PatternExpr != nil {
		fmt.Fprintf(&b, ", pattern=%s", formatExprSafe(n.PatternExpr))
	}
	b.WriteByte(')')
	return b.String()
}

func textIndexNameOrEmpty(idx *catalog.TextIndexDef) string {
	if idx == nil {
		return ""
	}
	return idx.Name
}

func isSafePreSearchFilter(e ir.Expr) bool {
	if e == nil {
		return true
	}
	switch ex := e.(type) {
	case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.ColumnRef, *ir.RowRef, *ir.Param:
		return true
	case *ir.IsNull:
		return isSafePreSearchFilter(ex.Expr)
	case *ir.Unary:
		switch ex.Op {
		case token.TokenNot:
			return isSafePreSearchFilter(ex.Expr)
		case token.TokenPlus, token.TokenMinus:
			lit, ok := ex.Expr.(*ir.Literal)
			if !ok {
				return false
			}
			if lit.Type == ir.TypeFloat {
				_, ok := lit.Value.(float64)
				return ok
			}
			if lit.Type == ir.TypeInt {
				v, ok := lit.Value.(int64)
				return ok && (ex.Op == token.TokenPlus || v != math.MinInt64)
			}
			return false
		default:
			return false
		}
	case *ir.Binary:
		switch ex.Op {
		case token.TokenAnd, token.TokenOr,
			token.TokenEq, token.TokenNeq,
			token.TokenLt, token.TokenLte,
			token.TokenGt, token.TokenGte:
			return isSafePreSearchFilter(ex.Left) && isSafePreSearchFilter(ex.Right)
		default:
			return false
		}
	default:
		return false
	}
}

func lowerSearchTransform(input LogicalNode, s *ir.SearchTransform) (LogicalNode, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: nil search transform", ErrInvalidPlan)
	}

	var pulledFilters []ir.Expr
	cur := input
	for {
		f, isFilter := cur.(*LogicalFilter)
		if !isFilter {
			break
		}
		if !isSafePreSearchFilter(f.Predicate) {
			return nil, fmt.Errorf(
				"%w: filter before search must be pure and error-free",
				ErrInvalidPlan,
			)
		}
		pulledFilters = append(pulledFilters, f.Predicate)
		cur = f.Input
	}

	scan, ok := cur.(*LogicalScan)
	if !ok || scan.Table == nil {
		return nil, fmt.Errorf("%w: search requires a base table scan", ErrInvalidPlan)
	}

	tidx, allowedFields, err := resolveSearchTextIndex(scan.Table, s)
	if err != nil {
		return nil, err
	}

	var weights []float64
	if len(s.Weights) > 0 || len(allowedFields) > 0 {
		weights = make([]float64, len(tidx.Columns))
		for i := range weights {
			if len(allowedFields) > 0 && !allowedFields[i] {
				weights[i] = 0
			} else {
				weights[i] = 1.0
			}
		}
		for _, w := range s.Weights {
			fIdx := findIndexColumnFold(tidx.Columns, w.Column)
			if fIdx < 0 {
				return nil, fmt.Errorf(
					"%w: weight column %q is not indexed by text index %q",
					ErrInvalidPlan,
					w.Column,
					tidx.Name,
				)
			}
			weights[fIdx] = w.Weight
		}
	}

	mode := s.Mode
	if mode == "" {
		mode = string(fts.ModeForgiving)
	}

	outCols := cloneColumns(scan.Columns)
	outProj := slices.Clone(scan.ProjectedCols)

	hasTrailingRK := len(outProj) > 0 && outProj[len(outProj)-1] == RowKeyColumn
	userLen := len(outCols)
	if hasTrailingRK {
		userLen--
	}

	scoreColIdx := -1
	if s.Score != "" {
		scoreCol := ir.Column{
			Name:     s.Score,
			Segments: []string{s.Score},
			Type:     ir.TypeFloat,
		}
		replacedIdx := -1
		for i := range userLen {
			if strings.EqualFold(outCols[i].Name, s.Score) {
				replacedIdx = i
				break
			}
		}
		if replacedIdx >= 0 {
			for _, pred := range pulledFilters {
				used := make([]bool, len(scan.Columns))
				collectExprColRefs(pred, used)
				if used[replacedIdx] {
					return nil, fmt.Errorf(
						"%w: filter before search cannot reference overwritten score column %q",
						ErrInvalidPlan,
						s.Score,
					)
				}
			}
			outCols[replacedIdx] = scoreCol
			outProj[replacedIdx] = FTSScoreColumn
			scoreColIdx = replacedIdx
		} else {
			if hasTrailingRK {
				rkCol := outCols[userLen]
				rkProj := outProj[userLen]
				outCols = append(outCols[:userLen], scoreCol, rkCol)
				outProj = append(outProj[:userLen], FTSScoreColumn, rkProj)
				scoreColIdx = userLen
				for i := range pulledFilters {
					used := make([]bool, len(scan.Columns))
					collectExprColRefs(pulledFilters[i], used)
					if used[userLen] {
						return nil, fmt.Errorf("%w: filter before search cannot reference row key", ErrInvalidPlan)
					}
				}
			} else {
				outCols = append(outCols, scoreCol)
				outProj = append(outProj, FTSScoreColumn)
				scoreColIdx = len(outCols) - 1
			}
		}
	}

	var out LogicalNode = &LogicalFTSSearch{
		Table:         scan.Table,
		TextIndex:     tidx,
		Alias:         scan.Alias,
		Query:         s.Query,
		AllowedFields: allowedFields,
		Weights:       weights,
		Mode:          mode,
		ScoreColIdx:   scoreColIdx,
		Columns:       outCols,
		ProjectedCols: outProj,
	}

	for _, pred := range slices.Backward(pulledFilters) {
		out = &LogicalFilter{
			Input:     out,
			Predicate: pred,
		}
	}
	return out, nil
}

func resolveSearchTextIndex(
	tbl *catalog.TableDef,
	s *ir.SearchTransform,
) (*catalog.TextIndexDef, []bool, error) {
	if len(tbl.TextIndexes) == 0 {
		return nil, nil, fmt.Errorf("%w: table %q has no text index", ErrNotFound, tbl.Name)
	}

	required := make([]string, 0, len(s.On)+len(s.Weights))
	required = append(required, s.On...)
	for _, w := range s.Weights {
		if !slices.ContainsFunc(required, func(c string) bool { return strings.EqualFold(c, w.Column) }) {
			required = append(required, w.Column)
		}
	}

	var chosen *catalog.TextIndexDef
	if s.Index != "" {
		for i := range tbl.TextIndexes {
			if strings.EqualFold(tbl.TextIndexes[i].Name, s.Index) {
				chosen = &tbl.TextIndexes[i]
				break
			}
		}
		if chosen == nil {
			return nil, nil, fmt.Errorf("%w: text index %q on table %q", ErrNotFound, s.Index, tbl.Name)
		}
		for _, req := range required {
			if findIndexColumnFold(chosen.Columns, req) < 0 {
				return nil, nil, fmt.Errorf(
					"%w: column %q is not indexed by text index %q",
					ErrInvalidPlan,
					req,
					chosen.Name,
				)
			}
		}
	} else {
		bestExtra := math.MaxInt
		for i := range tbl.TextIndexes {
			cand := &tbl.TextIndexes[i]
			if cand.Tokenizer != string(fts.TokenizerWords) {
				continue
			}
			covers := true
			for _, req := range required {
				if findIndexColumnFold(cand.Columns, req) < 0 {
					covers = false
					break
				}
			}
			if !covers {
				continue
			}
			extra := len(cand.Columns) - len(s.On)
			if chosen == nil || extra < bestExtra || (extra == bestExtra && cand.Name < chosen.Name) {
				chosen = cand
				bestExtra = extra
			}
		}
		if chosen == nil {
			// Fallback to trigram index only if no words index matches, covering required columns.
			for i := range tbl.TextIndexes {
				cand := &tbl.TextIndexes[i]
				covers := true
				for _, req := range required {
					if findIndexColumnFold(cand.Columns, req) < 0 {
						covers = false
						break
					}
				}
				if !covers {
					continue
				}
				extra := len(cand.Columns) - len(s.On)
				if chosen == nil || extra < bestExtra || (extra == bestExtra && cand.Name < chosen.Name) {
					chosen = cand
					bestExtra = extra
				}
			}
		}
		if chosen == nil {
			return nil, nil, fmt.Errorf("%w: no text index on %q covers search columns", ErrNotFound, tbl.Name)
		}
	}

	if len(s.On) == 0 {
		return chosen, nil, nil
	}
	mask := make([]bool, len(chosen.Columns))
	allTrue := true
	for i, cName := range chosen.Columns {
		if slices.ContainsFunc(s.On, func(c string) bool { return strings.EqualFold(c, cName) }) {
			mask[i] = true
		} else {
			allTrue = false
		}
	}
	if allTrue {
		return chosen, nil, nil
	}
	return chosen, mask, nil
}

func findIndexColumnFold(cols []string, target string) int {
	for i, c := range cols {
		if strings.EqualFold(c, target) {
			return i
		}
	}
	return -1
}

func ftsSearchMatchesSort(ftsNode *LogicalFTSSearch, orderBy []ir.SortField) bool {
	if ftsNode == nil || len(orderBy) == 0 || ftsNode.ScoreColIdx < 0 {
		return false
	}
	first := orderBy[0]
	if !first.Desc {
		return false
	}
	scRef, ok := first.Expr.(*ir.ColumnRef)
	if !ok || len(scRef.Path) != 0 || scRef.Index != ftsNode.ScoreColIdx {
		return false
	}
	if len(orderBy) == 1 {
		return true
	}
	if len(orderBy) > 2 || ftsNode.Table == nil || !ftsNode.Table.ClusteredPK || len(ftsNode.Table.PKColumns) != 1 {
		return false
	}
	second := orderBy[1]
	if second.Desc {
		return false
	}
	pkRef, ok := second.Expr.(*ir.ColumnRef)
	if !ok || len(pkRef.Path) != 0 || pkRef.Index < 0 || pkRef.Index >= len(ftsNode.ProjectedCols) {
		return false
	}
	ord := ftsNode.ProjectedCols[pkRef.Index]
	if ord == RowKeyColumn {
		return true
	}
	_, pkTblIdx, hasPK := ftsNode.Table.Column(ftsNode.Table.PKColumns[0])
	return hasPK && int(ord) == pkTblIdx
}

func unwrapFTSTopKTarget(node PhysicalNode) (*PhysicalFTSSearch, bool) {
	if node == nil {
		return nil, false
	}
	if ftsNode, ok := node.(*PhysicalFTSSearch); ok {
		return ftsNode, true
	}
	if proj, ok := node.(*PhysicalProject); ok {
		if ftsNode, ok := proj.Input.(*PhysicalFTSSearch); ok {
			return ftsNode, true
		}
	}
	return nil, false
}

func addTrigramAccessCandidates(
	tbl *catalog.TableDef,
	conjuncts []ir.Expr,
	folder ConstantFolder,
	out []accessCand,
) []accessCand {
	if tbl == nil || len(tbl.TextIndexes) == 0 || len(conjuncts) == 0 {
		return out
	}

	var triIndexes []*catalog.TextIndexDef
	for i := range tbl.TextIndexes {
		if tbl.TextIndexes[i].Tokenizer == string(fts.TokenizerTrigram) {
			triIndexes = append(triIndexes, &tbl.TextIndexes[i])
		}
	}
	if len(triIndexes) == 0 {
		return out
	}

	for _, conj := range conjuncts {
		bin, ok := conj.(*ir.Binary)
		if !ok || (bin.Op != token.TokenTilde && bin.Op != token.TokenRegex) {
			continue
		}
		isRegex := bin.Op == token.TokenRegex
		ref, ok := bin.Left.(*ir.ColumnRef)
		if !ok || len(ref.Path) != 0 || ref.Index < 0 || ref.Index >= len(tbl.Columns) {
			continue
		}
		colName := tbl.Columns[ref.Index].Name

		for _, tidx := range triIndexes {
			if findIndexColumnFold(tidx.Columns, colName) < 0 {
				continue
			}
			val, isConst, err := exprToRecordValue(bin.Right, folder)
			if err == nil && isConst {
				if val.IsNull() || val.Type() != record.TypeText {
					continue
				}
				tris, accelerable, terr := fts.ExtractMandatoryTrigrams(val.Text(), isRegex)
				if terr != nil || !accelerable || len(tris) == 0 {
					continue
				}
				out = append(out, accessCand{
					score:         65,
					isTrigram:     true,
					textIndex:     tidx,
					trigrams:      tris,
					subsumedConjs: map[int]bool{},
					tieName:       tidx.Name,
				})
				continue
			}
			if !exprHasColRef(bin.Right) {
				out = append(out, accessCand{
					score:          65,
					isTrigram:      true,
					textIndex:      tidx,
					triPatternExpr: bin.Right,
					triIsRegex:     isRegex,
					subsumedConjs:  map[int]bool{},
					tieName:        tidx.Name,
				})
			}
		}
	}
	return out
}

func physicalFTSToSortedCols(n *PhysicalFTSSearch, keptCols []ir.Column, projOrdinals []uint16) int {
	if n.ScoreColIdx < 0 {
		return -1
	}
	for i, p := range projOrdinals {
		if p == FTSScoreColumn && i < len(keptCols) {
			return i
		}
	}
	return -1
}
