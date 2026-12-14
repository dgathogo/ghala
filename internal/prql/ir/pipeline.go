package ir

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"ghala.dev/internal/prql/token"
)

// FormatPipeline formats a resolved IR pipeline into deterministic, self-contained
// PRQL source text.
func FormatPipeline(p *Pipeline) (string, error) {
	if p == nil {
		return "", errors.New("format: nil pipeline")
	}
	var b strings.Builder
	if err := formatPipeline(&b, p, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

func formatPipeline(b *strings.Builder, p *Pipeline, depth int) error {
	if depth > maxFormatDepth {
		return errors.New("format: maximum pipeline depth exceeded")
	}
	if p.Explain {
		b.WriteString("explain ")
		if p.Analyze {
			b.WriteString("analyze ")
		}
	}
	if err := formatPipelineSource(b, p, depth); err != nil {
		return err
	}
	effectiveSource := p.SourceAlias
	if effectiveSource == "" {
		effectiveSource = p.Source
	}
	for _, tr := range p.Transforms {
		b.WriteString(" | ")
		if err := formatTransform(b, tr, effectiveSource, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func formatPipelineSource(b *strings.Builder, p *Pipeline, depth int) error {
	aliasPrefix := ""
	if p.SourceAlias != "" {
		alias, err := formatIdentChecked(p.SourceAlias)
		if err != nil {
			return err
		}
		aliasPrefix = alias + " = "
	}
	switch {
	case p.Relation != nil:
		return formatRelation(b, p.Relation, aliasPrefix, depth)
	case p.Subquery != nil:
		b.WriteString("from ")
		b.WriteString(aliasPrefix)
		b.WriteByte('(')
		if err := formatPipeline(b, p.Subquery, depth+1); err != nil {
			return err
		}
		b.WriteByte(')')
		return nil
	case p.Source != "" || len(p.SourceSegments) > 0:
		segs := p.SourceSegments
		if len(segs) == 0 {
			segs = []string{p.Source}
		}
		srcStr, err := formatSegmentsChecked(segs, false)
		if err != nil {
			return err
		}
		b.WriteString("from ")
		b.WriteString(aliasPrefix)
		b.WriteString(srcStr)
		return nil
	default:
		return errors.New("format: pipeline has no source")
	}
}

func formatRelation(b *strings.Builder, rel *Relation, aliasPrefix string, depth int) error {
	if len(rel.Rows) == 0 {
		return errors.New("format: relation literal has no rows")
	}
	b.WriteString("from ")
	b.WriteString(aliasPrefix)
	b.WriteString("[ ")
	for i, row := range rel.Rows {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("{ ")
		for j, val := range row {
			if j > 0 {
				b.WriteString(", ")
			}
			if j < len(rel.Columns) {
				colName, err := formatIdentChecked(rel.Columns[j].Name)
				if err != nil {
					return err
				}
				b.WriteString(colName)
				b.WriteString(" = ")
			}
			if err := formatExpr(b, val, token.PrecPipe, depth+1); err != nil {
				return err
			}
		}
		b.WriteString(" }")
	}
	b.WriteString(" ]")
	return nil
}

func formatTransform(b *strings.Builder, tr Transform, source string, depth int) error {
	if depth > maxFormatDepth {
		return errors.New("format: maximum transform depth exceeded")
	}
	switch t := tr.(type) {
	case *Filter:
		b.WriteString("filter ")
		return formatExpr(b, t.Predicate, token.PrecPipe, depth+1)
	case *Select:
		return formatSelect(b, t, source, depth)
	case *Derive:
		b.WriteString("derive ")
		return formatAssignments(b, t.Assignments, depth)
	case *Sort:
		return formatSort(b, t, depth)
	case *Take:
		return formatTake(b, t, depth)
	case *Join:
		return formatJoin(b, t, depth)
	case *Aggregate:
		b.WriteString("aggregate ")
		return formatAssignments(b, t.Assignments, depth)
	case *Group:
		return formatGroup(b, t, source, depth)
	case *Window:
		return formatWindow(b, t, depth)
	case *SetOp:
		return formatSetOp(b, t, depth)
	case *SearchTransform:
		return formatSearch(b, t, depth)
	default:
		return fmt.Errorf("format: unsupported transform type %T", tr)
	}
}

func formatSelect(b *strings.Builder, s *Select, source string, depth int) error {
	b.WriteString("select { ")
	for i, f := range s.Fields {
		if i > 0 {
			b.WriteString(", ")
		}
		name := ""
		if i < len(s.Names) {
			name = s.Names[i]
		}
		var outSegs []string
		if i < len(s.Segments) {
			outSegs = s.Segments[i]
		}

		needAlias := true
		if cr, ok := f.(*ColumnRef); ok && name != "" {
			switch {
			case len(outSegs) > 0:
				if len(cr.Segments) == 1 && len(outSegs) == 1 &&
					cr.Segments[0] == outSegs[0] && cr.Name == name {
					needAlias = false
				} else if len(cr.Segments) > 1 && segmentsExactEqual(cr.Segments, outSegs) &&
					(source == "" || !strings.EqualFold(cr.Segments[0], source)) {
					needAlias = false
				}
			case len(cr.Segments) == 1 && cr.Segments[0] == name && cr.Name == name:
				needAlias = false
			}
		}
		if name == "" && len(outSegs) == 0 {
			needAlias = false
		}
		if needAlias {
			var lhs string
			var err error
			if len(outSegs) > 0 {
				lhs, err = formatSegmentsChecked(outSegs, false)
			} else {
				lhs, err = formatIdentChecked(name)
			}
			if err != nil {
				return err
			}
			b.WriteString(lhs)
			b.WriteString(" = ")
		}
		if err := formatExpr(b, f, token.PrecPipe, depth+1); err != nil {
			return err
		}
	}
	b.WriteString(" }")
	return nil
}

func segmentsExactEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func formatAssignments(b *strings.Builder, assigns []Assignment, depth int) error {
	b.WriteString("{ ")
	for i, a := range assigns {
		if i > 0 {
			b.WriteString(", ")
		}
		if len(a.Segments) > 0 {
			lhs, err := formatSegmentsChecked(a.Segments, false)
			if err != nil {
				return err
			}
			b.WriteString(lhs)
			b.WriteString(" = ")
		} else if a.Name != "" {
			lhs, err := formatIdentChecked(a.Name)
			if err != nil {
				return err
			}
			b.WriteString(lhs)
			b.WriteString(" = ")
		}
		if err := formatExpr(b, a.Value, token.PrecPipe, depth+1); err != nil {
			return err
		}
	}
	b.WriteString(" }")
	return nil
}

func formatSort(b *strings.Builder, s *Sort, depth int) error {
	b.WriteString("sort { ")
	for i, f := range s.Fields {
		if i > 0 {
			b.WriteString(", ")
		}
		if f.Desc {
			b.WriteByte('-')
			if err := formatExpr(b, f.Expr, token.PrecUnary+1, depth+1); err != nil {
				return err
			}
		} else {
			if err := formatExpr(b, f.Expr, token.PrecPipe, depth+1); err != nil {
				return err
			}
		}
	}
	b.WriteString(" }")
	return nil
}

func formatTake(b *strings.Builder, t *Take, depth int) error {
	b.WriteString("take ")
	if t.Start == nil && t.End != nil {
		return formatCallArgValue(b, t.End, depth+1)
	}
	if t.Start != nil {
		if err := formatExpr(b, t.Start, token.PrecRange+1, depth+1); err != nil {
			return err
		}
	}
	b.WriteString("..")
	if t.End != nil {
		if err := formatExpr(b, t.End, token.PrecRange+1, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func formatJoin(b *strings.Builder, j *Join, depth int) error {
	b.WriteString("join")
	if j.Side != "" && j.Side != JoinInner {
		b.WriteString(" side:")
		b.WriteString(j.Side)
	}
	b.WriteByte(' ')
	if j.Relation != nil {
		alias := j.Alias
		if alias == "" && j.Table != "" && j.Table != "that" {
			alias = j.Table
		}
		if alias != "" {
			aStr, err := formatIdentChecked(alias)
			if err != nil {
				return err
			}
			b.WriteString(aStr)
			b.WriteString(" = ")
		}
		b.WriteByte('(')
		if err := formatPipeline(b, j.Relation, depth+1); err != nil {
			return err
		}
		b.WriteByte(')')
	} else {
		if j.Alias != "" {
			aStr, err := formatIdentChecked(j.Alias)
			if err != nil {
				return err
			}
			b.WriteString(aStr)
			b.WriteString(" = ")
		}
		tStr, err := formatTableRef(j.Table)
		if err != nil {
			return err
		}
		b.WriteString(tStr)
	}
	b.WriteString(" (")
	if err := formatExpr(b, j.On, token.PrecLowest, depth+1); err != nil {
		return err
	}
	b.WriteByte(')')
	return nil
}

func formatTableRef(table string) (string, error) {
	if strings.HasPrefix(strings.ToLower(table), "information_schema.") {
		return formatSegmentsChecked(strings.Split(table, "."), false)
	}
	return formatIdentChecked(table)
}

func formatGroup(b *strings.Builder, g *Group, source string, depth int) error {
	b.WriteString("group ")
	if err := formatAssignments(b, g.Keys, depth); err != nil {
		return err
	}
	b.WriteString(" (")
	if err := formatTransform(b, g.Body, source, depth+1); err != nil {
		return err
	}
	b.WriteByte(')')
	return nil
}

func formatWindow(b *strings.Builder, w *Window, depth int) error {
	if w.Frame != nil {
		b.WriteString("window ")
		switch w.Frame.Kind {
		case FrameRange:
			b.WriteString("range:")
			formatWindowFrameBounds(b, w.Frame.Start, w.Frame.End)
		case FrameRows:
			if w.Frame.Start == nil && w.Frame.End != nil && *w.Frame.End == 0 {
				b.WriteString("expanding:true")
			} else {
				b.WriteString("rows:")
				formatWindowFrameBounds(b, w.Frame.Start, w.Frame.End)
			}
		default:
			return fmt.Errorf("format: unsupported window frame kind %d", w.Frame.Kind)
		}
		b.WriteString(" (derive ")
		if err := formatAssignments(b, w.Assignments, depth); err != nil {
			return err
		}
		b.WriteByte(')')
		return nil
	}
	b.WriteString("derive ")
	return formatAssignments(b, w.Assignments, depth)
}

func formatWindowFrameBounds(b *strings.Builder, start, end *float64) {
	if start != nil {
		writeWindowBound(b, *start)
	}
	b.WriteString("..")
	if end != nil {
		writeWindowBound(b, *end)
	}
}

func writeWindowBound(b *strings.Builder, v float64) {
	if v == 0 {
		b.WriteByte('0')
		return
	}
	s := strconv.FormatFloat(v, 'g', -1, 64)
	if v < 0 {
		b.WriteByte('(')
		b.WriteString(s)
		b.WriteByte(')')
		return
	}
	b.WriteString(s)
}

func formatSetOp(b *strings.Builder, s *SetOp, depth int) error {
	b.WriteString(s.Kind)
	if s.Kind == "append" && s.ByName {
		b.WriteString(" by:name")
	}
	b.WriteString(" (")
	if err := formatPipeline(b, s.Relation, depth+1); err != nil {
		return err
	}
	b.WriteByte(')')
	return nil
}

func formatSearch(b *strings.Builder, s *SearchTransform, depth int) error {
	b.WriteString("search ")
	if err := formatCallArgValue(b, s.Query, depth+1); err != nil {
		return err
	}
	if len(s.On) == 1 {
		colStr, err := formatIdentChecked(s.On[0])
		if err != nil {
			return err
		}
		b.WriteString(" on:")
		b.WriteString(colStr)
	} else if len(s.On) > 1 {
		b.WriteString(" on:{")
		for i, c := range s.On {
			if i > 0 {
				b.WriteString(", ")
			}
			colStr, err := formatIdentChecked(c)
			if err != nil {
				return err
			}
			b.WriteString(colStr)
		}
		b.WriteByte('}')
	}
	if len(s.Weights) > 0 {
		b.WriteString(" weights:{")
		for i, w := range s.Weights {
			if i > 0 {
				b.WriteString(", ")
			}
			colStr, err := formatIdentChecked(w.Column)
			if err != nil {
				return err
			}
			b.WriteString(colStr)
			b.WriteString(" = ")
			ws := strconv.FormatFloat(w.Weight, 'g', -1, 64)
			b.WriteString(ws)
		}
		b.WriteByte('}')
	}
	if s.Score != "" {
		scStr, err := formatIdentChecked(s.Score)
		if err != nil {
			return err
		}
		b.WriteString(" score:")
		b.WriteString(scStr)
	}
	if s.Index != "" {
		idxStr, err := formatIdentChecked(s.Index)
		if err != nil {
			return err
		}
		b.WriteString(" index:")
		b.WriteString(idxStr)
	}
	if s.Mode != "" {
		b.WriteString(" mode:")
		b.WriteString(s.Mode)
	}
	return nil
}
